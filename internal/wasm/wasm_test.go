package wasm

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
)

func TestWithLockSerialization(t *testing.T) {
	t.Parallel()

	const (
		workers    = 16
		iterations = 50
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
					WithLock(func() {
						assert.Equal(t, int32(1), active.Add(1))
						active.Add(-1)
					})
				case 1:
					got := WithLockResult(func() int {
						assert.Equal(t, int32(1), active.Add(1))
						active.Add(-1)

						return i
					})
					assert.Equal(t, i, got)
				case 2:
					got, err := WithLockErr(func() (int, error) {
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
}

func TestWithLockNilAndPanicSafety(t *testing.T) {
	t.Parallel()

	assert.NotPanics(t, func() {
		WithLock(nil)
	})
	assert.Equal(t, 0, WithLockResult[int](nil))

	got, err := WithLockErr[int](nil)
	require.NoError(t, err)
	assert.Equal(t, 0, got)

	assert.Panics(t, func() {
		WithLock(func() {
			panic("boom")
		})
	})

	// Lock must be released after panic so subsequent calls succeed.
	called := false
	WithLock(func() {
		called = true
	})
	assert.True(t, called)

	errSentinel := errors.New("sentinel")
	val, retErr := WithLockErr(func() (string, error) {
		return "ok", errSentinel
	})
	require.ErrorIs(t, retErr, errSentinel)
	assert.Equal(t, "ok", val)
}

func TestNewParserOptions(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	po1, err := NewParserOptions()
	require.NoError(t, err)
	require.NotNil(t, po1)

	po2, err := NewParserOptions()
	require.NoError(t, err)
	require.NotNil(t, po2)
	assert.NotSame(t, po1, po2)

	// Default uses DefaultLanguageOptions (e.g. RANGE<DATE>, UUID).
	stmt, err := WithLockErr(func() (googlesql.ASTStatementNode, error) {
		parsed, parseErr := googlesql.ParseStatement(
			"CREATE TABLE t (id UUID, r RANGE<DATE>)",
			po1,
		)
		if parseErr != nil {
			return nil, parseErr
		}

		return parsed.Statement()
	})
	require.NoError(t, err)
	require.NotNil(t, stmt)

	// Single override is accepted.
	lang1 := WithLockResult(DefaultLanguageOptions)
	customPO, err := NewParserOptions(lang1)
	require.NoError(t, err)
	require.NotNil(t, customPO)

	// More than one override returns ErrTooManyLanguageOptions.
	langA := WithLockResult(DefaultLanguageOptions)
	langB := WithLockResult(DefaultLanguageOptions)
	_, err = NewParserOptions(langA, langB)
	require.ErrorIs(t, err, ErrTooManyLanguageOptions)
}

func TestDefaultLanguageOptionsNullsFirstLast(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())
	ao, tf, err := NewAnalyzerOptions()
	require.NoError(t, err)

	cat, err := WithLockErr(func() (*googlesql.SimpleCatalog, error) {
		c, cErr := googlesql.NewSimpleCatalog("nulls_order_cat", tf)
		if cErr != nil {
			return nil, cErr
		}

		if addErr := c.AddBuiltinFunctionsAndTypes(&googlesql.BuiltinFunctionOptions{
			LanguageOptions: DefaultLanguageOptions(),
		}); addErr != nil {
			return nil, addErr
		}

		return c, nil
	})
	require.NoError(t, err)

	queries := []string{
		"SELECT x FROM UNNEST(['1', '2', NULL]) AS x ORDER BY SAFE_CAST(x AS INT64) DESC NULLS LAST",
		"SELECT x FROM UNNEST(['1', '2', NULL]) AS x ORDER BY SAFE_CAST(x AS INT64) ASC NULLS FIRST",
		"SELECT ROW_NUMBER() OVER (ORDER BY SAFE_CAST(x AS INT64) DESC NULLS LAST) FROM UNNEST(['1', NULL]) AS x",
		"SELECT ARRAY_AGG(x ORDER BY SAFE_CAST(x AS INT64) DESC NULLS LAST) FROM UNNEST(['1', NULL]) AS x",
		"FROM UNNEST(['1', NULL]) AS x |> ORDER BY SAFE_CAST(x AS INT64) DESC NULLS LAST",
	}
	for _, q := range queries {
		_, aErr := WithLockErr(func() (struct{}, error) {
			out, err := googlesql.AnalyzeStatement(q, ao, cat, tf)
			if err != nil {
				return struct{}{}, err
			}
			_, rErr := out.ResolvedStatement()

			return struct{}{}, rErr
		})
		require.NoError(t, aErr, "query: %s", q)
	}
}

func TestDefaultLanguageOptionsBigQueryFeatures(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())
	ao, tf, err := NewAnalyzerOptions()
	require.NoError(t, err)

	cat, err := WithLockErr(func() (*googlesql.SimpleCatalog, error) {
		c, cErr := googlesql.NewSimpleCatalog("bq_features_cat", tf)
		if cErr != nil {
			return nil, cErr
		}

		if addErr := c.AddBuiltinFunctionsAndTypes(&googlesql.BuiltinFunctionOptions{
			LanguageOptions: DefaultLanguageOptions(),
		}); addErr != nil {
			return nil, addErr
		}

		return c, nil
	})
	require.NoError(t, err)

	queries := []string{
		"SELECT * FROM (WITH c AS (SELECT 1 AS a) SELECT a FROM c)",
		"SELECT s, COUNT(*) FROM (SELECT STRUCT(1 AS a) AS s) GROUP BY s",
		"SELECT a, COUNT(*) FROM (SELECT [1, 2] AS a) GROUP BY a",
		"SELECT CAST(1.5 AS DECIMAL), CAST(1.5 AS BIGDECIMAL)",
		"SELECT REGEXP_EXTRACT('abc123def456', r'\\d+', 1, 2), REGEXP_SUBSTR('abc123', r'\\d+', 1, 1)",
		"SELECT DATE_TRUNC(TIMESTAMP '2026-01-01 00:00:00 UTC', MONTH, 'UTC')",
		"SELECT ST_GEOGFROMTEXT('POLYGON((0 0, 0 1, 1 1, 1 0, 0 0))', oriented => FALSE)",
		"SELECT [10, 20, 30][0], STRUCT(1 AS a, 2 AS b)[OFFSET(0)]",
		"SELECT JSON_VALUE(JSON '{\"a\": 1}', CONCAT('$.', 'a'))",
		"SELECT CONCAT('a', 1), 'hello ' 'world'",
		"SELECT BIT_AND(b), BIT_OR(b), BIT_XOR(b) FROM (SELECT b'\\x01' AS b)",
		"SELECT KLL_QUANTILES.INIT_INT64(x, weight => 2) FROM (SELECT 1 AS x)",
		"SELECT CSC(1.0), SEC(1.0), COT(1.0), CSCH(1.0), SECH(1.0), COTH(1.0)",
		"SELECT COSINE_DISTANCE([1.0, 2.0], [3.0, 4.0]), EUCLIDEAN_DISTANCE([1.0, 2.0], [3.0, 4.0])",
		"SELECT ARRAY_FIRST_N([1, 2, 3], 2)",
		"CREATE TEMP TABLE t1 (x FLOAT64, y STRING COLLATE 'und:ci') AS SELECT 1, 'a'",
		"WITH RECURSIVE r AS (SELECT COLLATE('a', 'und:ci') AS s UNION ALL SELECT s FROM r WHERE FALSE) SELECT s FROM r",
	}
	for _, q := range queries {
		_, aErr := WithLockErr(func() (struct{}, error) {
			out, err := googlesql.AnalyzeStatement(q, ao, cat, tf)
			if err != nil {
				return struct{}{}, err
			}
			_, rErr := out.ResolvedStatement()

			return struct{}{}, rErr
		})
		require.NoError(t, aErr, "query: %s", q)
	}
}

// TestParserOptionsCarryNoArenas guards the fix for unbounded WASM memory
// growth: options holding an arena make every parse allocate into it, and
// it is freed only with the options, which live for the whole process.
func TestParserOptionsCarryNoArenas(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	po, err := NewParserOptions()
	require.NoError(t, err)

	for name, opts := range map[string]*googlesql.ParserOptions{
		"wasm.NewParserOptions":     po,
		"wasm.DefaultParserOptions": WithLockResult(DefaultParserOptions),
	} {
		arenas, err := WithLockErr(opts.AllArenasAreInitialized)
		require.NoError(t, err)
		assert.False(t, arenas, "%s created arenas", name)

		_, err = WithLockErr(func() (*googlesql.ParserOutput, error) {
			return googlesql.ParseStatement("SELECT a FROM t", opts)
		})
		require.NoError(t, err)

		arenas, err = WithLockErr(opts.AllArenasAreInitialized)
		require.NoError(t, err)
		assert.False(t, arenas, "%s gained arenas from a parse", name)
	}
}

// TestParsedTreeOutlivesDroppedOutput checks that a statement node keeps its
// tree alive after the caller drops the ParserOutput. With arena-free
// options the tree lives in the output's own arena, so a node that did not
// keep the output reachable would read freed memory once other parses
// reuse it.
func TestParsedTreeOutlivesDroppedOutput(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	po, err := NewParserOptions()
	require.NoError(t, err)

	expr := "x"
	for i := range 40 {
		expr = fmt.Sprintf("COALESCE(%s, %d)", expr, i)
	}

	sql := "SELECT " + expr + " AS v FROM t"
	stmt, want := parseStatementAndDump(t, po, sql)

	for i := range 200 {
		runtime.GC()
		_, _ = parseStatementAndDump(t, po, fmt.Sprintf("SELECT %d AS a, '%s' AS b FROM u%d", i, strings.Repeat("z", i), i))
	}

	Reclaim()

	got, err := WithLockErr(func() (string, error) {
		return stmt.(interface{ DebugString(int32) (string, error) }).DebugString(0)
	})
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// parseStatementAndDump parses sql, drops the ParserOutput, and returns the
// statement node with its DebugString taken while the output was alive.
func parseStatementAndDump(t *testing.T, po *googlesql.ParserOptions, sql string) (googlesql.ASTStatementNode, string) {
	t.Helper()

	type result struct {
		stmt googlesql.ASTStatementNode
		dump string
	}

	res, err := WithLockErr(func() (result, error) {
		out, err := googlesql.ParseStatement(sql, po)
		if err != nil {
			return result{}, err
		}

		stmt, err := out.Statement()
		if err != nil {
			return result{}, err
		}

		dump, err := stmt.(interface{ DebugString(int32) (string, error) }).DebugString(0)

		return result{stmt: stmt, dump: dump}, err
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.dump)

	return res.stmt, res.dump
}

func TestNewAnalyzerOptions(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	ao, tf, err := NewAnalyzerOptions()
	require.NoError(t, err)
	require.NotNil(t, ao)
	require.NotNil(t, tf)

	// Verify BigQuery @@system variables, named undeclared parameters, and parse locations work.
	out, err := WithLockErr(func() (*googlesql.AnalyzerOutput, error) {
		cat, catErr := googlesql.NewSimpleCatalog("test_cat", tf)
		if catErr != nil {
			return nil, catErr
		}

		if addErr := cat.AddBuiltinFunctionsAndTypes(&googlesql.BuiltinFunctionOptions{
			LanguageOptions: DefaultLanguageOptions(),
		}); addErr != nil {
			return nil, addErr
		}

		return googlesql.AnalyzeStatement("SELECT @@project_id, @named_param", ao, cat, tf)
	})
	require.NoError(t, err)
	require.NotNil(t, out)

	// Single override is accepted.
	lang1 := WithLockResult(DefaultLanguageOptions)
	customAO, customTF, err := NewAnalyzerOptions(lang1)
	require.NoError(t, err)
	require.NotNil(t, customAO)
	require.NotNil(t, customTF)

	// More than one override returns ErrTooManyLanguageOptions.
	langA := WithLockResult(DefaultLanguageOptions)
	langB := WithLockResult(DefaultLanguageOptions)
	_, _, err = NewAnalyzerOptions(langA, langB)
	require.ErrorIs(t, err, ErrTooManyLanguageOptions)
}

func TestMaybeNudgeGCAndByteReclaim(t *testing.T) {
	Reclaim()

	beforeOps := ops.Load()
	beforeReclaims := reclaimCount.Load()

	for range DefaultGCOpsInterval {
		MaybeNudgeGC()
	}

	assert.Equal(t, beforeOps+DefaultGCOpsInterval, ops.Load())
	assert.GreaterOrEqual(t, reclaimCount.Load(), beforeReclaims+1)

	// Byte-budgeted reclamation triggers on large single-call work without
	// waiting for DefaultGCOpsInterval calls.
	beforeReclaims = reclaimCount.Load()
	MaybeReclaim(DefaultReclaimBytes)
	assert.GreaterOrEqual(t, reclaimCount.Load(), beforeReclaims+1)
}

func TestMaybeReclaimDoesNotSkipConcurrentThresholdCrossDuringDrain(t *testing.T) {
	Reclaim()

	origDrain := drainFinalizersFn
	t.Cleanup(func() {
		reclaimMu.Lock()
		drainFinalizersFn = origDrain
		reclaimMu.Unlock()
	})

	enteredFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32

	reclaimMu.Lock()
	drainFinalizersFn = func() {
		if calls.Add(1) == 1 {
			close(enteredFirst)
			<-releaseFirst
		}
	}
	reclaimMu.Unlock()

	beforeReclaims := reclaimCount.Load()

	// Goroutine A triggers a reclaim and blocks inside drainFinalizersFn after
	// pendingOps and pendingBytes have been zeroed.
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		MaybeReclaim(DefaultReclaimBytes)
	}()

	<-enteredFirst

	// While A is draining, Goroutine B crosses DefaultReclaimBytes with newly
	// dropped C++ arena work and blocks on reclaimMu.
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		MaybeReclaim(DefaultReclaimBytes)
	}()

	// Wait until B has recorded its pendingBytes before letting A finish.
	for pendingBytes.Load() < DefaultReclaimBytes {
		runtime.Gosched()
	}

	close(releaseFirst)
	<-doneA
	<-doneB

	assert.Equal(t, int32(2), calls.Load(), "B must run a second drain for work dropped after A's snapshot")
	assert.Equal(t, beforeReclaims+2, reclaimCount.Load())
	assert.Zero(t, pendingBytes.Load())
	assert.Zero(t, pendingOps.Load())
}

func TestLockedParseHelpers(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	var scriptStmts int
	err := ParseScriptLocked("DECLARE x INT64 DEFAULT 1; SELECT x;", func(out *googlesql.ParserOutput) error {
		script, sErr := out.Script()
		if sErr != nil {
			return sErr
		}

		sl, listErr := script.StatementListNode()
		if listErr != nil {
			return listErr
		}

		n, numErr := sl.NumChildren()
		if numErr != nil {
			return numErr
		}

		scriptStmts = int(n)

		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, scriptStmts)

	// Nil callback is safe.
	require.NoError(t, ParseScriptLocked("SELECT 1;", nil))
	require.NoError(t, ParseStatementLocked("SELECT 1", nil))

	// Callback error propagates.
	errBoom := errors.New("callback boom")
	require.ErrorIs(t, ParseStatementLocked("SELECT 1", func(*googlesql.ParserOutput) error {
		return errBoom
	}), errBoom)

	// Too many LanguageOptions returns ErrTooManyLanguageOptions.
	langA := WithLockResult(DefaultLanguageOptions)
	langB := WithLockResult(DefaultLanguageOptions)
	require.ErrorIs(t, ParseScriptLocked("SELECT 1;", nil, langA, langB), ErrTooManyLanguageOptions)
	require.ErrorIs(t, ParseStatementLocked("SELECT 1", nil, langA, langB), ErrTooManyLanguageOptions)

	// Nil resume returns ErrNilParseResumeLocation.
	require.ErrorIs(t, ParseNextStatementLocked(nil, nil), ErrNilParseResumeLocation)
	require.ErrorIs(t, ParseNextScriptStatementLocked(nil, nil), ErrNilParseResumeLocation)

	// ParseNextScriptStatementLocked iterates through procedural + query statements.
	const multiSQL = "DECLARE x INT64 DEFAULT 1; SELECT x; SELECT 2;"
	resume, err := WithLockErr(func() (*googlesql.ParseResumeLocation, error) {
		return googlesql.NewParseResumeLocationFromString(multiSQL)
	})
	require.NoError(t, err)

	seen := 0
	for {
		pos, posErr := WithLockErr(resume.BytePosition)
		require.NoError(t, posErr)
		if int(pos) >= len(multiSQL) {
			break
		}

		require.NoError(t, ParseNextScriptStatementLocked(resume, func(out *googlesql.ParserOutput) error {
			require.NotNil(t, out)
			stmt, sErr := out.Statement()
			require.NoError(t, sErr)
			require.NotNil(t, stmt)
			seen++

			return nil
		}))
	}
	assert.Equal(t, 3, seen)
}

type linearMemoryReport struct {
	reserveBytes int64
	growBytes    int64
	growAllocs   int64
}

// measureWASMLinearMemory reads Go's runtime memory profile after forcing a
// full GC + finalizer drain to report the live bytes allocated by
// googlesqlwasm2go.NewWithWASIReserve (initial 43.52 MiB reserve) and
// googlesqlwasm2go/base.MemoryGrow (0 when linear memory stays within the
// initial reserve, >= 87.03 MiB if linear memory doubled).
func measureWASMLinearMemory() linearMemoryReport {
	Reclaim()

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

	var rep linearMemoryReport
	for i := range recs {
		r := &recs[i]
		frames := runtime.CallersFrames(r.Stack())
		for {
			f, more := frames.Next()
			if strings.Contains(f.Function, "NewWithWASIReserve") {
				rep.reserveBytes += r.InUseBytes()

				break
			}

			if strings.Contains(f.Function, "base.MemoryGrow") {
				rep.growBytes += r.InUseBytes()
				rep.growAllocs += r.AllocObjects

				break
			}

			if !more {
				break
			}
		}
	}

	return rep
}

const (
	wasmMemSubprocEnv = "BQLANG_WASM_MEM_SUBPROC"
	// initialReserveMinBytes verifies runtime.MemProfile actually observes
	// googlesqlwasm2go's 45,629,440-byte (43.52 MiB) initial reservation so
	// growBytes == 0 assertions can never pass vacuously.
	initialReserveMinBytes = 45_000_000

	complexQueryTemplate = `
-- Monthly revenue cohort breakdown
with raw_orders as (
  select o.order_id, o.customer_id, date_trunc(o.created_at, month) as order_month,
         sum(oi.quantity * oi.unit_price) as gross_amount,
         countif(oi.discount_amount > 0) as discounted_items
  from sales.orders as o
  inner join sales.order_items as oi on o.order_id = oi.order_id
  left join sales.customers as c on o.customer_id = c.customer_id and c.is_active = true
  where o.status in ('PAID', 'SHIPPED') and o.created_at >= timestamp('2025-01-01')
  group by all
),
ranked as (
  select order_id, customer_id, order_month, gross_amount, discounted_items,
         row_number() over (partition by customer_id order by order_month desc) as rn,
         case when gross_amount >= 1000 then 'enterprise' when gross_amount >= 200 then 'mid' else 'smb' end as tier
  from raw_orders
)
select order_month, tier, count(distinct customer_id) as customers, sum(gross_amount) as revenue
from ranked
where rn <= 12
group by 1, 2
qualify rank() over (partition by order_month order by revenue desc) <= 5
order by order_month desc, revenue desc
`
)

func buildComplexScript(stmts int) string {
	var b strings.Builder
	b.Grow(stmts * (len(complexQueryTemplate) + 4))
	for range stmts {
		b.WriteString(complexQueryTemplate)
		b.WriteString(";\n")
	}

	return b.String()
}

func buildSimpleScript(stmts int) string {
	var b strings.Builder
	for i := range stmts {
		fmt.Fprintf(&b,
			"SELECT a_%d, SUM(b_%d) AS total_%d, COUNT(*) AS cnt FROM `proj.ds.tbl_%d` WHERE dt >= DATE '2026-01-01' GROUP BY a_%d HAVING total_%d > %d;\n",
			i, i, i, i%20, i, i, i,
		)
	}

	return b.String()
}

func runIsolatedWASMMemorySubproc(t *testing.T, testName string) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), wasmMemSubprocEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "subprocess %s failed:\n%s", testName, string(out))
	t.Log(strings.TrimSpace(string(out)))
}

