package syntax

import (
	"cmp"
	"slices"
	"strings"
)

// BranchSplitBudget caps, per ResolveBranches call, the extra projections
// spent narrowing down which branches of a failed batched parse are broken.
// Bisection needs at most 2k-2 extra projections for a batch of k branches
// failing in one statement, so documents with up to 32 such branches always
// reach single-branch precision; beyond that, an error-heavy template costs
// at most this many additional projections and parses.
//
// The cap on reported errors is deliberate. The GoogleSQL parser stops at
// the first error of a statement, so one parse reports at most one error per
// statement, and a failing member is accepted only from a projection in
// which no other member's block reaches its statement. Reporting all k
// failing branches of one n-byte statement therefore takes at least k parses
// of that statement, Θ(k·n) work: the quadratic cost that batching removes.
// Any budget that grows with the number of branches brings it back, so the
// budget is a constant and a document pays at most BranchSplitBudget extra
// projections and parses. When every branch of one statement fails,
// bisection spends 2k-2 projections on k members and reports about 30
// errors; the rest stay masked, never invented, since members left past the
// budget drop the statements that are not their own.
//
// Accepting a member from a failed batch whenever the text before the error
// is its own would yield more errors per parse, but it is unsound: the error
// offset does not bound the text the parser read, because it decides on
// lookahead tokens and grammar actions can report a construct's error at its
// start after reading past it, possibly into another member's body. Testing
// members one by one instead of bisecting would roughly double the yield
// when nearly all fail and cost more when few do; raising this constant has
// the same constant-factor effect.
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
	// Projection overlapping the branch body. When Isolated is false it
	// holds only statements whose result is the branch's own: a statement
	// that failed is listed only if its text is the statement of the
	// branch's own projection, and nothing is listed for a branch whose body
	// could not be projected as its own projection projects it. A left-out
	// statement masks whatever error it holds.
	Statements []BranchStatement[R]
	// Isolated reports that Projection activates only this branch, so it is
	// byte-identical to ProjectBranch(src, tokens, Branch).
	Isolated bool
	// Masked reports that the split budget ran out before the branch was
	// narrowed down: Statements leaves out at least one statement whose
	// result is not the branch's own, so an error in it may be missing.
	// Without the budget, bisection ends with every such branch isolated.
	Masked bool
}

// ResolveBranches checks every secondary branch with as few projections and
// parses as possible.
//
// Checking each branch in its own ProjectBranch projection costs one
// full-document projection and one parse of every statement overlapping the
// branch, which is quadratic for a statement holding many Jinja blocks.
// Instead, branches are packed into layers of compatible branches (no two
// demand different branches of one block) and each layer is projected and
// parsed once. parse reports whether a statement parsed cleanly; it is called
// once per distinct overlapping statement of each projection.
//
// Layers never activate a branch nested inside another member's body, and
// an expression in a member's body is projected as the member's own
// projection projects it, so every body is projected as ProjectBranch
// projects it; only the surrounding text can differ. A batched statement
// overlapping a member's body is therefore the member's own result when it
// parses cleanly (an error inside the body may be masked by another member
// completing the statement, and parser tokens of that statement become
// available), and when its text, from the last statement boundary that both
// projections share, holds no other member's activated block.
//
// A member whose results are all its own is accepted from the layer. The
// others are grouped by the first statement that is not, smaller groups
// first, and bisected into smaller projections until each is accepted or
// isolated, within BranchSplitBudget extra projections. Once the budget is
// spent, the remaining members keep the batched projection without the
// statements that are not their own, so batching can mask an error but never
// report one that per-branch checking does not report.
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
	var pending [][][]int
	for _, layer := range branchLayers(analyzeJinjaBlocks(src, tokens), branches) {
		if groups := r.resolve(layer); len(groups) > 0 {
			pending = append(pending, groups)
		}
	}
	r.bisect(pending)

	return r.out
}

type branchResolver[R any] struct {
	src      string
	tokens   []Token
	branches []BranchSpan
	parse    func(string) (R, bool)
	budget   int
	out      []BranchResolution[R]

	// primarySemis holds the original offset of every ';' that ends a
	// statement of ProjectSQL(src), computed on first use.
	primarySemis map[int]bool
}

type parsedSlot[R any] struct {
	result R
	ok     bool
	done   bool
}

// resolve projects the branches at indices set together and records a
// resolution for each. It returns the members whose resolution is not final,
// grouped by the first statement whose result is not their own.
func (r *branchResolver[R]) resolve(set []int) [][]int {
	targets := make([]BranchSpan, len(set))
	for i, bi := range set {
		targets[i] = r.branches[bi]
	}

	b := resolvedBatch[R]{bp: projectBatch(r.src, r.tokens, targets), isolated: len(set) == 1}
	b.spans = SplitStatements(b.bp.SQL, nil)
	b.slots = make([]parsedSlot[R], len(b.spans))

	var groups pendingGroups
	for _, bi := range set {
		br := r.branches[bi]
		res, key, final := r.resolveMember(&b, br)
		r.out[bi] = res
		if !final {
			groups.add(key, bi)
		}
	}

	return groups.groups
}

