package catalog

import (
	"log/slog"
	"strings"
	"time"
)

const (
	// diskMissTTL bounds how long a disk cache miss is remembered. Rows written
	// by another process become visible to this Store within this delay.
	diskMissTTL = liveListRecheckCooldown
	// maxDiskMisses caps the miss memo. Expired misses leave it oldest first;
	// while every slot holds a fresh miss, new misses are not remembered.
	maxDiskMisses = 4096
	// minDiskMissRing is the miss memo's initial ring size.
	minDiskMissRing = 64
)

// diskMissMemo remembers recent disk cache misses for one Store, holding at
// most maxDiskMisses of them in the order they were recorded. A full memo
// keeps the misses it has rather than making room by forgetting fresh ones:
// an analysis pass that references more distinct missing tables than the
// limit would otherwise forget, in the middle of the pass, the misses it
// recorded first and query them again. The memo is not safe for concurrent
// use; Store guards it with s.mu.
type diskMissMemo struct {
	at map[string]time.Time
	// ring holds the recorded keys oldest first, from head, n entries long.
	// It grows to at most maxDiskMisses slots.
	// A slot whose time no longer matches at[key] is stale: the key was
	// forgotten or recorded again later.
	ring []diskMissSlot
	head int
	n    int
	// full is set when a miss is refused and cleared when one is recorded,
	// so a full memo is reported once rather than on every lookup.
	full bool
}

type diskMissSlot struct {
	key string
	at  time.Time
}

func (m *diskMissMemo) fresh(key string, now time.Time) bool {
	at, ok := m.at[key]

	return ok && now.Sub(at) < diskMissTTL
}

// add records a miss for key at now. It reports whether the miss was
// recorded and, when it was not, whether this is the first refusal since the
// memo was last able to record one.
func (m *diskMissMemo) add(key string, now time.Time) (added, firstRefusal bool) {
	delete(m.at, key) // Its slot, if any, turns stale.
	m.evictExpired(now)

	if m.n == maxDiskMisses {
		firstRefusal = !m.full
		m.full = true

		return false, firstRefusal
	}

	if m.at == nil {
		m.at = make(map[string]time.Time)
	}

	if m.n == len(m.ring) {
		m.grow()
	}

	m.ring[(m.head+m.n)%len(m.ring)] = diskMissSlot{key: key, at: now}
	m.n++
	m.at[key] = now
	m.full = false

	return true, false
}

// evictExpired drops stale and expired slots from the oldest end. Misses are
// recorded in roughly clock order, so it stops at the first fresh one.
func (m *diskMissMemo) evictExpired(now time.Time) {
	for m.n > 0 {
		slot := m.ring[m.head]
		at, live := m.at[slot.key]
		live = live && at.Equal(slot.at)

		if live && now.Sub(at) < diskMissTTL {
			return
		}

		if live {
			delete(m.at, slot.key)
		}

		m.ring[m.head] = diskMissSlot{}
		m.head = (m.head + 1) % len(m.ring)
		m.n--
	}
}

// grow doubles the ring, up to maxDiskMisses slots, so a Store with few
// misses does not hold the full ring.
func (m *diskMissMemo) grow() {
	ring := make([]diskMissSlot, min(max(2*len(m.ring), minDiskMissRing), maxDiskMisses))
	for i := range m.n {
		ring[i] = m.ring[(m.head+i)%len(m.ring)]
	}

	m.ring, m.head = ring, 0
}

func (m *diskMissMemo) reset() {
	clear(m.at)
	clear(m.ring)
	m.head, m.n, m.full = 0, 0, false
}

func diskMissKey(ref TableRef) string {
	return strings.ToLower(ref.FullName())
}

// recentDiskMiss reports the current disk generation and whether a fresh miss
// for key is remembered, in which case the SQLite query can be skipped.
func (s *Store) recentDiskMiss(key string, now time.Time) (gen uint64, skip bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.diskGen, s.diskMisses.fresh(key, now)
}

// recordDiskMiss remembers a miss observed by a lookup that started at gen. A
// miss is dropped when the generation moved on during the query, because the
// row may have been written meanwhile.
func (s *Store) recordDiskMiss(key string, gen uint64, now time.Time) {
	s.mu.Lock()
	if gen != s.diskGen {
		s.mu.Unlock()

		return
	}

	added, firstRefusal := s.diskMisses.add(key, now)
	s.mu.Unlock()

	if added {
		return
	}

	s.diskMissesNotMemoized.Add(1)

	if firstRefusal {
		s.logger.Warn(
			"disk cache miss memo is full; further missing tables are queried on every lookup until older misses expire",
			slog.Int("limit", maxDiskMisses),
			slog.Duration("ttl", diskMissTTL),
			slog.String("table", key),
		)
	}
}

func (s *Store) invalidateDiskMisses() {
	s.mu.Lock()
	s.invalidateDiskMissesLocked()
	s.mu.Unlock()
}

func (s *Store) invalidateDiskMissesLocked() {
	s.diskGen++
	s.diskMisses.reset()
}

func (s *Store) pruneDiskMissesLocked(now time.Time) {
	s.diskMisses.evictExpired(now)
}
