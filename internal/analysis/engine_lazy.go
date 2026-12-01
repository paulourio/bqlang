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

	entry.mu.Lock()
	err := entry.applyChangesLocked(version, changes, e.maxDocumentBytes())
	entry.mu.Unlock()

	return err
}

// applyChangesLocked updates the text, line index and last-known-good tokens,
// and drops the snapshot. Scanning and projection wait for the next analysis.
// If any change would push the document past maxBytes, entry is left untouched.
func (entry *docEntry) applyChangesLocked(version int, changes []syntax.TextChange, maxBytes int) error {
	curText := entry.text
	curIdx := entry.lineIdx
	lkg := entry.lkgTokens
	sameHead := entry.sameHead
	sameTail := entry.sameTail
	semHead := entry.semHead
	semTail := entry.semTail

	for _, ch := range changes {
		if maxBytes > 0 {
			if nextLen := changeResultLen(curText, curIdx, ch); nextLen > maxBytes {
				return documentTooLargeError(nextLen, maxBytes)
			}
		}

		var start, end int
		before := len(curText)
		curText, curIdx, lkg, start, end = applySingleChange(curText, curIdx, lkg, ch)

		// Bytes before start and after end stay as they were.
		sameHead = min(sameHead, start)
		sameTail = min(sameTail, before-end)
		semHead = min(semHead, start)
		semTail = min(semTail, before-end)
	}

	entry.sameHead = sameHead
	entry.sameTail = sameTail
	entry.semHead = semHead
	entry.semTail = semTail
	entry.version = version
	entry.text = curText
	entry.lineIdx = curIdx
	entry.lkgTokens = lkg
	entry.dirty = true
	entry.snapshot = nil

	return nil
}

// rescanIfDirtyLocked rebuilds tokens and the projected SQL after text
// changes.
func (entry *docEntry) rescanIfDirtyLocked() {
	if !entry.dirty {
		return
	}

	entry.tokens, entry.triggerMask = rescanTokens(entry)
	entry.scannedLen, entry.sameHead, entry.sameTail = len(entry.text), len(entry.text), len(entry.text)
	entry.projected = syntax.ProjectSQL(entry.text, entry.tokens)
	entry.dirty = false
}

// rescanTokens scans the entry's text: from near the edits when its last
// tokens and the unchanged head and tail allow it, in full otherwise.
func rescanTokens(entry *docEntry) ([]syntax.Token, syntax.TokenTriggerMask) {
	n := len(entry.tokens)
	if n == 0 {
		return syntax.ScanWithFlags(entry.text)
	}

	if toks, ok := syntax.RescanEdit(entry.text, entry.tokens, entry.sameHead, entry.sameTail, len(entry.text)-entry.scannedLen); ok {
		return toks, syntax.ComputeTriggerMask(entry.text, toks)
	}

	// An edit changes the token count little, so the last scan's count,
	// with some room, sizes the new token slice in one allocation.
	return syntax.ScanWithFlagsSized(entry.text, n+n/32+64)
}

// splitProjectedStatements splits the projected SQL into statements. When
// the document contains no Jinja (so projection either kept the text verbatim
// or blanked comments/BOM in place without moving any non-trivia token), the
// split reuses tokens instead of scanning the whole document a second time.
func splitProjectedStatements(projSQL, text string, tokens []syntax.Token, mask syntax.TokenTriggerMask) []syntax.StatementSpan {
	if projSQL == text || (!mask.Has(syntax.MaskHasJinja) && len(projSQL) == len(text)) {
		return syntax.SplitStatements(projSQL, tokens)
	}

	return syntax.SplitStatements(projSQL, nil)
}
