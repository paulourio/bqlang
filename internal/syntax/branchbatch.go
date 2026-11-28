package syntax

import (
	"cmp"
	"slices"
	"strings"
)

// BranchSplitBudget caps, per ResolveBranches call, the extra projections
// spent narrowing down which branches of a failed batched parse are broken.
// Bisection needs at most 2k-2 extra projections for a batch of k branches,
// so documents with up to 32 batched secondary branches always reach
// single-branch precision; beyond that, an error-heavy template costs at most
// this many additional projections and parses.
const BranchSplitBudget = 64

// BranchStatement is one statement of a branch projection that overlaps the
// branch body, with the caller's parse result for it.
type BranchStatement[R any] struct {
	Span   StatementSpan
	SQL    string
	Result R
}

// BranchResolution describes how one secondary branch was checked.
type BranchResolution[R any] struct {
	Branch BranchSpan
	// Projection is the projection the branch was checked in. When Isolated
	// is false it also activates other, compatible branches.
	Projection *ProjectedSQL
	// Statements lists, in source order, the non-blank statements of
	// Projection overlapping the branch body; it is empty for a branch whose
	// body could not be projected as its own projection projects it.
	Statements []BranchStatement[R]
	// Isolated reports that Projection activates only this branch, so it is
	// byte-identical to ProjectBranch(src, tokens, Branch).
	Isolated bool
}

// ResolveBranches checks every secondary branch with as few projections and
// parses as possible.
//
// Checking each branch in its own ProjectBranch projection costs one
// full-document projection and one parse of every statement overlapping the
// branch, which is quadratic for a statement holding many Jinja blocks.
// Instead, branches are packed into layers of compatible branches (no two
// demand different branches of the same block) and each layer is projected
// and parsed once. parse reports whether a statement parsed cleanly; it is
// called once per distinct overlapping statement of each projection.
//
// A branch whose statements all parse cleanly in a layer is accepted from
// that layer. The other branches of a layer are bisected into smaller
// projections until each is clean or isolated, within BranchSplitBudget
// extra projections; once the budget is spent, the remaining branches keep
// the batched projection their failure was observed in.
//
// Layers never activate a branch nested inside another member's body, and
// an expression in a member's body is projected as the member's own
// projection projects it; a member whose body holds an expression this
// cannot be decided for is retried in smaller projections like a failing
// one, and keeps no statements once the budget is spent. Each body is
// therefore projected as ProjectBranch projects it; only the surrounding
// text can differ. Results therefore match per-branch checking except when a
// batched projection parses cleanly although the branch's isolated
// projection does not, because another member of the layer completes the
// statement around it: an error inside the body is then masked, and parser
// tokens of that statement become available.
//
// The resolution for branches[i] is at index i.
func ResolveBranches[R any](
	src string,
	tokens []Token,
	branches []BranchSpan,
	parse func(stmtSQL string) (R, bool),
) []BranchResolution[R] {
	if len(branches) == 0 {
		return nil
	}
	if tokens == nil {
		tokens = Scan(src)
	}

	r := branchResolver[R]{
		src:      src,
		tokens:   tokens,
		branches: branches,
		parse:    parse,
		budget:   BranchSplitBudget,
		out:      make([]BranchResolution[R], len(branches)),
	}
	for _, layer := range branchLayers(analyzeJinjaBlocks(src, tokens), branches) {
		r.resolve(layer)
	}

	return r.out
}

type branchResolver[R any] struct {
	src      string
	tokens   []Token
	branches []BranchSpan
	parse    func(string) (R, bool)
	budget   int
	out      []BranchResolution[R]
}

type parsedSlot[R any] struct {
	result R
	ok     bool
	done   bool
}

// resolve projects the branches at indices set together and records a
// resolution for each; branches with a failing statement are retried in
// smaller sets.
func (r *branchResolver[R]) resolve(set []int) {
	targets := make([]BranchSpan, len(set))
	for i, bi := range set {
		targets[i] = r.branches[bi]
	}

	bp := projectBatch(r.src, r.tokens, targets)
	proj := &bp.ProjectedSQL
	spans := SplitStatements(proj.SQL, nil)
	slots := make([]parsedSlot[R], len(spans))
	isolated := len(set) == 1

	var suspects []int
	for _, bi := range set {
		br := r.branches[bi]
		stmts, clean := r.branchStatements(proj, spans, slots, br)
		tainted := bp.tainted[br.TagStart]
		if tainted {
			stmts = nil
		}
		r.out[bi] = BranchResolution[R]{
			Branch:     br,
			Projection: proj,
			Statements: stmts,
			Isolated:   isolated,
		}
		if (!clean || tainted) && !isolated {
			suspects = append(suspects, bi)
		}
	}

	r.bisect(suspects)
}

func (r *branchResolver[R]) bisect(suspects []int) {
	if len(suspects) == 0 {
		return
	}

	halves := [][]int{suspects}
	if len(suspects) > 1 {
		mid := len(suspects) / 2
		halves = [][]int{suspects[:mid], suspects[mid:]}
	}
	for _, half := range halves {
		if r.budget == 0 {
			return
		}
		r.budget--
		r.resolve(half)
	}
}

