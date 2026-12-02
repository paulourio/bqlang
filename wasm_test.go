package bqlang_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/formatter"
)

func TestWithWASMLockConcurrencyAndPanicSafety(t *testing.T) {
	t.Parallel()

	const (
		workers    = 16
		iterations = 40
	)

	var (
		active atomic.Int32
		wg     sync.WaitGroup
	)
	errCh := make(chan error, workers*iterations)

	for w := range workers {
		wg.Go(func() {
			for i := range iterations {
				switch (w + i) % 3 {
				case 0:
					bqlang.WithWASMLock(func() {
						assert.Equal(t, int32(1), active.Add(1))
						active.Add(-1)
					})
				case 1:
					got := bqlang.WithWASMLockResult(func() int {
						assert.Equal(t, int32(1), active.Add(1))
						active.Add(-1)

						return i
					})
					assert.Equal(t, i, got)
				case 2:
					got, err := bqlang.WithWASMLockErr(func() (int, error) {
						assert.Equal(t, int32(1), active.Add(1))
						active.Add(-1)

						return w, nil
					})
					if err != nil {
						errCh <- err
					}
					assert.Equal(t, w, got)
				}
			}
		})
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(0), active.Load())

	assert.NotPanics(t, func() { bqlang.WithWASMLock(nil) })
	assert.Equal(t, 0, bqlang.WithWASMLockResult[int](nil))
	got, err := bqlang.WithWASMLockErr[int](nil)
	require.NoError(t, err)
	assert.Equal(t, 0, got)

	assert.Panics(t, func() {
		bqlang.WithWASMLock(func() {
			panic("unlock check")
		})
	})

	unlocked := false
	bqlang.WithWASMLock(func() { unlocked = true })
	assert.True(t, unlocked)
}

