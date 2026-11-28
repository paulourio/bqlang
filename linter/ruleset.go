// Package linter provides the pure-Go BigQuery SQL linting engine, rule
// registry, inline suppression parser, and multi-pass autofix orchestration.
package linter

import (
	"math/bits"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter/rules"
)

// RuleID uniquely identifies a registered lint rule in [0, MaxRules).
type RuleID uint16

const (
	// MaxRules is the fixed bitset capacity of RuleSet.
	MaxRules = 256

	// InvalidRuleID is the sentinel value returned when a rule lookup fails.
	InvalidRuleID = RuleID(^uint16(0))

	// MaxFlatKind is the total number of ASTNodeKind slots indexed by ASTDispatcher.
	MaxFlatKind = sqlir.NumASTNodeKinds
)

// RuleSet is a stack-allocated 256-bit mask of RuleID values.
// All methods use value receivers so RuleSet behaves as a pure value type.
type RuleSet [4]uint64

// Has reports whether id is present in s.
func (s RuleSet) Has(id RuleID) bool {
	if int(id) >= MaxRules {
		return false
	}

	return (s[id>>6] & (uint64(1) << (id & 63))) != 0
}

// With returns a copy of s with id added.
func (s RuleSet) With(id RuleID) RuleSet {
	if int(id) >= MaxRules {
		return s
	}

	s[id>>6] |= uint64(1) << (id & 63)

	return s
}

// Without returns a copy of s with id removed.
func (s RuleSet) Without(id RuleID) RuleSet {
	if int(id) >= MaxRules {
		return s
	}

	s[id>>6] &^= uint64(1) << (id & 63)

	return s
}

// Or returns the union of s and other.
func (s RuleSet) Or(other RuleSet) RuleSet {
	return RuleSet{
		s[0] | other[0],
		s[1] | other[1],
		s[2] | other[2],
		s[3] | other[3],
	}
}

// And returns the intersection of s and other.
func (s RuleSet) And(other RuleSet) RuleSet {
	return RuleSet{
		s[0] & other[0],
		s[1] & other[1],
		s[2] & other[2],
		s[3] & other[3],
	}
}

// AndNot returns s with all bits in other cleared.
func (s RuleSet) AndNot(other RuleSet) RuleSet {
	return RuleSet{
		s[0] &^ other[0],
		s[1] &^ other[1],
		s[2] &^ other[2],
		s[3] &^ other[3],
	}
}

// Intersects reports whether s and other share at least one RuleID.
func (s RuleSet) Intersects(other RuleSet) bool {
	return (s[0]&other[0])|(s[1]&other[1])|(s[2]&other[2])|(s[3]&other[3]) != 0
}

// IsEmpty reports whether s contains zero rules.
func (s RuleSet) IsEmpty() bool {
	return (s[0] | s[1] | s[2] | s[3]) == 0
}

// Count returns the number of RuleIDs set in s.
func (s RuleSet) Count() int {
	return bits.OnesCount64(s[0]) +
		bits.OnesCount64(s[1]) +
		bits.OnesCount64(s[2]) +
		bits.OnesCount64(s[3])
}

// ForEach invokes fn for every RuleID in s in ascending order until fn returns false.
func (s RuleSet) ForEach(fn func(RuleID) bool) {
	if fn == nil {
		return
	}

	for word, w := range s {
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			id := toRuleID(word, bit)
			if id == InvalidRuleID {
				continue
			}

			if !fn(id) {
				return
			}
		}
	}
}

func toRuleID(word, bit int) RuleID {
	raw := word*64 + bit
	if raw < 0 || raw >= MaxRules {
		return InvalidRuleID
	}

	return RuleID(raw)
}

// ASTDispatcher routes FlatAST nodes to subscribed rule handlers in a single
// preorder pass, pruned upfront via TokenTriggerMask and FlatAST.KindPresent.
type ASTDispatcher struct {
	byKind           [MaxFlatKind]RuleSet
	requiredTokens   [MaxRules]syntax.TokenTriggerMask
	requiredAllKinds [MaxRules][8]uint64
	hasASTHandler    RuleSet
	handlers         [MaxRules]func(*rules.ASTContext, uint32)
	codes            [MaxRules]string
}

// Register binds an AST node handler for rule id across astKinds with optional
// TokenTriggerMask and RequiredKinds preconditions.
func (d *ASTDispatcher) Register(
	id RuleID,
	code string,
	reqTokens syntax.TokenTriggerMask,
	astKinds, reqKinds []googlesql.ASTNodeKind,
	fn func(*rules.ASTContext, uint32),
) {
	if d == nil || int(id) >= MaxRules || fn == nil {
		return
	}

	d.codes[id] = code
	d.requiredTokens[id] = reqTokens
	d.handlers[id] = fn
	d.hasASTHandler = d.hasASTHandler.With(id)

	var kindMask [8]uint64
	sqlir.SetKindMask(&kindMask, reqKinds...)
	d.requiredAllKinds[id] = kindMask

	for _, kind := range astKinds {
		if kind >= 0 && int(kind) < MaxFlatKind {
			d.byKind[kind] = d.byKind[kind].With(id)
		}
	}
}

// PruneStatement filters active AST rules down to those whose required lexical
// triggers and AST node kinds are all present in the statement.
func (d *ASTDispatcher) PruneStatement(
	active RuleSet,
	mask syntax.TokenTriggerMask,
	kindPresent *[8]uint64,
) RuleSet {
	if d == nil {
		return RuleSet{}
	}

	candidate := active.And(d.hasASTHandler)
	if candidate.IsEmpty() {
		return candidate
	}

	pruned := candidate
	candidate.ForEach(func(id RuleID) bool {
		if !mask.Has(d.requiredTokens[id]) {
			pruned = pruned.Without(id)

			return true
		}

		if kindPresent != nil && !hasAllKinds(kindPresent, &d.requiredAllKinds[id]) {
			pruned = pruned.Without(id)
		}

		return true
	})

	return pruned
}

func hasAllKinds(present, required *[8]uint64) bool {
	for w := range required {
		if (present[w] & required[w]) != required[w] {
			return false
		}
	}

	return true
}

// Dispatch invokes all active AST handlers subscribed to each node kind in
// flatAST.Nodes during a single sequential pass.
func (d *ASTDispatcher) Dispatch(ctx *rules.ASTContext, flatAST *sqlir.FlatAST, stmtActive RuleSet) {
	if d == nil || ctx == nil || flatAST == nil || stmtActive.IsEmpty() {
		return
	}

	for idx := range flatAST.Nodes {
		kind := flatAST.Nodes[idx].Kind
		if int(kind) >= MaxFlatKind {
			continue
		}

		triggered := d.byKind[kind].And(stmtActive)
		for word, bits64 := range triggered {
			for bits64 != 0 {
				bit := bits.TrailingZeros64(bits64)
				bits64 &= bits64 - 1
				id := toRuleID(word, bit)
				if id == InvalidRuleID {
					continue
				}

				ctx.SetCurrentCode(d.codes[id])
				d.handlers[id](ctx, uint32(idx))
			}
		}
	}
}