// branchStatements returns the non-blank statements overlapping br's body,
// parsing each on first use, and whether all of them parsed cleanly.
func (r *branchResolver[R]) branchStatements(
	proj *ProjectedSQL,
	spans []StatementSpan,
	slots []parsedSlot[R],
	br BranchSpan,
) ([]BranchStatement[R], bool) {
	shadowBodyStart := proj.OffsetMap.OrigByteToShadow(br.BodyStart)
	shadowBodyEnd := proj.OffsetMap.OrigByteToShadow(br.BodyEnd)

	first, _ := slices.BinarySearchFunc(spans, shadowBodyStart, func(sp StatementSpan, off int) int {
		return cmp.Compare(sp.End, off+1)
	})

	var stmts []BranchStatement[R]
	clean := true
	for i := first; i < len(spans) && spans[i].Start < shadowBodyEnd; i++ {
		sp := spans[i]
		stmtSQL := proj.SQL[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}

		slot := &slots[i]
		if !slot.done {
			slot.result, slot.ok = r.parse(stmtSQL)
			slot.done = true
		}
		clean = clean && slot.ok
		stmts = append(stmts, BranchStatement[R]{Span: sp, SQL: stmtSQL, Result: slot.result})
	}

	return stmts, clean
}

// branchChoice is one block's branch as demanded by a target: the TagStart
// of the secondary branch, or -1 for the primary branch.
type branchChoice struct {
	blockStart int
	tagStart   int
}

const primaryBranchChoice = -1

// branchLayers partitions branch indices into layers whose members can be
// projected together. A branch demands itself in its own block and, in every
// enclosing block that has secondary branches, the branch (primary or
// secondary) whose body contains it. Within a layer no two branches demand
// different branches of one block, and no branch lies inside another
// member's body, so every member's body is projected exactly as
// ProjectBranch projects it (nested blocks at their primary branch). Layers
// are filled first-fit in input order: a statement with many independent
// {% if %}/{% else %} blocks needs one layer per alternative rather than one
// projection per branch.
func branchLayers(blocks map[int]*jinjaBlockMeta, branches []BranchSpan) [][]int {
	paths := branchChoicePaths(blocks, branches)

	var layers []*branchLayer
	for bi, path := range paths {
		var dst *branchLayer
		for _, l := range layers {
			if l.accepts(path) {
				dst = l

				break
			}
		}
		if dst == nil {
			dst = &branchLayer{
				choices:   make(map[int]int, len(path)),
				own:       make(map[int]bool),
				enclosing: make(map[int]bool),
			}
			layers = append(layers, dst)
		}
		dst.add(bi, path)
	}

	out := make([][]int, len(layers))
	for i, l := range layers {
		out[i] = l.members
	}

	return out
}

type branchLayer struct {
	choices   map[int]int  // block start -> demanded branch tag
	own       map[int]bool // blocks owning a member branch
	enclosing map[int]bool // blocks enclosing a member branch
	members   []int
}

// accepts reports whether the branch with path (own block first) can join l.
func (l *branchLayer) accepts(path []branchChoice) bool {
	if l.enclosing[path[0].blockStart] {
		return false
	}
	for i, c := range path {
		if tag, ok := l.choices[c.blockStart]; ok && tag != c.tagStart {
			return false
		}
		if i > 0 && l.own[c.blockStart] {
			return false
		}
	}

	return true
}

func (l *branchLayer) add(bi int, path []branchChoice) {
	for i, c := range path {
		l.choices[c.blockStart] = c.tagStart
		if i == 0 {
			l.own[c.blockStart] = true
		} else {
			l.enclosing[c.blockStart] = true
		}
	}
	l.members = append(l.members, bi)
}

// branchChoicePaths returns, per branch, the choices it demands from its own
// block and from every enclosing branch-bearing block. Block ranges nest, so
// one sweep in offset order with a stack of open blocks finds the enclosing
// blocks of every branch.
func branchChoicePaths(blocks map[int]*jinjaBlockMeta, branches []BranchSpan) [][]branchChoice {
	metas := make([]*jinjaBlockMeta, 0, len(blocks))
	for _, m := range blocks {
		if len(m.branches) > 0 {
			metas = append(metas, m)
		}
	}
	slices.SortFunc(metas, func(a, b *jinjaBlockMeta) int {
		return cmp.Or(cmp.Compare(a.blockStart, b.blockStart), cmp.Compare(b.blockEnd, a.blockEnd))
	})

	order := make([]int, len(branches))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(branches[a].TagStart, branches[b].TagStart)
	})

	paths := make([][]branchChoice, len(branches))
	var open []*jinjaBlockMeta
	next := 0
	for _, bi := range order {
		br := branches[bi]
		pos := br.TagStart
		for next < len(metas) && metas[next].blockStart < pos {
			m := metas[next]
			next++
			open = popClosedBlocks(open, m.blockStart)
			open = append(open, m)
		}
		open = popClosedBlocks(open, pos)

		path := []branchChoice{{blockStart: br.BlockStart, tagStart: br.TagStart}}
		for _, m := range open {
			if m.blockStart == br.BlockStart {
				continue
			}
			path = append(path, branchChoice{blockStart: m.blockStart, tagStart: containingBranchTag(m, pos)})
		}
		paths[bi] = path
	}

	return paths
}

func popClosedBlocks(open []*jinjaBlockMeta, pos int) []*jinjaBlockMeta {
	for len(open) > 0 && open[len(open)-1].blockEnd <= pos {
		open = open[:len(open)-1]
	}

	return open
}

func containingBranchTag(m *jinjaBlockMeta, pos int) int {
	for _, b := range m.branches {
		if b.BodyStart <= pos && pos < b.BodyEnd {
			return b.TagStart
		}
	}

	return primaryBranchChoice
}