// resolvedBatch is one projection being resolved, with the parse results of
// its statements.
type resolvedBatch[R any] struct {
	bp       batchProjection
	spans    []StatementSpan
	slots    []parsedSlot[R]
	isolated bool
	check    *batchCheck // built on first use
}

// resolveMember returns br's resolution from b, keeping only the statements
// whose result is br's own. final is false when one was left out; key is
// then the index of the first such statement.
func (r *branchResolver[R]) resolveMember(b *resolvedBatch[R], br BranchSpan) (res BranchResolution[R], key int, final bool) {
	proj := &b.bp.ProjectedSQL
	res = BranchResolution[R]{Branch: br, Projection: proj, Isolated: b.isolated}
	tainted := b.bp.tainted[br.TagStart]
	idxs := r.branchStatements(proj, b.spans, b.slots, br)
	if tainted && len(idxs) == 0 {
		res.Masked = true

		return res, -1, false
	}

	final = true
	for _, i := range idxs {
		own := b.isolated || (!tainted && (b.slots[i].ok || r.ownStatement(b, br, i)))
		if own {
			sp := b.spans[i]
			res.Statements = append(res.Statements, BranchStatement[R]{
				Span: sp, SQL: proj.SQL[sp.Start:sp.End], Result: b.slots[i].result,
			})
		} else if final {
			key, final = i, false
		}
	}

	res.Masked = !final

	return res, key, final
}

func (r *branchResolver[R]) ownStatement(b *resolvedBatch[R], br BranchSpan, i int) bool {
	if b.check == nil {
		b.check = r.newBatchCheck(&b.bp, b.spans)
	}

	return b.check.ownStatement(br, i)
}

// pendingGroups groups member indices by key in order of first appearance.
type pendingGroups struct {
	groups [][]int
	index  map[int]int
}

func (g *pendingGroups) add(key, member int) {
	if g.index == nil {
		g.index = make(map[int]int)
	}
	i, ok := g.index[key]
	if !ok {
		i = len(g.groups)
		g.index[key] = i
		g.groups = append(g.groups, nil)
	}
	g.groups[i] = append(g.groups[i], member)
}

// bisect re-checks the pending members of each batch, a set of groups from
// one compatible projection, in two smaller projections: one with the first
// half of every group and one with the rest. Groups come from different
// statements, so halving all of them at once narrows every failing statement
// for the price of one. Both halves of every batch are projected before
// recursing depth-first into the members that stay pending, so a statement
// with many failing members cannot spend the budget before the others got
// their first split.
func (r *branchResolver[R]) bisect(batches [][][]int) {
	var next [][][]int
	for _, groups := range batches {
		for _, half := range splitGroups(groups) {
			if r.budget == 0 {
				return
			}
			r.budget--
			if sub := r.resolve(half); len(sub) > 0 {
				next = append(next, sub)
			}
		}
	}
	for _, sub := range next {
		r.bisect([][][]int{sub})
	}
}

// splitGroups returns the non-empty halves of the members of groups. Every
// half is strictly smaller than the union of groups, so bisection ends with
// each pending member alone in its projection.
func splitGroups(groups [][]int) [][]int {
	var first, second []int
	for _, g := range groups {
		mid := (len(g) + 1) / 2
		first = append(first, g[:mid]...)
		second = append(second, g[mid:]...)
	}
	if len(second) == 0 && len(first) > 1 {
		mid := len(first) / 2
		first, second = first[:mid], first[mid:]
	}
	if len(second) == 0 {
		return [][]int{first}
	}

	return [][]int{first, second}
}

// branchStatements returns the indices of the non-blank spans overlapping
// br's body, parsing each on first use.
func (r *branchResolver[R]) branchStatements(
	proj *ProjectedSQL,
	spans []StatementSpan,
	slots []parsedSlot[R],
	br BranchSpan,
) []int {
	shadowBodyStart := proj.OffsetMap.OrigByteToShadow(br.BodyStart)
	shadowBodyEnd := proj.OffsetMap.OrigByteToShadow(br.BodyEnd)

	first, _ := slices.BinarySearchFunc(spans, shadowBodyStart, func(sp StatementSpan, off int) int {
		return cmp.Compare(sp.End, off+1)
	})

	var idxs []int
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
		idxs = append(idxs, i)
	}

	return idxs
}

// batchCheck decides, for one batched projection, whether a statement is
// byte-for-byte the statement a member's own projection holds there (up to
// the numbering of {{ expr }} placeholders).
//
// A member's own projection differs from the batch exactly inside the
// selected blocks off the member's path, and from ProjectSQL exactly inside
// the selected blocks on it. Take a ';' that ends a statement in both the
// batch and ProjectSQL and lies before every selected block on the member's
// path: the member's projection matches ProjectSQL up to it, so it ends a
// statement there too, and from it on it matches the batch wherever no block
// off the path is selected. If no such block lies between that ';' and the
// end of the statement, statement splitting, every {{ expr }} decision and
// the statement text are the same in both projections.
type batchCheck struct {
	src     string
	projSQL string
	spans   []StatementSpan
	om      *OffsetMap
	// blocks lists the selected blocks by start, parents before children.
	blocks []selectedBlock
	// shared lists, in order, the original offsets of the ';' that end a
	// statement both here and in ProjectSQL.
	shared []int
}

