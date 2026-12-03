package catalog

import (
	"context"
	"fmt"
	"slices"
	"sync"
)

type flightCall struct {
	cancel  context.CancelFunc
	doneCh  chan struct{}
	waiters int
	done    bool
	val     any
	err     error
}

// flightGroup deduplicates concurrent work by key with waiter reference
// counting: an in-flight call's context is canceled only once every waiting
// caller has abandoned it.
type flightGroup struct {
	mu      sync.Mutex
	flights map[string]*flightCall
}

func (g *flightGroup) waiters(key string) int {
	g.mu.Lock()
	defer g.mu.Unlock()

	if fl, ok := g.flights[key]; ok {
		return fl.waiters
	}

	return 0
}

func (g *flightGroup) acquire(
	key string,
	newFlightCtx func() (context.Context, context.CancelFunc),
	fn func(context.Context) (any, error),
) *flightCall {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.flights == nil {
		g.flights = make(map[string]*flightCall)
	}

	if fl, ok := g.flights[key]; ok {
		fl.waiters++

		return fl
	}

	flightCtx, cancel := newFlightCtx()
	fl := &flightCall{
		cancel:  cancel,
		doneCh:  make(chan struct{}),
		waiters: 1,
	}
	g.flights[key] = fl

	go func() {
		var (
			val any
			err error
		)

		defer func() {
			g.finish(key, fl, val, err)
		}()

		val, err = fn(flightCtx)
	}()

	return fl
}

func (g *flightGroup) finish(key string, fl *flightCall, val any, err error) {
	g.mu.Lock()
	fl.val = val
	fl.err = err
	fl.done = true
	if g.flights[key] == fl {
		delete(g.flights, key)
	}
	fl.cancel()
	close(fl.doneCh)
	g.mu.Unlock()
}

func (g *flightGroup) abandon(key string, fl *flightCall) {
	g.mu.Lock()
	fl.waiters--
	if fl.waiters <= 0 && !fl.done {
		if g.flights[key] == fl {
			delete(g.flights, key)
		}
		fl.cancel()
	}
	g.mu.Unlock()
}

func doFlight[T any](
	ctx context.Context,
	g *flightGroup,
	key string,
	newFlightCtx func() (context.Context, context.CancelFunc),
	fn func(context.Context) (T, error),
) (T, error) {
	fl := g.acquire(key, newFlightCtx, func(flightCtx context.Context) (any, error) {
		return fn(flightCtx)
	})

	var zero T

	select {
	case <-ctx.Done():
		g.abandon(key, fl)

		return zero, ctx.Err()
	case <-fl.doneCh:
		if fl.err != nil {
			return zero, fl.err
		}

		val, ok := fl.val.(T)
		if !ok {
			return zero, fmt.Errorf("%w: unexpected result type %T", ErrAPIError, fl.val)
		}

		return val, nil
	}
}

// subRegistry manages ordered, idempotently-unsubscribable callbacks plus one
// legacy single-callback slot. Callers must hold the owning mutex for all
// *Locked methods.
type subRegistry[F any] struct {
	nextID   uint64
	subs     map[uint64]F
	legacyID uint64
}

func (r *subRegistry[F]) subscribe(mu *sync.RWMutex, fn F) func() {
	mu.Lock()
	id := r.addLocked(fn)
	mu.Unlock()

	var once sync.Once

	return func() {
		once.Do(func() {
			mu.Lock()
			delete(r.subs, id)
			mu.Unlock()
		})
	}
}

func (r *subRegistry[F]) setLegacyLocked(fn F, present bool) {
	if r.legacyID != 0 {
		delete(r.subs, r.legacyID)
		r.legacyID = 0
	}

	if present {
		r.legacyID = r.addLocked(fn)
	}
}

func (r *subRegistry[F]) addLocked(fn F) uint64 {
	if r.subs == nil {
		r.subs = make(map[uint64]F)
	}

	r.nextID++
	id := r.nextID
	r.subs[id] = fn

	return id
}

func (r *subRegistry[F]) snapshotLocked() []F {
	if len(r.subs) == 0 {
		return nil
	}

	ids := make([]uint64, 0, len(r.subs))
	for id := range r.subs {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	out := make([]F, 0, len(ids))
	for _, id := range ids {
		out = append(out, r.subs[id])
	}

	return out
}
