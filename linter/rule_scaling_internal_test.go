package linter

import (
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// scalingInput generates an adversarial input of size n; the scaling tests
// compare size small against 2*small.
type scalingInput struct {
	name  string
	gen   func(n int) string
	small int
}

var ruleScalingInputs = []scalingInput{
	{name: "call_pyramid", gen: benchdata.DeepNesting, small: 75},
	{name: "subqueries", gen: benchdata.DeepSubqueries, small: 80},
	{name: "cte_chain", gen: benchdata.CTEChain, small: 400},
	{name: "wide_select", gen: benchdata.WideSelect, small: 100},
	{name: "wide_predicate", gen: benchdata.WidePredicate, small: 100},
}

// ruleScalingLimit is the largest allowed growth of a rule's cost when its
// input doubles. Linear growth is about 2x; quadratic is about 4x, but a
// quadratic term hidden under a large linear one shows as less, so the
// inputs are sized for the quadratic term to dominate.
const ruleScalingLimit = 2.8

// superlinearRules maps "CODE/input" to why that rule may grow faster than
// linearly on that input.
var superlinearRules = map[string]string{}

// noopRuleCode selects BQP001, which needs --resolve and so does nothing
// here: its cost is the rule phase every selection pays.
const noopRuleCode = "BQP001"

// ruleCostMetric is a load-independent cost of the rule phase. measure
// runs fn once and returns its cost; slack absorbs measurement noise on
// rules whose cost is near zero.
type ruleCostMetric struct {
	unit    string
	runs    int
	slack   float64
	measure func(fn func()) float64
}

// TestRuleAllocsScaleLinearly asserts that every implemented rule, run
// alone, allocates about linearly more when an adversarial input doubles.
// It measures the rule phase only (lint rules, noqa, sorting) on a fresh
// copy of the parsed input, so the shared parse cannot hide a rule's
// growth.
func TestRuleAllocsScaleLinearly(t *testing.T) {
	if testing.Short() {
		t.Skip("parses large adversarial inputs")
	}

	var ms runtime.MemStats
	assertRulesScaleLinearly(t, ruleCostMetric{
		unit:  "allocs",
		runs:  1,
		slack: 16,
		measure: func(fn func()) float64 {
			runtime.ReadMemStats(&ms)
			before := ms.Mallocs
			fn()
			runtime.ReadMemStats(&ms)

			return float64(ms.Mallocs - before)
		},
	})
}

// TestRuleBytesScaleLinearly catches a rule that copies text quadratic in
// its input, such as a fix that copies every nested subquery's body: the
// copies are one allocation each, and bulk copies retire few instructions,
// so only the byte count shows them.
func TestRuleBytesScaleLinearly(t *testing.T) {
	if testing.Short() {
		t.Skip("parses large adversarial inputs")
	}

	var ms runtime.MemStats
	assertRulesScaleLinearly(t, ruleCostMetric{
		unit:  "bytes",
		runs:  1,
		slack: 16 << 10,
		measure: func(fn func()) float64 {
			runtime.ReadMemStats(&ms)
			before := ms.TotalAlloc
			fn()
			runtime.ReadMemStats(&ms)

			return float64(ms.TotalAlloc - before)
		},
	})
}

// TestRuleInstructionsScaleLinearly is the CPU counterpart of
// TestRuleAllocsScaleLinearly: a rule that walks to the root from every
// node allocates nothing extra but retires quadratically more
// instructions. Instruction counts, unlike timings, do not depend on host
// load. The test skips where hardware performance counters are
// unavailable.
func TestRuleInstructionsScaleLinearly(t *testing.T) {
	if testing.Short() {
		t.Skip("parses large adversarial inputs")
	}

	counter, err := newInsnCounter()
	if err != nil {
		t.Skipf("instruction counter unavailable: %v", err)
	}
	defer counter.close()

	assertRulesScaleLinearly(t, ruleCostMetric{
		unit:  "instructions",
		runs:  5,
		slack: 100_000,
		measure: func(fn func()) float64 {
			runtime.GC()
			before := counter.read()
			fn()

			return float64(counter.read() - before)
		},
	})
}

func assertRulesScaleLinearly(t *testing.T, metric ruleCostMetric) {
	t.Helper()

	l, err := New(WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	codes := implementedRuleCodes()
	effs := make([]effectiveConfig, len(codes))
	for i, code := range codes {
		effs[i], err = l.resolveEffectiveConfig(CheckOptions{
			Filename:  "scaling.sql",
			Overrides: &bqconfig.LintOverrides{Select: []string{code}, SelectDefined: true},
		})
		require.NoError(t, err)
	}

	var failures []string
	for _, in := range ruleScalingInputs {
		small := prepareScalingInput(t, l, in.gen(in.small))
		large := prepareScalingInput(t, l, in.gen(2*in.small))
		for i, code := range codes {
			if _, ok := superlinearRules[code+"/"+in.name]; ok {
				continue
			}

			s := measureRulePhase(t, l, small, effs[i], metric)
			g := measureRulePhase(t, l, large, effs[i], metric)
			if g > ruleScalingLimit*s+metric.slack {
				failures = append(failures, fmt.Sprintf(
					"%s on %s: %.0f -> %.0f %s (x%.2f) when the input doubles",
					code, in.name, s, g, metric.unit, g/max(s, 1),
				))
			}
		}
	}

	require.Empty(t, failures, "rules growing faster than linearly:\n%s", strings.Join(failures, "\n"))
}

// implementedRuleCodes returns the no-op baseline followed by every other
// implemented rule.
func implementedRuleCodes() []string {
	codes := []string{noopRuleCode}
	for _, m := range globalRegistry.rules {
		if m.Implemented && m.Code != noopRuleCode {
			codes = append(codes, m.Code)
		}
	}

	return codes
}

func prepareScalingInput(t *testing.T, l *Linter, src string) PreparedInput {
	t.Helper()

	opts := CheckOptions{Filename: "scaling.sql"}
	parsed, err := l.ParseInput(t.Context(), src, opts)
	require.NoError(t, err)
	prepared, err := l.AnalyzeParsed(t.Context(), parsed, nil)
	require.NoError(t, err)

	for _, st := range prepared.Statements {
		require.NoError(t, st.ParseErr)
		require.NotNil(t, st.FlatAST)
	}

	return prepared
}

// measureRulePhase returns the median cost of checkPreparedWithConfig over
// metric.runs runs after one warm-up run. Every run gets a fresh copy of
// the FlatAST headers so the lazily built scope index is charged to the
// rule that needs it, as in a real Check.
func measureRulePhase(t *testing.T, l *Linter, prepared PreparedInput, eff effectiveConfig, metric ruleCostMetric) float64 {
	t.Helper()

	run := func(in PreparedInput) func() {
		return func() {
			_, err := l.checkPreparedWithConfig(t.Context(), in, eff)
			require.NoError(t, err)
		}
	}

	run(freshPreparedInput(prepared))()

	costs := make([]float64, metric.runs)
	for i := range costs {
		costs[i] = metric.measure(run(freshPreparedInput(prepared)))
	}

	slices.Sort(costs)

	return costs[len(costs)/2]
}

// freshPreparedInput copies in with new FlatAST headers that share the
// immutable arenas but not the lazily built scope index.
func freshPreparedInput(in PreparedInput) PreparedInput {
	in.Statements = slices.Clone(in.Statements)
	for i := range in.Statements {
		a := in.Statements[i].FlatAST
		if a == nil {
			continue
		}

		in.Statements[i].FlatAST = &sqlir.FlatAST{
			SQL:          a.SQL,
			Nodes:        a.Nodes,
			ExprHashes:   a.ExprHashes,
			KindPresent:  a.KindPresent,
			AuxPayloads:  a.AuxPayloads,
			Strings:      a.Strings,
			Tokens:       a.Tokens,
			TriggerMask:  a.TriggerMask,
			UsedFallback: a.UsedFallback,
			Truncated:    a.Truncated,
		}
	}

	return in
}

// TestFreshPreparedInputCopiesEveryField fails when FlatAST gains an
// exported field that freshPreparedInput does not copy.
func TestFreshPreparedInputCopiesEveryField(t *testing.T) {
	var exported []string
	for f := range reflect.TypeFor[sqlir.FlatAST]().Fields() {
		if f.IsExported() {
			exported = append(exported, f.Name)
		}
	}

	require.Equal(t, []string{
		"SQL", "Nodes", "ExprHashes", "KindPresent", "AuxPayloads",
		"Strings", "Tokens", "TriggerMask", "UsedFallback", "Truncated",
	}, exported)
}