// TestWASMLinearMemoryBound_UnreclaimedNegativeControl verifies that the
// profiler reliably detects base.MemoryGrow when ParseScript is called in a
// tight loop without reclamation, proving the positive bound tests cannot pass
// vacuously.
func TestWASMLinearMemoryBound_UnreclaimedNegativeControl(t *testing.T) {
	if os.Getenv(wasmMemSubprocEnv) != "1" {
		t.Parallel()
		runIsolatedWASMMemorySubproc(t, "TestWASMLinearMemoryBound_UnreclaimedNegativeControl")

		return
	}

	require.NoError(t, Init())
	po, err := NewParserOptions()
	require.NoError(t, err)

	script := buildSimpleScript(120)
	errOpts := DefaultErrorMessageOptions()
	// Hold outputs only for the loop duration? No — even dropping outputs
	// immediately without MaybeReclaim lets C++ arenas outpace Go's GC and
	// trigger permanent base.MemoryGrow doubling to 87.03 MiB.
	for range 60 {
		out, parseErr := WithLockErr(func() (*googlesql.ParserOutput, error) {
			return googlesql.ParseScript(script, po, errOpts)
		})
		require.NoError(t, parseErr)
		require.NotNil(t, out)
	}

	rep := measureWASMLinearMemory()
	t.Logf("Unreclaimed control (60x ParseScript(120)): reserve=%.2f MiB grow=%.2f MiB (allocs=%d)",
		float64(rep.reserveBytes)/(1<<20), float64(rep.growBytes)/(1<<20), rep.growAllocs)
	assert.Positive(t, rep.growBytes, "expected unreclaimed ParseScript loop to trigger base.MemoryGrow")
}

