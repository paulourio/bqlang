package analysis

import (
	"maps"
	"slices"
	"sort"

	"github.com/paulourio/bqlang/internal/syntax"
)

// A keystroke changes the semantic tokens of one statement, but a build
// resolves the candidates of the whole document: it sorts and merges them
// and splits the result at line breaks. A splice resolves only a window
// around the edit and copies the rest of the last result, shifted past the
// edit.
//
// Resolving is local: when no candidate crosses an offset, the result is
// the result of the candidates before it followed by the result of those
// after it (sortCandidates keeps it so for candidates with equal ranges).
// So the window is a range that no candidate of either text crosses, and
// outside which the two texts have the same candidates, shifted after the
// window. The statement and branch candidates are collected in full on
// every build, which is cheap, and compared with the last build's; scanner
// tokens are compared instead of their candidates, so only the tokens in
// the window are classified. Whatever the window holds, the splice
// produces what the full build would.
//
// The cache is one per open document. It holds the last build's result,
// which the snapshot holds too, and its statement and branch candidates;
// each build replaces it, and closing the document drops it.

// chunkList holds candidates in chunks: one per statement, or one per
// candidate.
type chunkList struct {
	flat []ByteSemanticToken
	// ends[i] is where chunk i ends in flat.
	ends []int
	// bounds[i] spans chunk i's valid candidates, and is empty when there
	// are none.
	bounds []syntax.ByteSpan
}

func (l *chunkList) len() int { return len(l.ends) }

func (l *chunkList) chunk(i int) []ByteSemanticToken {
	start := 0
	if i > 0 {
		start = l.ends[i-1]
	}

	return l.flat[start:l.ends[i]]
}

// endChunk ends the chunk that starts at flat[start], sorting it.
func (l *chunkList) endChunk(start int) {
	c := l.flat[start:]
	slices.SortStableFunc(c, compareCandidates)

	var b syntax.ByteSpan
	for _, t := range c {
		if t.Start >= 0 && t.End > t.Start {
			if b.End <= b.Start {
				b = syntax.ByteSpan{Start: t.Start, End: t.End}
			} else {
				b = syntax.ByteSpan{Start: min(b.Start, t.Start), End: max(b.End, t.End)}
			}
		}
	}

	l.ends = append(l.ends, len(l.flat))
	l.bounds = append(l.bounds, b)
}

// semanticInputs holds what a build needs besides the scanner tokens.
type semanticInputs struct {
	macros map[string]struct{}
	stmt   chunkList
	branch chunkList
}

// collectSemanticInputs collects the candidates of every statement, one
// chunk per statement, and of the secondary branches, one chunk per
// candidate. prev, when not nil, sizes the slices.
func collectSemanticInputs(snap *DocumentSnapshot, lkgTokens []ByteSemanticToken, prev *semanticTokenCache) semanticInputs {
	sizeHint := len(snap.Tokens)
	if prev != nil {
		sizeHint = len(prev.inputs.stmt.flat) + len(prev.inputs.stmt.flat)/32 + 64
	}

	var macros map[string]struct{}
	if snap.TriggerMask.Has(syntax.MaskHasJinja) {
		macros = collectJinjaMacroNames(snap.Text, snap.Tokens)
	}

	in := semanticInputs{
		macros: macros,
		stmt: chunkList{
			flat:   make([]ByteSemanticToken, 0, sizeHint),
			ends:   make([]int, 0, len(snap.Statements)),
			bounds: make([]syntax.ByteSpan, 0, len(snap.Statements)),
		},
	}

	declScopes := buildDeclaredVarScopes(snap.DeclaredVars, len(snap.Text))
	for _, st := range snap.Statements {
		start := len(in.stmt.flat)
		if st.ParseErr == nil {
			in.stmt.flat = appendMappedTokens(in.stmt.flat, snap, st, st.ParserTokens, declScopes)
			in.stmt.flat = appendMappedTokens(in.stmt.flat, snap, st, st.ResolvedTokens, nil)
		} else {
			in.stmt.flat = appendLKGTokensForSpan(in.stmt.flat, snap.Text, snap.Tokens, lkgTokens, st.OrigSpan)
		}

		in.stmt.endChunk(start)
	}

	for _, br := range snap.Branches {
		for _, t := range br.OrigTokens {
			in.branch.flat = append(in.branch.flat, t)
			in.branch.endChunk(len(in.branch.flat) - 1)
		}
	}

	return in
}

