package analysis

import "github.com/paulourio/bqlang/internal/syntax"

// ApplyChanges applies incremental or full text changes to uri without
// analyzing it. The next reader (Diagnostics, DocumentCost, a feature
// request) analyzes the latest text once, so a burst of changes costs one
// analysis instead of one per change.
func (e *Engine) ApplyChanges(uri string, version int, changes []syntax.TextChange) error {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return ErrDocumentNotOpen
	}

	entry.touch(e.nextAccessSeq())
	entry.mu.Lock()
	err := entry.applyChangesLocked(version, changes, e.maxDocumentBytes())
	if err == nil {
		if len(changes) > 0 {
			entry.contentGen = e.nextContentGen()
		}
		e.refreshEntryRetainedBytesLocked(entry)
	}
	entry.mu.Unlock()
	if err == nil {
		e.enforceRetainedCacheBudget(uri)
	}

	return err
}

// applyChangesLocked updates the text, incremental line index, and lazy LKG
// edit log, and drops the snapshot. Scanning and projection wait for the next
// analysis. If the batch leaves the document past maxBytes, or a change in it
// would push the text past batchLimit(maxBytes), entry is left untouched.
func (entry *docEntry) applyChangesLocked(version int, changes []syntax.TextChange, maxBytes int) error {
	batch := editBatch{text: entry.text, index: entry.lineIdx}
	sameHead := entry.sameHead
	sameTail := entry.sameTail
	semHead := entry.semHead
	semTail := entry.semTail

	var pendingBuf [8]lkgEdit
	var pendingEdits []lkgEdit
	switch {
	case len(changes) <= len(pendingBuf):
		pendingEdits = pendingBuf[:0]
	case len(changes) <= maxLKGEdits:
		pendingEdits = make([]lkgEdit, 0, len(changes))
	}

	for i, ch := range changes {
		before := len(batch.text)
		edit, err := batch.apply(ch, batchLimit(maxBytes), i+1 < len(changes))
		if err != nil {
			return err
		}
		if pendingEdits != nil {
			pendingEdits = append(pendingEdits, edit)
		}

		start, end := edit.start, edit.end
		// Bytes before start and after end stay as they were.
		sameHead = min(sameHead, start)
		sameTail = min(sameTail, before-end)
		semHead = min(semHead, start)
		semTail = min(semTail, before-end)
	}
	batch.flush()
	if maxBytes > 0 && len(batch.text) > maxBytes {
		return documentTooLargeError(len(batch.text), maxBytes)
	}

	// Capture last-known-good snapshot lazily without cloning or shifting
	// full-document token slices on every keystroke. Strip C++/WASM handles
	// from the retained LKG copy since LKG is only used for pure-Go semantic
	// token reprojection, and cap the edit log so long broken-syntax sessions
	// stay bounded.
	if entry.snapshot != nil && (allStatementsParsed(entry.snapshot.Statements) || entry.lkgSnap == nil) {
		entry.lkgSnap = stripSnapshotWASMForLKG(entry.snapshot)
		entry.lkgEdits = entry.lkgEdits[:0]
	}
	if entry.lkgSnap != nil {
		if len(entry.lkgEdits)+len(changes) > maxLKGEdits {
			entry.lkgSnap = nil
			entry.lkgEdits = nil
		} else {
			entry.lkgEdits = append(entry.lkgEdits, pendingEdits...)
		}
	}

	entry.sameHead = sameHead
	entry.sameTail = sameTail
	entry.semHead = semHead
	entry.semTail = semTail
	entry.version = version
	entry.text = batch.text
	entry.lineIdx = batch.index
	if batch.index != nil {
		entry.hibernated = false
	}
	entry.dirty = true
	entry.snapshot = nil

	return nil
}

