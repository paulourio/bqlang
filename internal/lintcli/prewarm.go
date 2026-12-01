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

// newPrewarmTargetFromRefs returns a prewarm target from table and model refs
// already extracted on a worker parser.
func newPrewarmTargetFromRefs(tableRefs, modelRefs []catalog.TableRef, store *catalog.Store, lspOpts *bqconfig.LSPOptions) *prewarmTarget {
	return &prewarmTarget{
		tableRefs:   tableRefs,
		modelRefs:   modelRefs,
		store:       store,
		bigQueryAPI: lspOpts != nil && lspOpts.BigQueryAPIEnabled,
		defProject:  store.DefaultProject(),
		defDataset:  store.DefaultDataset(),
	}
}

type prewarmItem struct {
	store   *catalog.Store
	ref     catalog.TableRef
	waitAPI bool
	// model marks the model of an ML.PREDICT call, which analysis types
	// once the store has it.
	model bool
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
				if it.model {
					_, _ = it.store.WaitForModel(ctx, it.ref, timeout)
				} else {
					_, _ = it.store.WaitForTable(ctx, it.ref, timeout)
				}
			}
		}()
	}

	wg.Wait()
}

func collectUniquePrewarmItems(targets []*prewarmTarget) []prewarmItem {
	type dedupKey struct {
		store *catalog.Store
		ref   string
		model bool
	}

	byKey := make(map[dedupKey]int)
	var items []prewarmItem

	for _, t := range targets {
		if t == nil || t.store == nil || (t.parsed == nil && len(t.tableRefs) == 0 && len(t.modelRefs) == 0) {
			continue
		}

		add := func(ref catalog.TableRef, model bool) {
			k := dedupKey{store: t.store, ref: ref.NormalizedKey(), model: model}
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
				model:   model,
			})
		}

		tableRefs := t.tableRefs
		modelRefs := t.modelRefs
		if t.parsed != nil {
			tableRefs = t.parsed.TableRefs(t.defProject, t.defDataset)
			modelRefs = t.parsed.ModelRefs(t.defProject, t.defDataset)
		}

		for _, ref := range tableRefs {
			add(ref, false)
		}

		for _, ref := range modelRefs {
			add(ref, true)
		}
	}

	return items
}

func enqueuePrewarmItems(items []prewarmItem) []prewarmItem {
	var pending []prewarmItem

	for _, it := range items {
		var ok bool
		if it.model {
			_, ok = it.store.GetModel(it.ref)
		} else if prefix, isWild := strings.CutSuffix(it.ref.Table, "*"); isWild {
			_, ok = it.store.MatchWildcardTable(it.ref.Project, it.ref.Dataset, prefix)
		} else {
			_, ok = it.store.GetTable(it.ref)
		}

		if !ok && it.waitAPI {
			pending = append(pending, it)
		}
	}

	return pending
}
