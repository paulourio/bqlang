package analysis

import (
	"slices"
	"strings"
	"sync/atomic"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// A catalog update used to invalidate every cached statement analysis of
// every document, so each table fetch that completed while the user typed
// re-analyzed whole documents in WASM. The engine now logs which table each
// update named. A cached analysis stays valid until an update names a table
// the statement could have looked up. A statement that missed a table also
// depends on updates near the names its "did you mean" hints were matched
// against, since only a table within the suggestion distance can change a
// hint (catalog.SuggestionMayChange).
//
// A table the store reads from its disk cache into memory joins the
// suggestion candidates without an update. A hint computed before that read
// then stays as it was until a nearby update, where a fresh analysis might
// suggest the new table. That was already so before, whenever no later
// update came.

// maxCatalogChanges bounds the change log. When it is full, the older half
// is dropped; a cached analysis older than a dropped change cannot tell
// whether that change concerned it, so it is analyzed again. Results stay
// correct at the bound and only cache reuse is lost.
const maxCatalogChanges = 1024

// catalogChange records that catalog generation gen changed the table with
// NormalizedKey key, or every table when key is empty.
type catalogChange struct {
	gen uint64
	key string
	ref catalog.TableRef
}

// catalogChangeView summarizes the change log up to generation gen. It is
// immutable once built.
type catalogChangeView struct {
	gen uint64
	// floor is the generation of the newest dropped change.
	floor uint64
	// all is the newest generation of a change that named no table.
	all uint64
	// any is the newest generation of any change.
	any uint64
	// latest maps a table key to the newest generation that changed it.
	latest map[string]uint64
	// changes holds the logged changes up to gen, oldest first.
	changes []catalogChange
	// suggestionChecks counts the changes stale tests against suggestion
	// targets; it points at the engine's counter.
	suggestionChecks *atomic.Uint64
}

// InvalidateCatalog notifies the engine that cached catalog metadata for ref
// changed. A zero ref means any table may have changed, and so does a ref
// without project or dataset (bqpls.refreshTable passes the reference the
// user typed), since it may name a table under any default.
func (e *Engine) InvalidateCatalog(ref catalog.TableRef) {
	var key string
	if ref.IsComplete() {
		key = ref.NormalizedKey()
	}

	e.catalogMu.Lock()
	defer e.catalogMu.Unlock()

	if len(e.catalogChanges) >= maxCatalogChanges {
		drop := len(e.catalogChanges) / 2
		e.catalogFloor = e.catalogChanges[drop-1].gen
		e.catalogChanges = slices.Clone(e.catalogChanges[drop:])
		e.catalogLogDrops.Add(1)
	}

	// Bump the generation while holding the lock, so a view built for a
	// generation holds every change up to it.
	gen := e.catalogGen.Add(1)
	e.catalogChanges = append(e.catalogChanges, catalogChange{gen: gen, key: key, ref: ref})
}

// catalogChangesAt returns the view of the change log at generation gen,
// reusing the last view built for the same generation.
func (e *Engine) catalogChangesAt(gen uint64) *catalogChangeView {
	e.catalogMu.Lock()
	defer e.catalogMu.Unlock()

	if v := e.catalogView; v != nil && v.gen == gen {
		return v
	}

	v := &catalogChangeView{
		gen:              gen,
		floor:            e.catalogFloor,
		latest:           make(map[string]uint64, len(e.catalogChanges)),
		suggestionChecks: &e.suggestionChecks,
	}
	for i, ch := range e.catalogChanges {
		if ch.gen > gen {
			break
		}

		v.changes = e.catalogChanges[: i+1 : i+1]

		v.any = ch.gen
		if ch.key == "" {
			v.all = ch.gen
		} else {
			v.latest[ch.key] = ch.gen
		}
	}

	e.catalogView = v

	return v
}

// stale reports whether a catalog change after res was analyzed may change
// its result. When it may not, stale records v's generation in res, so a
// later call tests only the changes after it. Without that record, every
// pass tested again every change since the analysis, up to
// maxCatalogChanges per statement that missed a table.
func (v *catalogChangeView) stale(res *cachedResolved) bool {
	if v.staleSince(res, max(res.analyzedGen, res.validGen)) {
		return true
	}

	if v != nil {
		res.validGen = max(res.validGen, v.gen)
	}

	return false
}

// staleSince reports whether a change after generation g may change res.
func (v *catalogChangeView) staleSince(res *cachedResolved, g uint64) bool {
	switch {
	case v == nil || g >= v.gen:
		return false
	case g < v.floor || v.all > g:
		return true
	case res.catalogDepsAll:
		return v.any > g
	}

	for _, key := range res.catalogDeps {
		if v.latest[key] > g {
			return true
		}
	}

	if len(res.suggestTargets) > 0 {
		for i := len(v.changes) - 1; i >= 0 && v.changes[i].gen > g; i-- {
			if v.suggestionChecks != nil {
				v.suggestionChecks.Add(1)
			}

			if catalog.SuggestionMayChange(res.suggestTargets, v.changes[i].ref) {
				return true
			}
		}
	}

	return false
}

// dependsOnWholeCatalog reports whether no list of tables can bound what a
// statement's analysis depends on: it has no flat AST, or it missed a table
// but logged no suggestion target, so its hint cannot be bounded either.
func dependsOnWholeCatalog(flat *sqlir.FlatAST, res *cachedResolved) bool {
	if flat == nil || flat.UsedFallback {
		return true
	}

	missed := len(res.unresolvedRefs) > 0 || len(res.pendingRefs) > 0

	return missed && len(res.suggestTargets) == 0
}

// statementCatalogDeps returns the keys of every table the analysis of a
// statement could have looked up, or all=true when the statement depends on
// the whole catalog. Every path expression counts, with each of its
// prefixes, so a name the analyzer resolves as a table is never missed;
// paths that name columns only add keys that no update names.
func statementCatalogDeps(flat *sqlir.FlatAST, res *cachedResolved, defProj, defDS string) (deps []string, all bool) {
	if dependsOnWholeCatalog(flat, res) {
		return nil, true
	}

	seen := make(map[string]struct{})
	add := func(ref catalog.TableRef) {
		if ref.Table == "" {
			return
		}

		key := ref.NormalizedKey()
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			deps = append(deps, key)
		}
	}

	if flat.HasKind(googlesql.ASTNodeKindAstPathExpression) {
		for i := range flat.Nodes {
			if googlesql.ASTNodeKind(flat.Nodes[i].Kind) != googlesql.ASTNodeKindAstPathExpression {
				continue
			}

			parts := normalizeASTTableParts(flat.PathParts(uint32(i)))
			for n := 1; n <= len(parts); n++ {
				ref := tableRefFromPath(parts[:n], defProj, defDS)
				if strings.HasSuffix(ref.Table, "*") {
					// A wildcard resolves to whichever matching table
					// the store lists, and updates name that table.
					return nil, true
				}

				add(ref)
			}
		}
	}

	for _, tt := range res.tempTables {
		add(tt.Ref)
	}

	slices.Sort(deps)

	return deps, false
}