// semanticTokenCache is a build's inputs and result.
type semanticTokenCache struct {
	inputs  semanticInputs
	textLen int
	tokens  []syntax.Token
	lines   *syntax.LineIndex
	merged  []ByteSemanticToken
	abs     []AbsSemanticToken
	// absIdx[i] is the index in abs of merged[i]'s first piece, and
	// absIdx[len(merged)] is len(abs).
	absIdx  []int
	encoded []uint32
}

// spliceWindow is the range [start, end) of the new text that a splice
// resolves; it is [start, end-delta) in the old text.
type spliceWindow struct {
	start, end int
	delta      int
	// head and tail are how many leading and trailing bytes the texts
	// share.
	head, tail int
}

// splice builds the snapshot's semantic tokens from c, the cache of the
// previous build, and reports false when it cannot.
func (c *semanticTokenCache) splice(snap *DocumentSnapshot, in semanticInputs, head, tail int) (*semanticTokenCache, bool) {
	if c == nil || snap.LineIndex == nil || c.lines == nil || len(c.absIdx) != len(c.merged)+1 ||
		!maps.Equal(c.inputs.macros, in.macros) {
		return nil, false
	}

	w := c.window(snap, in, head, tail)
	win := resolveOverlaps(windowCandidates(snap, in, w))
	merged, a, b := spliceMerged(c.merged, win, w)
	if len(merged) == 0 {
		return nil, false
	}

	out := &semanticTokenCache{
		inputs:  in,
		textLen: len(snap.Text),
		tokens:  snap.Tokens,
		lines:   snap.LineIndex,
		merged:  merged,
	}
	c.spliceAbs(out, a, a+len(win), b, w)

	return out, true
}

// window returns the range the splice resolves. The scanner's part of it
// already holds the edited bytes, [head, newLen-tail), and widening only
// grows it, so the range is not empty in either text.
func (c *semanticTokenCache) window(snap *DocumentSnapshot, in semanticInputs, head, tail int) spliceWindow {
	oldLen, newLen := c.textLen, len(snap.Text)
	head = max(0, min(head, oldLen, newLen))
	tail = max(0, min(tail, oldLen-head, newLen-head))

	w := spliceWindow{delta: newLen - oldLen, head: head, tail: tail}
	w.start, w.end = scannerWindow(c.tokens, snap.Tokens, head, newLen-tail, w.delta, newLen)
	w.widen(&c.inputs.stmt, &in.stmt)
	w.widen(&c.inputs.branch, &in.branch)
	w.settle(snap.Tokens, &in.stmt, &in.branch)

	return w
}

// scannerWindow returns the range outside which the tokens of the two
// texts, shifted after it, and the candidates they classify into are the
// same. Old tokens before head and from tailStart on in the new text are
// compared; a Jinja identifier's class depends on the tokens next to it,
// so the last such token before the range and the first after it are
// classified again.
func scannerWindow(old, cur []syntax.Token, head, tailStart, delta, newLen int) (start, end int) {
	p := 0
	for p < len(old) && p < len(cur) && cur[p].End <= head && old[p] == cur[p] {
		p++
	}

	s := 0
	for s < len(old)-p && s < len(cur)-p {
		o, n := old[len(old)-1-s], cur[len(cur)-1-s]
		o.Start += delta
		o.End += delta
		if n.Start < tailStart || o != n {
			break
		}

		s++
	}

	if i := lastNonTrivia(cur[:p]); i > 0 {
		start = cur[i].Start
	}

	end = newLen
	if i := firstNonTrivia(cur, len(cur)-s); i >= 0 {
		end = cur[i].End
	}

	return start, end
}

func lastNonTrivia(tokens []syntax.Token) int {
	for i, t := range slices.Backward(tokens) {
		if !t.IsTrivia() {
			return i
		}
	}

	return -1
}

