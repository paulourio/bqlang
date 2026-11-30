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
	entry.applyChangesLocked(version, changes)
	entry.mu.Unlock()

	return nil
}

// applyChangesLocked updates the text, line index and last-known-good tokens,
// and drops the snapshot. Scanning and projection wait for the next analysis.
func (entry *docEntry) applyChangesLocked(version int, changes []syntax.TextChange) {
	curText := entry.text
	curIdx := entry.lineIdx
	lkg := entry.lkgTokens

	for _, ch := range changes {
		curText, curIdx, lkg = applySingleChange(curText, curIdx, lkg, ch)
	}

	entry.version = version
	entry.text = curText
	entry.lineIdx = curIdx
	entry.lkgTokens = lkg
	entry.dirty = true
	entry.snapshot = nil
}

// rescanIfDirtyLocked rebuilds tokens and the projected SQL after text
// changes.
func (entry *docEntry) rescanIfDirtyLocked() {
	if !entry.dirty {
		return
	}

	// An edit changes the token count little, so the last scan's count,
	// with some room, sizes the new token slice in one allocation.
	if n := len(entry.tokens); n > 0 {
		entry.tokens, entry.triggerMask = syntax.ScanWithFlagsSized(entry.text, n+n/32+64)
	} else {
		entry.tokens, entry.triggerMask = syntax.ScanWithFlags(entry.text)
	}
	entry.projected = syntax.ProjectSQL(entry.text, entry.tokens)
	entry.dirty = false
}

// splitProjectedStatements splits the projected SQL into statements. When
// the projection left the text unchanged (no Jinja and no comments), the
// tokens of the text are the tokens of the projection, so the split reuses
// them instead of scanning the whole document a second time.
func splitProjectedStatements(projSQL, text string, tokens []syntax.Token) []syntax.StatementSpan {
	if projSQL == text {
		return syntax.SplitStatements(projSQL, tokens)
	}

	return syntax.SplitStatements(projSQL, nil)
}
