package analysis

import (
	"sync"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
)

// Snapshot is an immutable point-in-time view of an analyzed open document.
type Snapshot struct {
	engine      *Engine
	entry       *docEntry
	snap        *DocumentSnapshot
	deltaMu     sync.Mutex
	localDeltas []tokenDeltaEntry
}

// Snapshot returns a point-in-time analyzed Snapshot for uri, materializing
// analysis if dirty or stale, or ErrDocumentNotOpen if uri is not open.
func (e *Engine) Snapshot(uri string) (*Snapshot, error) {
	entry, snap, err := e.ensureSnapshot(uri)
	if err != nil {
		return nil, err
	}

	return &Snapshot{
		engine: e,
		entry:  entry,
		snap:   snap,
	}, nil
}

// URI returns the document URI captured in the snapshot.
func (s *Snapshot) URI() string {
	if s == nil || s.snap == nil {
		return ""
	}

	return s.snap.URI
}

// Version returns the document version captured in the snapshot.
func (s *Snapshot) Version() int {
	if s == nil || s.snap == nil {
		return 0
	}

	return s.snap.Version
}

// ContentGen returns the monotonic content generation captured in the snapshot.
func (s *Snapshot) ContentGen() uint64 {
	if s == nil || s.snap == nil {
		return 0
	}

	return s.snap.ContentGen
}

// PrintOptions returns the formatter print options captured in the snapshot.
func (s *Snapshot) PrintOptions() *formatter.PrintOptions {
	if s == nil || s.snap == nil {
		return nil
	}

	return s.snap.PrintOptions
}

// Store returns the catalog store captured in the snapshot.
func (s *Snapshot) Store() *catalog.Store {
	if s == nil || s.snap == nil {
		return nil
	}

	return s.snap.Store
}

func (s *Snapshot) valid() bool {
	return s != nil && s.engine != nil && s.entry != nil && s.snap != nil
}

// TextSnapshot is an O(1) point-in-time capture of an open document's raw
// source text, UTF-16 line index, formatter print options, and version
// without triggering SQL analysis.
type TextSnapshot struct {
	URI                      string
	Version                  int
	Text                     string
	LineIndex                *syntax.LineIndex
	PrintOptions             *formatter.PrintOptions
	FormatIndentationDefined bool
}

// TextSnapshot captures Text, LineIndex (building one if nil), PrintOptions,
// and Version atomically under one entry.mu lock.
func (e *Engine) TextSnapshot(uri string) (TextSnapshot, bool) {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return TextSnapshot{}, false
	}

	entry.mu.Lock()
	idx := entry.lineIdx
	if idx == nil {
		idx = syntax.NewLineIndex(entry.text)
		entry.lineIdx = idx
	}

	ts := TextSnapshot{
		URI:                      entry.uri,
		Version:                  entry.version,
		Text:                     entry.text,
		LineIndex:                idx,
		PrintOptions:             entry.cfg.PrintOptions,
		FormatIndentationDefined: entry.cfg.LoadedConfig != nil && entry.cfg.LoadedConfig.FormatIndentationDefined,
	}
	entry.mu.Unlock()

	return ts, true
}
