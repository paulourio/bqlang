package lintcli

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	store       *catalog.Store
	bigQueryAPI bool
	defProject  string
	defDataset  string
}

type prewarmItem struct {
	store   *catalog.Store
	ref     catalog.TableRef
	waitAPI bool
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
				_, _ = it.store.WaitForTable(ctx, it.ref, timeout)
			}
		}()
	}

	wg.Wait()
}

func collectUniquePrewarmItems(targets []*prewarmTarget) []prewarmItem {
	type dedupKey struct {
		store *catalog.Store
		ref   string
	}

	byKey := make(map[dedupKey]int)
	var items []prewarmItem

	for _, t := range targets {
		if t == nil || t.parsed == nil || t.store == nil {
			continue
		}

		refs := t.parsed.TableRefs(t.defProject, t.defDataset)
		for _, ref := range refs {
			k := dedupKey{store: t.store, ref: ref.NormalizedKey()}
			if idx, exists := byKey[k]; exists {
				if t.bigQueryAPI {
					items[idx].waitAPI = true
				}

				continue
			}

			byKey[k] = len(items)
			items = append(items, prewarmItem{
				store:   t.store,
				ref:     ref,
				waitAPI: t.bigQueryAPI,
			})
		}
	}

	return items
}

func enqueuePrewarmItems(items []prewarmItem) []prewarmItem {
	var pending []prewarmItem

	for _, it := range items {
		var ok bool
		if prefix, isWild := strings.CutSuffix(it.ref.Table, "*"); isWild {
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