func firstNonTrivia(tokens []syntax.Token, from int) int {
	for i := from; i < len(tokens); i++ {
		if !tokens[i].IsTrivia() {
			return i
		}
	}

	return -1
}

// widen grows the window to hold every candidate of old and cur outside
// the leading chunks the two share and the trailing chunks they share
// shifted.
func (w *spliceWindow) widen(old, cur *chunkList) {
	nOld, nCur := old.len(), cur.len()

	k := 0
	for k < nOld && k < nCur && slices.Equal(old.chunk(k), cur.chunk(k)) {
		k++
	}

	j := 0
	for j < nOld-k && j < nCur-k && shiftedEqual(old.chunk(nOld-1-j), cur.chunk(nCur-1-j), w.delta) {
		j++
	}

	for _, b := range old.bounds[k:] {
		if b.End > b.Start {
			w.start = min(w.start, b.Start)
		}
	}

	for _, b := range cur.bounds[k:] {
		if b.End > b.Start {
			w.start = min(w.start, b.Start)
		}
	}

	for _, b := range old.bounds[:nOld-j] {
		if b.End > b.Start {
			w.end = max(w.end, b.End+w.delta)
		}
	}

	for _, b := range cur.bounds[:nCur-j] {
		if b.End > b.Start {
			w.end = max(w.end, b.End)
		}
	}
}

// shiftedEqual reports whether cur is old shifted by delta.
func shiftedEqual(old, cur []ByteSemanticToken, delta int) bool {
	if len(old) != len(cur) {
		return false
	}

	for i, o := range old {
		o.Start += delta
		o.End += delta
		if o != cur[i] {
			return false
		}
	}

	return true
}

// settle widens the window until no token or candidate of the new text
// crosses its ends. Outside the window the old text's tokens and
// candidates are the new text's, shifted after it, so none of those cross
// either.
func (w *spliceWindow) settle(tokens []syntax.Token, lists ...*chunkList) {
	for {
		start, end := w.start, w.end
		if tok, _, ok := syntax.TokenAt(tokens, w.start); ok && tok.Start < w.start {
			w.start = tok.Start
		}

		if tok, _, ok := syntax.TokenAt(tokens, w.end); ok && tok.Start < w.end {
			w.end = tok.End
		}

		for _, l := range lists {
			w.start, w.end = l.uncross(w.start, w.end)
		}

		if start == w.start && end == w.end {
			return
		}
	}
}

// uncross moves start back and end forward past the candidates that
// cross them.
func (l *chunkList) uncross(start, end int) (newStart, newEnd int) {
	for i, b := range l.bounds {
		if b.Start >= b.End || (b.End <= start || b.Start >= start) && (b.End <= end || b.Start >= end) {
			continue
		}

		for _, t := range l.chunk(i) {
			if t.Start < start && start < t.End {
				start = t.Start
			}

			if t.Start < end && end < t.End {
				end = t.End
			}
		}
	}

	return start, end
}

// windowCandidates returns the new text's candidates inside the window, in
// the order a full build collects them.
func windowCandidates(snap *DocumentSnapshot, in semanticInputs, w spliceWindow) []ByteSemanticToken {
	tokens := snap.Tokens
	first := sort.Search(len(tokens), func(i int) bool { return tokens[i].Start >= w.start })

	var out []ByteSemanticToken
	for i := first; i < len(tokens) && tokens[i].Start < w.end; i++ {
		if bt, ok := classifyScannerToken(snap.Text, tokens, i, tokens[i], in.macros); ok {
			out = append(out, bt)
		}
	}

	out = in.stmt.appendInside(out, w.start, w.end)

	return in.branch.appendInside(out, w.start, w.end)
}

// appendInside appends the candidates inside [start, end) to dst.
func (l *chunkList) appendInside(dst []ByteSemanticToken, start, end int) []ByteSemanticToken {
	for i, b := range l.bounds {
		if b.Start >= b.End || b.End <= start || b.Start >= end {
			continue
		}

		for _, t := range l.chunk(i) {
			if t.Start >= start && t.End <= end {
				dst = append(dst, t)
			}
		}
	}

	return dst
}