type selectedBlock struct {
	start, end int
	parent     int // index in batchCheck.blocks, or -1
}

func (r *branchResolver[R]) newBatchCheck(bp *batchProjection, spans []StatementSpan) *batchCheck {
	c := &batchCheck{src: r.src, projSQL: bp.SQL, spans: spans, om: bp.OffsetMap}

	for _, m := range bp.blocks {
		if _, ok := bp.selected[m.blockStart]; ok {
			c.blocks = append(c.blocks, selectedBlock{start: m.blockStart, end: m.blockEnd})
		}
	}
	slices.SortFunc(c.blocks, func(a, b selectedBlock) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(b.end, a.end))
	})
	var open []int
	for i := range c.blocks {
		for len(open) > 0 && c.blocks[open[len(open)-1]].end <= c.blocks[i].start {
			open = open[:len(open)-1]
		}
		c.blocks[i].parent = -1
		if len(open) > 0 {
			c.blocks[i].parent = open[len(open)-1]
		}
		open = append(open, i)
	}

	if r.primarySemis == nil {
		primary := ProjectSQL(r.src, r.tokens)
		r.primarySemis = make(map[int]bool)
		for _, sp := range SplitStatements(primary.SQL, nil) {
			if off, ok := statementSemicolon(r.src, primary.OffsetMap, sp); ok {
				r.primarySemis[off] = true
			}
		}
	}
	for _, sp := range spans {
		if off, ok := statementSemicolon(r.src, bp.OffsetMap, sp); ok && r.primarySemis[off] {
			c.shared = append(c.shared, off)
		}
	}

	return c
}

// statementSemicolon returns the original offset of the ';' ending sp when
// it is copied from the source rather than produced by a standalone
// {{ expr }}.
func statementSemicolon(src string, om *OffsetMap, sp StatementSpan) (int, bool) {
	if !sp.HasSemicolon {
		return 0, false
	}
	off, ok := om.ShadowByteToOrig(sp.End - 1)

	return off, ok && off < len(src) && src[off] == ';'
}

// ownStatement reports whether spans[i] is the statement br's own
// projection holds there.
func (c *batchCheck) ownStatement(br BranchSpan, i int) bool {
	own, ok := slices.BinarySearchFunc(c.blocks, br.BlockStart, func(b selectedBlock, off int) int {
		return cmp.Compare(b.start, off)
	})
	if !ok {
		return false
	}
	pathStart := br.BlockStart
	for b := own; b >= 0; b = c.blocks[b].parent {
		pathStart = c.blocks[b].start
	}

	limit := pathStart
	if i > 0 {
		prevEnd, _ := c.om.ShadowByteToOrig(c.spans[i-1].End - 1)
		limit = min(limit, prevEnd)
	}
	from := 0
	if j, _ := slices.BinarySearch(c.shared, limit+1); j > 0 {
		from = c.shared[j-1]
	}
	to := len(c.src)
	if sp := c.spans[i]; sp.HasSemicolon && !stmtUsesForwardLookahead(c.projSQL[sp.Start:sp.End]) {
		to, _ = c.om.ShadowByteToOrig(sp.End - 1)
	}

	return !c.offPathBlockIn(br.TagStart, from, to)
}

// stmtUsesForwardLookahead reports whether stmtSQL contains a scripting
// keyword whose statement-boundary classification in SplitStatements can
// inspect tokens past a semicolon (e.g. REPEAT (...) UNTIL ... END REPEAT,
// IF ... THEN, CASE ... WHEN). When true, an off-path block after sp.End
// can alter whether SplitStatements splits at sp.End, so ownStatement must
// inspect blocks through end-of-file before attributing a failure to br.
func stmtUsesForwardLookahead(stmtSQL string) bool {
	for _, tok := range Scan(stmtSQL) {
		if tok.Mode != ModeSQL || tok.Kind != TokenIdent {
			continue
		}

		w := stmtSQL[tok.Start:tok.End]
		switch len(w) {
		case 2:
			if equalFoldASCII(w, "if") {
				return true
			}
		case 4:
			if equalFoldASCII(w, "case") {
				return true
			}
		case 6:
			if equalFoldASCII(w, "repeat") {
				return true
			}
		}
	}

	return false
}

// offPathBlockIn reports whether a selected block not enclosing tag
// intersects the original range [from, to].
func (c *batchCheck) offPathBlockIn(tag, from, to int) bool {
	onPath := func(b selectedBlock) bool { return b.start <= tag && tag < b.end }

	j, _ := slices.BinarySearchFunc(c.blocks, from, func(b selectedBlock, off int) int {
		return cmp.Compare(b.start, off)
	})
	for k := j - 1; k >= 0; k = c.blocks[k].parent {
		if b := c.blocks[k]; b.end > from && !onPath(b) {
			return true
		}
	}
	for ; j < len(c.blocks) && c.blocks[j].start <= to; j++ {
		if !onPath(c.blocks[j]) {
			return true
		}
	}

	return false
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
