package catalog

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
)

type entityCacheEntry[V any] struct {
	meta      V
	project   string
	fetchedAt time.Time
	static    bool
}

type entityFetchPolicy struct {
	trackNotFound bool
	notifyAlways  bool
}

// boundedEntityCache holds a bounded, TTL-aware in-memory metadata cache
// paired with async fetch deduplication and negative-lookup backoff.
// All *Locked methods require the owning Store's mu to be held.
type boundedEntityCache[V any] struct {
	kind            string
	maxEntries      int
	queueSize       int
	entries         map[string]entityCacheEntry[V]
	pending         map[string]struct{}
	neg             map[string]negCacheEntry
	fullWarned      bool
	queueFullWarned atomic.Bool
	ch              chan TableRef
}

func (c *boundedEntityCache[V]) init(kind string, maxEntries, queueSize int) {
	c.kind = kind
	c.maxEntries = maxEntries
	c.queueSize = queueSize
	c.entries = make(map[string]entityCacheEntry[V])
	c.pending = make(map[string]struct{})
	c.neg = make(map[string]negCacheEntry)
	c.ch = make(chan TableRef, queueSize)
}

func (c *boundedEntityCache[V]) isExpired(s *Store, e entityCacheEntry[V], now time.Time) bool {
	if e.static {
		return false
	}

	if s.isStaleFetch(e.fetchedAt) {
		return true
	}

	ttl := s.ttlForProject(e.project)

	return ttl > 0 && now.Sub(e.fetchedAt) > ttl
}

func (c *boundedEntityCache[V]) getLocked(s *Store, key string, now time.Time) (V, bool) {
	if e, ok := c.entries[key]; ok && !c.isExpired(s, e, now) {
		return e.meta, true
	}

	var zero V

	return zero, false
}

func (c *boundedEntityCache[V]) getOrQueue(s *Store, ref TableRef) (V, bool) {
	var zero V

	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return zero, false
	}

	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.RLock()
	if meta, ok := c.getLocked(s, key, now); ok {
		s.mu.RUnlock()

		return meta, true
	}

	if !s.opts.BigQueryAPIEnabled || s.closed {
		s.mu.RUnlock()

		return zero, false
	}

	if _, pending := c.pending[key]; pending {
		s.mu.RUnlock()

		return zero, false
	}

	if isNegActive(c.neg, key, now) {
		s.mu.RUnlock()

		return zero, false
	}
	s.mu.RUnlock()

	s.mu.Lock()
	if meta, ok := c.getLocked(s, key, now); ok {
		s.mu.Unlock()

		return meta, true
	}

	queue := s.opts.BigQueryAPIEnabled && !s.closed
	if _, pending := c.pending[key]; pending {
		queue = false
	}

	if isNegActive(c.neg, key, now) {
		queue = false
	}

	if queue {
		c.pending[key] = struct{}{}
	}
	s.mu.Unlock()

	if !queue {
		return zero, false
	}

	select {
	case c.ch <- ref:
		c.queueFullWarned.Store(false)
	default:
		s.mu.Lock()
		delete(c.pending, key)
		s.mu.Unlock()
		c.warnQueueFull(s, ref)
	}

	return zero, false
}

func (c *boundedEntityCache[V]) warnQueueFull(s *Store, ref TableRef) {
	if c.queueFullWarned.CompareAndSwap(false, true) {
		s.logger.LogAttrs(context.Background(), slog.LevelWarn,
			"bigquery "+c.kind+" fetch queue is full; the "+c.kind+" is fetched on a later lookup",
			slog.String(c.kind, ref.FullName()), slog.Int("queue_size", c.queueSize))
	}
}

// putLocked caches meta, dropping expired entries first. A full cache of fresh
// entries keeps them, caches nothing, and warns once until it has room again.
func (c *boundedEntityCache[V]) putLocked(
	s *Store,
	key string,
	ref TableRef,
	meta V,
	fetchedAt time.Time,
	static bool,
) bool {
	now := s.now()
	if _, ok := c.entries[key]; !ok && len(c.entries) >= c.maxEntries {
		for k, e := range c.entries {
			if c.isExpired(s, e, now) {
				delete(c.entries, k)
			}
		}
	}

	if _, ok := c.entries[key]; !ok && len(c.entries) >= c.maxEntries {
		if !c.fullWarned {
			c.fullWarned = true
			s.logger.Warn(c.kind+" metadata cache is full; further "+c.kind+"s are not cached until older ones expire",
				slog.Int("limit", c.maxEntries), slog.String(c.kind, ref.FullName()))
		}

		return false
	}

	c.fullWarned = false
	c.entries[key] = entityCacheEntry[V]{
		meta:      meta,
		project:   ref.Project,
		fetchedAt: fetchedAt,
		static:    static,
	}

	return true
}