func TestParseLockedHelpersAndSharedLockWithFormatter(t *testing.T) {
	t.Parallel()

	require.NoError(t, bqlang.Init())

	// Concurrent callers mixing ParseScriptLocked, ParseStatementLocked,
	// ParseNextScriptStatementLocked, WithWASMLock, and formatter.Format share
	// the same underlying WASM mutex without races.
	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	for w := range 8 {
		wg.Go(func() {
			for i := range 8 {
				sql := fmt.Sprintf("DECLARE v_%d_%d INT64 DEFAULT %d; SELECT v_%d_%d FROM `p.d.t`;", w, i, i, w, i)
				if err := bqlang.ParseScriptLocked(sql, func(out *googlesql.ParserOutput) error {
					sc, err := out.Script()
					if err != nil {
						return err
					}
					sl, err := sc.StatementListNode()
					if err != nil {
						return err
					}
					n, err := sl.NumChildren()
					if err != nil {
						return err
					}
					if n != 2 {
						return fmt.Errorf("got %d stmts, want 2", n)
					}

					return nil
				}); err != nil {
					errCh <- err

					return
				}

				if _, err := formatter.Format(sql, nil); err != nil {
					errCh <- err

					return
				}
			}
		})
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	// Custom LanguageOptions override and error paths.
	lang := bqlang.WithWASMLockResult(bqlang.DefaultLanguageOptions)
	require.NoError(t, bqlang.ParseStatementLocked("SELECT 1", func(out *googlesql.ParserOutput) error {
		stmt, err := out.Statement()
		require.NoError(t, err)
		require.NotNil(t, stmt)

		return nil
	}, lang))

	langA := bqlang.WithWASMLockResult(bqlang.DefaultLanguageOptions)
	langB := bqlang.WithWASMLockResult(bqlang.DefaultLanguageOptions)
	require.ErrorIs(t, bqlang.ParseScriptLocked("SELECT 1;", nil, langA, langB), bqlang.ErrTooManyLanguageOptions)
	require.ErrorIs(t, bqlang.ParseStatementLocked("SELECT 1", nil, langA, langB), bqlang.ErrTooManyLanguageOptions)
	require.ErrorIs(t, bqlang.ParseNextStatementLocked(nil, nil), bqlang.ErrNilParseResumeLocation)
	require.ErrorIs(t, bqlang.ParseNextScriptStatementLocked(nil, nil), bqlang.ErrNilParseResumeLocation)

	errSentinel := errors.New("stop walk")
	require.ErrorIs(t, bqlang.ParseScriptLocked("SELECT 1;", func(*googlesql.ParserOutput) error {
		return errSentinel
	}), errSentinel)

	// ParseNextStatementLocked advances resume across non-script statements.
	const nonScriptSQL = "SELECT 1 AS a; SELECT 2 AS b;"
	resume, err := bqlang.WithWASMLockErr(func() (*googlesql.ParseResumeLocation, error) {
		return googlesql.NewParseResumeLocationFromString(nonScriptSQL)
	})
	require.NoError(t, err)

	count := 0
	for {
		pos, posErr := bqlang.WithWASMLockErr(resume.BytePosition)
		require.NoError(t, posErr)
		if int(pos) >= len(nonScriptSQL) {
			break
		}

		require.NoError(t, bqlang.ParseNextStatementLocked(resume, func(out *googlesql.ParserOutput) error {
			stmt, sErr := out.Statement()
			require.NoError(t, sErr)
			require.NotNil(t, stmt)
			count++

			return nil
		}))
	}
	assert.Equal(t, 2, count)

	// MaybeNudgeWASMGC / MaybeReclaimWASM / ReclaimWASM execute cleanly.
	bqlang.MaybeNudgeWASMGC()
	bqlang.MaybeReclaimWASM(128)
	bqlang.ReclaimWASM()
}

const (
	rootWASMMemSubprocEnv = "BQLANG_ROOT_WASM_MEM_SUBPROC"
	minInitialReserve     = 45_000_000

	sampleComplexStmt = `
with raw_orders as (
  select o.order_id, o.customer_id, date_trunc(o.created_at, month) as order_month,
         sum(oi.quantity * oi.unit_price) as gross_amount
  from sales.orders as o
  inner join sales.order_items as oi on o.order_id = oi.order_id
  where o.status in ('PAID', 'SHIPPED')
  group by all
)
select order_month, count(distinct customer_id) as customers, sum(gross_amount) as revenue
from raw_orders
group by 1
qualify rank() over (partition by order_month order by revenue desc) <= 5
order by order_month desc
`
)

func wasmLinearMemStats() (reserveBytes, growBytes int64) {
	bqlang.ReclaimWASM()

	var recs []runtime.MemProfileRecord
	n, _ := runtime.MemProfile(nil, false)
	for {
		recs = make([]runtime.MemProfileRecord, n+64)
		var ok bool
		n, ok = runtime.MemProfile(recs, false)
		if ok {
			recs = recs[:n]

			break
		}
	}

	for i := range recs {
		r := &recs[i]
		frames := runtime.CallersFrames(r.Stack())
		for {
			f, more := frames.Next()
			if strings.Contains(f.Function, "NewWithWASIReserve") {
				reserveBytes += r.InUseBytes()

				break
			}
			if strings.Contains(f.Function, "base.MemoryGrow") {
				growBytes += r.InUseBytes()

				break
			}
			if !more {
				break
			}
		}
	}

	return reserveBytes, growBytes
}

// TestParseScriptLockedAndFormatLinearMemoryBound verifies in a clean
// subprocess that repeated embedder ParseScriptLocked calls and repeated
// formatter.Format calls on a 120-statement complex script never double
// googlesqlwasm2go's initial 43.52 MiB linear memory reserve.
func TestParseScriptLockedAndFormatLinearMemoryBound(t *testing.T) {
	if os.Getenv(rootWASMMemSubprocEnv) != "1" {
		t.Parallel()

		cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestParseScriptLockedAndFormatLinearMemoryBound$")
		cmd.Env = append(os.Environ(), rootWASMMemSubprocEnv+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "subprocess failed:\n%s", string(out))
		t.Log(strings.TrimSpace(string(out)))

		return
	}

	require.NoError(t, bqlang.Init())

	var sb strings.Builder
	for range 120 {
		sb.WriteString(sampleComplexStmt)
		sb.WriteString(";\n")
	}
	script := sb.String()

	for range 50 {
		require.NoError(t, bqlang.ParseScriptLocked(script, func(out *googlesql.ParserOutput) error {
			sc, err := out.Script()
			if err != nil {
				return err
			}
			sl, err := sc.StatementListNode()
			if err != nil {
				return err
			}
			n, err := sl.NumChildren()
			if err != nil {
				return err
			}
			if n != 120 {
				return fmt.Errorf("got %d stmts, want 120", n)
			}

			return nil
		}))
	}

	bqf := formatter.NewBigQueryFormatter()
	for range 25 {
		formatted, err := bqf.Format(script)
		require.NoError(t, err)
		require.NotEmpty(t, formatted)
	}

	reserve, grow := wasmLinearMemStats()
	t.Logf("50x ParseScriptLocked(120) + 25x Format(120): reserve=%.2f MiB grow=%.2f MiB",
		float64(reserve)/(1<<20), float64(grow)/(1<<20))
	assert.GreaterOrEqual(t, reserve, int64(minInitialReserve))
	assert.Zero(t, grow, "WASM linear memory doubled past initial 43.52 MiB reserve")
}