// spliceMerged returns old's tokens before the window, then win, then
// old's tokens after the window, shifted, and the indexes in old where
// the window starts and ends.
func spliceMerged(old, win []ByteSemanticToken, w spliceWindow) (merged []ByteSemanticToken, a, b int) {
	a = sort.Search(len(old), func(i int) bool { return old[i].Start >= w.start })
	b = sort.Search(len(old), func(i int) bool { return old[i].Start >= w.end-w.delta })

	merged = make([]ByteSemanticToken, 0, a+len(win)+len(old)-b)
	merged = append(merged, old[:a]...)
	merged = append(merged, win...)

	for _, t := range old[b:] {
		t.Start += w.delta
		t.End += w.delta
		merged = append(merged, t)
	}

	return merged, a, b
}

// spliceAbs sets out's line-split and encoded tokens from c's. a and tb
// are the indexes in out.merged of the window's first token and of the
// first token after the window, and b that of the same token in c.merged.
//
// A token's pieces depend on the text from the start of its first line to
// its end. The pieces of the tokens that end before the edit therefore
// stay as they were. So do those of the tokens after the window that
// start on a line whose line break, all of it, follows the edit, except
// that they move by as many lines as the edit added: every line from that
// one on is the same in both texts. The tokens between are split again.
func (c *semanticTokenCache) spliceAbs(out *semanticTokenCache, a, tb, b int, w spliceWindow) {
	merged, li := out.merged, out.lines

	// The tokens before hb end before the edit.
	hb := sort.Search(a, func(i int) bool { return merged[i].End >= w.head })

	// The tokens from tt on start on such a line.
	tt := len(merged)
	if line := li.PositionAt(li.ByteLen() - w.tail).Line; line+1 < li.LineCount() {
		next := li.LineStart(line + 1)
		tt = tb + sort.Search(len(merged)-tb, func(i int) bool { return merged[tb+i].Start >= next })
	}

	ot := tt - tb + b
	headAbs, tailAbs := c.absIdx[hb], c.absIdx[ot]
	lineDelta := li.LineCount() - c.lines.LineCount()

	abs := make([]AbsSemanticToken, 0, headAbs+(len(c.abs)-tailAbs)+(tt-hb)+8)
	abs = append(abs, c.abs[:headAbs]...)
	absIdx := make([]int, 0, len(merged)+1)
	absIdx = append(absIdx, c.absIdx[:hb]...)

	if hb < tt {
		abs, absIdx = appendSplitTokens(abs, absIdx, li, merged[hb:tt], li.PositionAt(merged[hb].Start).Line)
	}

	middleEnd := len(abs)
	for _, i := range c.absIdx[ot:len(c.merged)] {
		absIdx = append(absIdx, i-tailAbs+middleEnd)
	}

	for _, t := range c.abs[tailAbs:] {
		t.Line += lineDelta
		abs = append(abs, t)
	}

	out.abs = abs
	absIdx = append(absIdx, len(abs))
	out.absIdx = absIdx
	out.encoded = c.spliceEncoded(abs, headAbs, middleEnd, tailAbs)
}

// spliceEncoded encodes abs, whose first headAbs tokens are c.abs's and
// whose tokens from middleEnd on are c.abs's from tailAbs on, moved by
// whole lines. Line-split tokens are in order and not empty, so the
// encoding skips none of them and token i is c.encoded[5*i:5*i+5]. Only the
// tokens between, and the first one after them, which is relative to the
// one before it, are encoded again.
func (c *semanticTokenCache) spliceEncoded(abs []AbsSemanticToken, headAbs, middleEnd, tailAbs int) []uint32 {
	enc := make([]uint32, 0, 5*len(abs))
	enc = append(enc, c.encoded[:5*headAbs]...)

	var prev AbsSemanticToken
	if headAbs > 0 {
		prev = abs[headAbs-1]
	}

	if middleEnd == len(abs) {
		return encodeRelativeFrom(enc, abs[headAbs:], prev)
	}

	enc = encodeRelativeFrom(enc, abs[headAbs:middleEnd+1], prev)

	return append(enc, c.encoded[5*(tailAbs+1):]...)
}