func (c *boundedEntityCache[V]) deleteDynamicLocked(key string) bool {
	if existing, existed := c.entries[key]; existed && !existing.static {
		delete(c.entries, key)
		c.fullWarned = false

		return true
	}

	return false
}

func (c *boundedEntityCache[V]) refreshOneLocked(key string) {
	c.deleteDynamicLocked(key)
	delete(c.neg, key)
}

func (c *boundedEntityCache[V]) refreshAllLocked() {
	for k, e := range c.entries {
		if !e.static {
			delete(c.entries, k)
		}
	}
	c.fullWarned = false
	clear(c.neg)
}

func (c *boundedEntityCache[V]) pruneLocked(s *Store, now time.Time) {
	for k, e := range c.entries {
		if c.isExpired(s, e, now) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) < c.maxEntries {
		c.fullWarned = false
	}

	pruneExpiredNegMap(c.neg, now)
}

func (c *boundedEntityCache[V]) isPending(s *Store, ref TableRef) bool {
	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(c.pending) == 0 {
		return false
	}
	_, ok := c.pending[ref.NormalizedKey()]
	return ok
}

func (c *boundedEntityCache[V]) wait(ctx context.Context, s *Store, ref TableRef, maxWait time.Duration) (V, bool) {
	if meta, ok := c.getOrQueue(s, ref); ok || maxWait <= 0 {
		return meta, ok
	}

	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	key := strings.ToLower(ref.FullName())

	return waitForCond(ctx, maxWait, func() (V, bool, bool, <-chan struct{}) {
		now := s.now()

		s.mu.RLock()
		meta, fresh := c.getLocked(s, key, now)
		_, pending := c.pending[key]
		ch := s.fetchDoneCh
		closed := s.closed
		s.mu.RUnlock()

		if fresh {
			return meta, true, true, nil
		}

		var zero V
		if !pending || closed || ch == nil {
			return zero, false, true, nil
		}

		return zero, false, false, ch
	})
}

func (c *boundedEntityCache[V]) runWorker(
	s *Store,
	fetch func(context.Context, TableRef) (V, error),
	isValid func(V) bool,
	policy entityFetchPolicy,
) {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case ref := <-c.ch:
			if s.ctx.Err() != nil {
				return
			}

			c.processFetch(s, ref, fetch, isValid, policy)
		}
	}
}

func (c *boundedEntityCache[V]) processFetch(
	s *Store,
	ref TableRef,
	fetch func(context.Context, TableRef) (V, error),
	isValid func(V) bool,
	policy entityFetchPolicy,
) {
	fetchStarted := s.fetchStartTime()
	meta, err := fetch(s.ctx, ref)
	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.Lock()
	delete(c.pending, key)

	notify := false

	switch {
	case err == nil && isValid(meta):
		delete(c.neg, key)
		stored := c.putLocked(s, key, ref, meta, fetchStarted, false)
		notify = policy.notifyAlways || stored
	case !errors.Is(err, context.Canceled):
		isNotFound := errors.Is(err, ErrTableNotFound)
		deleted := false
		if isNotFound {
			deleted = c.deleteDynamicLocked(key)
		}

		recordNegBackoffStatus(c.neg, key, now, policy.trackNotFound && isNotFound)
		s.logger.Warn("bigquery "+c.kind+" metadata fetch failed",
			slog.String(c.kind, ref.FullName()), slog.Any("error", err))
		notify = policy.notifyAlways || deleted
	}

	subs := s.snapshotUpdateSubscribersLocked()
	closed := s.closed
	s.broadcastFetchDoneLocked()
	s.mu.Unlock()

	if notify && !closed && s.ctx.Err() == nil {
		notifyUpdateSubscribers(subs, ref)
	}
}

// waitForCond polls check until it reports done (returning val, ok), or until
// ctx is canceled or maxWait elapses (returning the last val, false). When
// check returns done == false, it must provide a non-nil broadcast channel
// waitCh to sleep on before re-polling.
func waitForCond[T any](
	ctx context.Context,
	maxWait time.Duration,
	check func() (val T, ok, done bool, waitCh <-chan struct{}),
) (T, bool) {
	val, ok, done, waitCh := check()
	if done || waitCh == nil {
		return val, ok
	}

	if maxWait <= 0 {
		return val, false
	}

	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return val, false
		case <-timer.C:
			return val, false
		case <-waitCh:
		}

		val, ok, done, waitCh = check()
		if done || waitCh == nil {
			return val, ok
		}
	}
}
