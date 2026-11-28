package linter_test

import (
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
	"github.com/paulourio/bqlang/linter/rules"
)

func TestRuleSetBitOpsAndImmutability(t *testing.T) {
	t.Parallel()

	var empty linter.RuleSet
	assert.True(t, empty.IsEmpty())
	assert.Equal(t, 0, empty.Count())
	assert.False(t, empty.Has(0))
	assert.False(t, empty.Has(linter.InvalidRuleID))
	assert.False(t, empty.Has(linter.MaxRules))

	// Value semantics: With/Without do not mutate receiver.
	s1 := empty.With(0).With(63).With(64).With(129).With(255)
	assert.True(t, empty.IsEmpty())
	assert.False(t, s1.IsEmpty())
	assert.Equal(t, 5, s1.Count())
	assert.True(t, s1.Has(0))
	assert.True(t, s1.Has(63))
	assert.True(t, s1.Has(64))
	assert.True(t, s1.Has(129))
	assert.True(t, s1.Has(255))

	// Out-of-bounds RuleID is a safe no-op.
	sOOB := s1.With(linter.MaxRules).With(linter.InvalidRuleID)
	assert.Equal(t, s1, sOOB)

	s2 := linter.RuleSet{}.With(64).With(200)
	assert.True(t, s1.Intersects(s2))
	assert.False(t, s1.Intersects(linter.RuleSet{}.With(1)))

	union := s1.Or(s2)
	assert.Equal(t, 6, union.Count())
	assert.True(t, union.Has(200))

	inter := s1.And(s2)
	assert.Equal(t, 1, inter.Count())
	assert.True(t, inter.Has(64))

	diff := s1.AndNot(s2)
	assert.Equal(t, 4, diff.Count())
	assert.False(t, diff.Has(64))

	without := s1.Without(0).Without(255).Without(linter.InvalidRuleID)
	assert.Equal(t, 3, without.Count())
	assert.False(t, without.Has(0))
	assert.False(t, without.Has(255))

	var visited []linter.RuleID
	s1.ForEach(func(id linter.RuleID) bool {
		visited = append(visited, id)

		return id < 64
	})
	assert.Equal(t, []linter.RuleID{0, 63, 64}, visited)
}

func TestASTDispatcherPruneAndDispatch(t *testing.T) {
	t.Parallel()

	var disp linter.ASTDispatcher
	var calls []string
	var callIdxs []uint32

	disp.Register(
		1,
		"R001",
		syntax.MaskHasStar,
		[]googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect},
		[]googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstSelectList},
		func(_ *rules.ASTContext, idx uint32) {
			calls = append(calls, "R001")
			callIdxs = append(callIdxs, idx)
		},
	)
	disp.Register(
		65,
		"R065",
		0,
		[]googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstQuery},
		nil,
		func(ctx *rules.ASTContext, idx uint32) {
			calls = append(calls, "R065")
			callIdxs = append(callIdxs, idx)
			ctx.Report(rules.Finding{Message: "hit"})
		},
	)

	active := linter.RuleSet{}.With(1).With(65).With(100) // 100 has no AST handler

	var present [8]uint64
	sqlir.SetKindMask(&present, googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSelect)

	// Missing MaskHasStar and missing ASTSelectList prunes R001, keeping R065.
	pruned := disp.PruneStatement(active, 0, &present)
	assert.False(t, pruned.Has(1))
	assert.True(t, pruned.Has(65))
	assert.False(t, pruned.Has(100))

	// With both MaskHasStar and ASTSelectList present, both R001 and R065 remain.
	sqlir.SetKindMask(&present, googlesql.ASTNodeKindAstSelectList)
	prunedFull := disp.PruneStatement(active, syntax.MaskHasStar, &present)
	assert.True(t, prunedFull.Has(1))
	assert.True(t, prunedFull.Has(65))

	flatAST := &sqlir.FlatAST{
		SQL:         "SELECT 1",
		KindPresent: present,
		TriggerMask: syntax.MaskHasStar,
		Nodes: []sqlir.FlatASTNode{
			{Kind: uint16(googlesql.ASTNodeKindAstQuery)},
			{Kind: uint16(googlesql.ASTNodeKindAstSelect)},
		},
	}

	var reported []rules.Finding
	ctx := rules.NewASTContext("", flatAST.SQL, flatAST, nil, nil, nil, func(f rules.Finding) {
		reported = append(reported, f)
	})
	disp.Dispatch(ctx, flatAST, prunedFull)

	// Node 0 (Query) -> R065; Node 1 (Select) -> R001 then R065 (ascending RuleID).
	assert.Equal(t, []string{"R065", "R001", "R065"}, calls)
	assert.Equal(t, []uint32{0, 1, 1}, callIdxs)
	require.Len(t, reported, 2)
	assert.Equal(t, "R065", reported[0].Code)
	assert.Equal(t, "R065", reported[1].Code)
}