// batchLimit is the largest text a change inside a batch may produce. Only
// the text at the end of a batch must fit maxBytes, so a client that grows
// a document past the limit and shrinks it back within one batch (a paste
// and its undo, coalesced) stays in sync; the cap at twice the limit
// bounds the text held in between.
func batchLimit(maxBytes int) int {
	if maxBytes <= 0 {
		return 0
	}

	return 2 * maxBytes
}

// Equal-width ASCII replacements leave every UTF-16 position intact,
// including those inside overlapping edits. Keep the original index
// until a change can move offsets or the batch ends.
type editBatch struct {
	text   string
	index  *syntax.LineIndex
	buf    []byte
	lo, hi int
}

func (b *editBatch) flush() {
	if b.buf == nil {
		return
	}
	b.text = string(b.buf)
	b.index = b.index.Edit(b.text, b.lo, b.hi, b.hi-b.lo)
	b.buf = nil
}

func (b *editBatch) apply(ch syntax.TextChange, maxBytes int, more bool) (lkgEdit, error) {
	before := len(b.text)
	start, end := 0, before
	if ch.Range != nil {
		if b.index == nil {
			b.index = syntax.NewLineIndex(b.text)
		}
		start, end = b.index.ByteRange(*ch.Range)
	}
	nextLen := before - (end - start) + len(ch.Text)
	if maxBytes > 0 && nextLen > maxBytes {
		return lkgEdit{}, documentTooLargeError(nextLen, maxBytes)
	}

	if ch.Range != nil && nextLen == before && (b.buf != nil || more) &&
		inlineASCII(b.text[start:end]) && inlineASCII(ch.Text) {
		if b.buf == nil {
			b.buf = []byte(b.text)
			b.lo, b.hi = start, end
		}
		b.lo, b.hi = min(b.lo, start), max(b.hi, end)
		copy(b.buf[start:end], ch.Text)
	} else {
		b.flush()
		b.text, b.index, start, end = applySingleChangeText(b.text, b.index, ch)
	}
	return lkgEdit{start: start, end: end, insLen: nextLen - before + end - start}, nil
}

func inlineASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 128 || s[i] == '\r' || s[i] == '\n' {
			return false
		}
	}

	return true
}

// stripSnapshotWASMForLKG returns a shallow copy of snap whose statement slices
// have all C++/WASM handles cleared so retaining an LKG snapshot across syntax
// errors never pins WASM linear memory arenas. The original snap is never mutated.
func stripSnapshotWASMForLKG(snap *DocumentSnapshot) *DocumentSnapshot {
	if snap == nil {
		return nil
	}

	cp := *snap
	cp.cost = nil
	cp.sem = &semanticSnapshot{snap: &cp}

	if len(snap.Statements) > 0 {
		stmts := make([]*AnalyzedStatement, len(snap.Statements))
		slab := make([]AnalyzedStatement, len(snap.Statements))
		for i, st := range snap.Statements {
			if st == nil {
				continue
			}
			slab[i] = *st
			slab[i].ASTStmt = nil
			slab[i].ResolvedStmt = nil
			slab[i].ResolvedStmts = nil
			slab[i].Catalog = nil
			slab[i].astEntry = nil
			stmts[i] = &slab[i]
		}
		cp.Statements = stmts
	}

	return &cp
}

// rescanIfDirtyLocked rebuilds tokens and the projected SQL after text
// changes.
func (entry *docEntry) rescanIfDirtyLocked() {
	if !entry.dirty {
		if entry.lineIdx == nil {
			entry.lineIdx = syntax.NewLineIndex(entry.text)
		}

		return
	}

	if entry.lineIdx == nil {
		entry.lineIdx = syntax.NewLineIndex(entry.text)
	}

	entry.scannerChange = lexicalChange{}
	entry.scanRevision++
	entry.tokens, entry.triggerMask = rescanTokens(entry)
	entry.scannedLen, entry.sameHead, entry.sameTail = len(entry.text), len(entry.text), len(entry.text)
	entry.projected = syntax.ProjectSQL(entry.text, entry.tokens)
	entry.dirty = false
	entry.hibernated = false
}