// TestWASMLinearMemoryBound_ParseScript200x120 verifies that 200 consecutive
// ParseScriptLocked calls on a 120-statement (~3,000-line, ~133 KiB) BigQuery
// script stay strictly within googlesqlwasm2go's initial 43.52 MiB linear
// memory reserve without triggering base.MemoryGrow (87.03 MiB / 174.06 MiB).
func TestWASMLinearMemoryBound_ParseScript200x120(t *testing.T) {
	if os.Getenv(wasmMemSubprocEnv) != "1" {
		t.Parallel()
		runIsolatedWASMMemorySubproc(t, "TestWASMLinearMemoryBound_ParseScript200x120")

		return
	}

	require.NoError(t, Init())
	script := buildComplexScript(120)

	for range 200 {
		var stmtCount int
		err := ParseScriptLocked(script, func(out *googlesql.ParserOutput) error {
			sc, sErr := out.Script()
			if sErr != nil {
				return sErr
			}

			sl, lErr := sc.StatementListNode()
			if lErr != nil {
				return lErr
			}

			n, nErr := sl.NumChildren()
			if nErr != nil {
				return nErr
			}

			stmtCount = int(n)

			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 120, stmtCount)
	}

	rep := measureWASMLinearMemory()
	t.Logf("ParseScriptLocked(120 complex stmts) x 200: reserve=%.2f MiB grow=%.2f MiB (allocs=%d)",
		float64(rep.reserveBytes)/(1<<20), float64(rep.growBytes)/(1<<20), rep.growAllocs)
	assert.GreaterOrEqual(t, rep.reserveBytes, int64(initialReserveMinBytes))
	assert.Zero(t, rep.growBytes, "WASM linear memory doubled past initial 43.52 MiB reserve")
}

// TestWASMLinearMemoryBound_3000StmtsParseAndAnalyze verifies that streaming
// 3,000 statements through ParseNextScriptStatementLocked and analyzing 3,000
// statements with MaybeReclaim stays strictly inside the initial 43.52 MiB
// linear memory reserve.
func TestWASMLinearMemoryBound_3000StmtsParseAndAnalyze(t *testing.T) {
	if os.Getenv(wasmMemSubprocEnv) != "1" {
		t.Parallel()
		runIsolatedWASMMemorySubproc(t, "TestWASMLinearMemoryBound_3000StmtsParseAndAnalyze")

		return
	}

	require.NoError(t, Init())
	script := buildSimpleScript(3000)

	resume, err := WithLockErr(func() (*googlesql.ParseResumeLocation, error) {
		return googlesql.NewParseResumeLocationFromString(script)
	})
	require.NoError(t, err)

	parsed := 0
	for {
		pos, posErr := WithLockErr(resume.BytePosition)
		require.NoError(t, posErr)
		if int(pos) >= len(script) {
			break
		}

		require.NoError(t, ParseNextScriptStatementLocked(resume, func(out *googlesql.ParserOutput) error {
			stmt, sErr := out.Statement()
			if sErr != nil {
				return sErr
			}
			if stmt == nil {
				return errors.New("nil statement")
			}
			parsed++

			return nil
		}))
	}
	require.Equal(t, 3000, parsed)

	ao, tf, err := NewAnalyzerOptions()
	require.NoError(t, err)

	cat, err := WithLockErr(func() (*googlesql.SimpleCatalog, error) {
		c, cErr := googlesql.NewSimpleCatalog("bound_cat", tf)
		if cErr != nil {
			return nil, cErr
		}

		if addErr := c.AddBuiltinFunctionsAndTypes(&googlesql.BuiltinFunctionOptions{
			LanguageOptions: DefaultLanguageOptions(),
		}); addErr != nil {
			return nil, addErr
		}

		return c, nil
	})
	require.NoError(t, err)

	for i := range 3000 {
		sql := fmt.Sprintf("SELECT %d AS a, %d + 1 AS b, CAST(%d AS STRING) AS s", i, i, i)
		_, aErr := WithLockErr(func() (struct{}, error) {
			out, analyzeErr := googlesql.AnalyzeStatement(sql, ao, cat, tf)
			if analyzeErr != nil {
				return struct{}{}, analyzeErr
			}

			_, rErr := out.ResolvedStatement()

			return struct{}{}, rErr
		})
		require.NoError(t, aErr)
		MaybeReclaim(len(sql))
	}

	rep := measureWASMLinearMemory()
	t.Logf("3000 ParseNextScriptStatementLocked + 3000 AnalyzeStatement: reserve=%.2f MiB grow=%.2f MiB (allocs=%d)",
		float64(rep.reserveBytes)/(1<<20), float64(rep.growBytes)/(1<<20), rep.growAllocs)
	assert.GreaterOrEqual(t, rep.reserveBytes, int64(initialReserveMinBytes))
	assert.Zero(t, rep.growBytes, "WASM linear memory doubled past initial 43.52 MiB reserve")
}

// TestWASMLinearMemoryBound_60DocumentSwitches verifies that switching across
// 60 distinct 120-statement documents (parsing each document and analyzing its
// statements with MaybeReclaim) stays inside the initial 43.52 MiB reserve.
func TestWASMLinearMemoryBound_60DocumentSwitches(t *testing.T) {
	if os.Getenv(wasmMemSubprocEnv) != "1" {
		t.Parallel()
		runIsolatedWASMMemorySubproc(t, "TestWASMLinearMemoryBound_60DocumentSwitches")

		return
	}

	require.NoError(t, Init())
	ao, tf, err := NewAnalyzerOptions()
	require.NoError(t, err)

	cat, err := WithLockErr(func() (*googlesql.SimpleCatalog, error) {
		c, cErr := googlesql.NewSimpleCatalog("switch_cat", tf)
		if cErr != nil {
			return nil, cErr
		}

		if addErr := c.AddBuiltinFunctionsAndTypes(&googlesql.BuiltinFunctionOptions{
			LanguageOptions: DefaultLanguageOptions(),
		}); addErr != nil {
			return nil, addErr
		}

		return c, nil
	})
	require.NoError(t, err)

	baseDoc := buildSimpleScript(120)
	for doc := range 60 {
		sql := fmt.Sprintf("-- workbook %d\n%s", doc, baseDoc)
		require.NoError(t, ParseScriptLocked(sql, func(out *googlesql.ParserOutput) error {
			sc, sErr := out.Script()
			if sErr != nil {
				return sErr
			}
			sl, lErr := sc.StatementListNode()
			if lErr != nil {
				return lErr
			}
			n, nErr := sl.NumChildren()
			if nErr != nil {
				return nErr
			}
			if n != 120 {
				return fmt.Errorf("got %d stmts, want 120", n)
			}

			return nil
		}))

		// Also analyze several statements per document switch.
		for s := range 10 {
			stmtSQL := fmt.Sprintf("SELECT %d AS doc_id, %d AS stmt_id, @@project_id AS proj", doc, s)
			_, aErr := WithLockErr(func() (struct{}, error) {
				out, err := googlesql.AnalyzeStatement(stmtSQL, ao, cat, tf)
				if err != nil {
					return struct{}{}, err
				}
				_, rErr := out.ResolvedStatement()

				return struct{}{}, rErr
			})
			require.NoError(t, aErr)
			MaybeReclaim(len(stmtSQL))
		}
	}

	rep := measureWASMLinearMemory()
	t.Logf("60 document switches (120 stmts each + 600 analyzes): reserve=%.2f MiB grow=%.2f MiB (allocs=%d)",
		float64(rep.reserveBytes)/(1<<20), float64(rep.growBytes)/(1<<20), rep.growAllocs)
	assert.GreaterOrEqual(t, rep.reserveBytes, int64(initialReserveMinBytes))
	assert.Zero(t, rep.growBytes, "WASM linear memory doubled past initial 43.52 MiB reserve")
}
