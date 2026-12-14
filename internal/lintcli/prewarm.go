package lintcli

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

const (
	prewarmBatchFiles   = 64
	maxPrewarmWaiters   = 16
	maxPrewarmWaitLimit = 15 * time.Second
)

type prewarmTarget struct {
	parsed      *linter.ParsedInput
	tableRefs   []catalog.TableRef
	modelRefs   []catalog.TableRef
	routineRefs []catalog.TableRef
	store       *catalog.Store
	bigQueryAPI bool
	defProject  string
	defDataset  string
}

// newPrewarmTarget returns the prewarm target of a file parsed for store,
// which was opened with lspOpts.
func newPrewarmTarget(parsed *linter.ParsedInput, store *catalog.Store, lspOpts *bqconfig.LSPOptions) *prewarmTarget {
	return &prewarmTarget{
		parsed:      parsed,
		store:       store,
		bigQueryAPI: lspOpts != nil && lspOpts.BigQueryAPIEnabled,
		defProject:  store.DefaultProject(),
		defDataset:  store.DefaultDataset(),
	}
}

// newPrewarmTargetFromRefs returns a prewarm target from table, model, and
// routine refs already extracted on a worker parser.
func newPrewarmTargetFromRefs(tableRefs, modelRefs, routineRefs []catalog.TableRef, store *catalog.Store, lspOpts *bqconfig.LSPOptions) *prewarmTarget {
	return &prewarmTarget{
		tableRefs:   tableRefs,
		modelRefs:   modelRefs,
		routineRefs: routineRefs,
		store:       store,
		bigQueryAPI: lspOpts != nil && lspOpts.BigQueryAPIEnabled,
		defProject:  store.DefaultProject(),
		defDataset:  store.DefaultDataset(),
	}
}

type prewarmKind uint8

const (
	prewarmTable prewarmKind = iota
	prewarmModel
	prewarmRoutine
)

type prewarmItem struct {
	store   *catalog.Store
	ref     catalog.TableRef
	waitAPI bool
	kind    prewarmKind
}

func prewarmBatch(ctx context.Context, targets []*prewarmTarget, timeout time.Duration) {
	if len(targets) == 0 || ctx.Err() != nil {
		return
	}

	if timeout <= 0 {
		timeout = maxPrewarmWaitLimit
	}

	items := collectUniquePrewarmItems(targets)
	if len(items) == 0 {
		return
	}

	pending := enqueuePrewarmItems(items)
	if len(pending) == 0 || ctx.Err() != nil {
		return
	}

	workers := min(len(pending), maxPrewarmWaiters)
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(pending) || ctx.Err() != nil {
					return
				}

				it := pending[idx]
				switch it.kind {
				case prewarmModel:
					_, _ = it.store.WaitForModel(ctx, it.ref, timeout)
				case prewarmRoutine:
					_, _ = it.store.WaitForRoutine(ctx, it.ref, timeout)
				default:
					_, _ = it.store.WaitForTable(ctx, it.ref, timeout)
				}
			}
		}()
	}

	wg.Wait()
}

func prewarmRefDedupKey(ref catalog.TableRef, kind prewarmKind) string {
	if kind == prewarmTable && ref.IsComplete() {
		return catalog.TableRef{
			Project: strings.ToLower(ref.Project),
			Dataset: ref.Dataset,
			Table:   ref.Table,
		}.FullName()
	}

	return ref.NormalizedKey()
}

func collectUniquePrewarmItems(targets []*prewarmTarget) []prewarmItem {
	type dedupKey struct {
		store *catalog.Store
		ref   string
		kind  prewarmKind
	}

	byKey := make(map[dedupKey]int)
	var items []prewarmItem

	for _, t := range targets {
		if t == nil || t.store == nil || (t.parsed == nil && len(t.tableRefs) == 0 && len(t.modelRefs) == 0 && len(t.routineRefs) == 0) {
			continue
		}

		add := func(ref catalog.TableRef, kind prewarmKind) {
			k := dedupKey{store: t.store, ref: prewarmRefDedupKey(ref, kind), kind: kind}
			if idx, exists := byKey[k]; exists {
				if t.bigQueryAPI {
					items[idx].waitAPI = true
				}

				return
			}

			byKey[k] = len(items)
			items = append(items, prewarmItem{
				store:   t.store,
				ref:     ref,
				waitAPI: t.bigQueryAPI,
				kind:    kind,
			})
		}

		tableRefs := t.tableRefs
		modelRefs := t.modelRefs
		routineRefs := t.routineRefs
		if t.parsed != nil {
			tableRefs = t.parsed.TableRefs(t.defProject, t.defDataset)
			modelRefs = t.parsed.ModelRefs(t.defProject, t.defDataset)
			routineRefs = t.parsed.RoutineRefs(t.defProject, t.defDataset)
		}

		for _, ref := range tableRefs {
			add(ref, prewarmTable)
		}

		for _, ref := range modelRefs {
			add(ref, prewarmModel)
		}

		for _, ref := range routineRefs {
			add(ref, prewarmRoutine)
		}
	}

	return items
}

func enqueuePrewarmItems(items []prewarmItem) []prewarmItem {
	var pending []prewarmItem

	for _, it := range items {
		var ok bool
		switch it.kind {
		case prewarmModel:
			_, ok = it.store.GetModel(it.ref)
		case prewarmRoutine:
			_, ok = it.store.GetRoutine(it.ref)
			if !ok && it.store.IsRoutineNotFound(it.ref) {
				ok = true
			}
		default:
			if prefix, isWild := strings.CutSuffix(it.ref.Table, "*"); isWild {
				_, ok = it.store.MatchWildcardTable(it.ref.Project, it.ref.Dataset, prefix)
			} else {
				_, ok = it.store.BorrowTable(it.ref)
			}
		}

		if !ok && it.waitAPI {
			pending = append(pending, it)
		}
	}

	return pending
}