// rescanTokens scans the entry's text: from near the edits when its last
// tokens and the unchanged head and tail allow it, in full otherwise.
func rescanTokens(entry *docEntry) ([]syntax.Token, syntax.TokenTriggerMask) {
	n := len(entry.tokens)
	if n == 0 {
		toks, mask := syntax.ScanWithFlags(entry.text)

		return syntax.CompactTokens(toks), mask
	}

	if toks, reused, ok := syntax.RescanEditBounds(entry.text, entry.tokens, entry.sameHead, entry.sameTail, len(entry.text)-entry.scannedLen); ok {
		entry.scannerChange = lexicalChange{base: entry.scanRevision - 1, reused: reused}
		return toks, syntax.ComputeTriggerMask(entry.text, toks)
	}

	// An edit changes the token count little, so the last scan's count,
	// with some room, sizes the new token slice in one allocation.
	toks, mask := syntax.ScanWithFlagsSized(entry.text, n+n/32+64)

	return syntax.CompactTokens(toks), mask
}

// splitProjectedStatementsForEntry splits the projected SQL into statements,
// reusing tokens when no Jinja altered offsets, and incrementally rescanning
// entry's cached projected tokens when Jinja is present.
func (entry *docEntry) splitProjectedStatementsLocked(projSQL string) []syntax.StatementSpan {
	if len(projSQL) == len(entry.text) && (!entry.triggerMask.Has(syntax.MaskHasJinja) || projSQL == entry.text) {
		entry.projSQL = ""
		entry.projTokens = nil

		return syntax.SplitStatements(projSQL, entry.tokens)
	}

	var projToks []syntax.Token
	if entry.projSQL != "" && len(entry.projTokens) > 0 {
		if entry.projSQL == projSQL {
			projToks = entry.projTokens
		} else {
			editStart, editEnd, _ := diffReplacementBounds(entry.projSQL, projSQL)
			prefix := editStart
			suffix := len(entry.projSQL) - editEnd
			if toks, ok := syntax.RescanEdit(projSQL, entry.projTokens, prefix, suffix, len(projSQL)-len(entry.projSQL)); ok {
				projToks = toks
			}
		}
	}
	if projToks == nil {
		projToks = syntax.CompactTokens(syntax.Scan(projSQL))
	}

	entry.projSQL = projSQL
	entry.projTokens = projToks

	return syntax.SplitStatements(projSQL, projToks)
}

// splitProjectedStatements splits the projected SQL into statements. When
// the document contains no Jinja (so projection either kept the text verbatim
// or blanked comments/BOM in place without moving any non-trivia token), the
// split reuses tokens instead of scanning the whole document a second time.
func splitProjectedStatements(projSQL, text string, tokens []syntax.Token, mask syntax.TokenTriggerMask) []syntax.StatementSpan {
	if len(projSQL) == len(text) && (!mask.Has(syntax.MaskHasJinja) || projSQL == text) {
		return syntax.SplitStatements(projSQL, tokens)
	}

	return syntax.SplitStatements(projSQL, nil)
}

// ReplacementText validates a full replacement and its incremental suffix
// before a disconnected document is made visible to readers again.
func (e *Engine) ReplacementText(text string, suffix []syntax.TextChange) (string, error) {
	// Like a change batch, only the text at the end must fit the limit.
	limit := e.maxDocumentBytes()
	if most := batchLimit(limit); most > 0 && len(text) > most {
		return "", documentTooLargeError(len(text), limit)
	}
	batch := editBatch{text: text}
	for i, ch := range suffix {
		if _, err := batch.apply(ch, batchLimit(limit), i+1 < len(suffix)); err != nil {
			return "", err
		}
	}
	batch.flush()
	if limit > 0 && len(batch.text) > limit {
		return "", documentTooLargeError(len(batch.text), limit)
	}
	return batch.text, nil
}
