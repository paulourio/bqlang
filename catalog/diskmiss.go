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
	// minDiskMissRing is the miss memo's initial ring size. Both minDiskMissRing
	// and maxDiskMisses must remain powers of two so ring wraparound lowers to
	// a bitmask instead of integer division.
	minDiskMissRing = 64

	_ = uint(0) - uint((minDiskMissRing&(minDiskMissRing-1))|(maxDiskMisses&(maxDiskMisses-1)))
)

// diskMissMemo remembers recent disk cache misses for one Store, holding at
// most maxDiskMisses of them in the order they were recorded. A full memo
// keeps the misses it has rather than making room by forgetting fresh ones:
// an analysis pass that references more distinct missing tables than the
// limit would otherwise forget, in the middle of the pass, the misses it
// recorded first and query them again. The memo is not safe for concurrent
// use; Store guards it with s.mu.
type diskMissMemo struct {
	at map[string]diskMiss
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

type diskMiss struct {
	at time.Time
	// Empty for an absent row. Otherwise only exact lookups for a
	// different spelling miss the one row under this folded key.
	dataset, table string
}

type diskMissSlot struct {
	key string
	at  time.Time
}

func (m *diskMissMemo) fresh(key string, now time.Time) bool {
	miss, ok := m.at[key]

	return ok && now.Sub(miss.at) < diskMissTTL
}

func (m *diskMissMemo) freshRef(ref TableRef, now time.Time, allowFold bool) bool {
	if len(m.at) == 0 {
		return false
	}

	var miss diskMiss
	var ok bool
	var buf [tableRefStackBufLen]byte
	if key := stackTableKey(buf[:0], ref, true); key != nil {
		miss, ok = m.at[string(key)]
	} else {
		miss, ok = m.at[diskMissKey(ref)]
	}
	if !ok || now.Sub(miss.at) >= diskMissTTL {
		return false
	}
	return miss.table == "" || (!allowFold && (miss.dataset != ref.Dataset || miss.table != ref.Table))
}

// add records a miss for key at now. It reports whether the miss was
// recorded and, when it was not, whether this is the first refusal since the
// memo was last able to record one.
func (m *diskMissMemo) add(key string, now time.Time) (added, firstRefusal bool) {
	return m.record(key, now, TableRef{})
}

func (m *diskMissMemo) record(key string, now time.Time, present TableRef) (added, firstRefusal bool) {
	delete(m.at, key) // Its slot, if any, turns stale.
	m.evictExpired(now)

	if m.n >= maxDiskMisses {
		m.compact(now)
	}

	if len(m.at) >= maxDiskMisses {
		firstRefusal = !m.full
		m.full = true

		return false, firstRefusal
	}

	if m.at == nil {
		m.at = make(map[string]diskMiss)
	}

	if m.n == len(m.ring) {
		m.compact(now)
		if m.n == len(m.ring) {
			m.grow()
		}
	}

	ring := m.ring
	if len(ring) == 0 {
		return false, false
	}

	ring[(m.head+m.n)&(len(ring)-1)] = diskMissSlot{key: key, at: now}
	m.n++
	m.at[key] = diskMiss{at: now, dataset: strings.Clone(present.Dataset), table: strings.Clone(present.Table)}
	m.full = false

	return true, false
}

// compact removes stale (forgotten or superseded) and expired slots anywhere
// in the ring while preserving oldest-first order of live fresh slots.
func (m *diskMissMemo) compact(now time.Time) {
	ring := m.ring
	if m.n == 0 || len(ring) == 0 {
		return
	}

	mask := len(ring) - 1
	write := 0
	for i := range m.n {
		slot := ring[(m.head+i)&mask]
		miss, live := m.at[slot.key]
		if !live || !miss.at.Equal(slot.at) {
			continue
		}

		if now.Sub(miss.at) >= diskMissTTL {
			delete(m.at, slot.key)

			continue
		}

		if write != i {
			ring[(m.head+write)&mask] = slot
		}

		write++
	}

	for i := write; i < m.n; i++ {
		ring[(m.head+i)&mask] = diskMissSlot{}
	}

	m.n = write
	if m.n == 0 {
		m.head = 0
	}
}

// evictExpired drops stale and expired slots from the oldest end. Misses are
// recorded in roughly clock order, so it stops at the first fresh one.
func (m *diskMissMemo) evictExpired(now time.Time) {
	ring := m.ring
	if len(ring) == 0 {
		return
	}

	mask := len(ring) - 1
	for m.n > 0 {
		h := m.head & mask
		slot := ring[h]
		miss, live := m.at[slot.key]
		live = live && miss.at.Equal(slot.at)

		if live && now.Sub(miss.at) < diskMissTTL {
			return
		}

		if live {
			delete(m.at, slot.key)
		}

		ring[h] = diskMissSlot{}
		m.head = (h + 1) & mask
		m.n--
	}
}

// grow doubles the ring, up to maxDiskMisses slots, so a Store with few
// misses does not hold the full ring.
func (m *diskMissMemo) grow() {
	old := m.ring
	ring := make([]diskMissSlot, min(max(2*len(old), minDiskMissRing), maxDiskMisses))
	if len(old) > 0 {
		mask := len(old) - 1
		limit := min(m.n, len(ring))
		for i := range limit {
			ring[i] = old[(m.head+i)&mask]
		}
	}

	m.ring, m.head = ring, 0
}

// forget drops the miss for key. Its slot turns stale and leaves the ring
// when evictExpired reaches it, within diskMissTTL.
func (m *diskMissMemo) forget(key string) {
	delete(m.at, key)
}

func (m *diskMissMemo) reset() {
	clear(m.at)
	clear(m.ring)
	m.head, m.n, m.full = 0, 0, false
}

func diskMissKey(ref TableRef) string {
	return strings.ToLower(ref.FullName())
}

// recentDiskMissRef reports the current disk generation and whether a fresh miss
// for ref is remembered, without allocating a string key for ASCII TableRefs.
func (s *Store) recentDiskMissRef(ref TableRef, now time.Time, allowFold bool) (gen uint64, skip bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.diskGen, s.diskMisses.freshRef(ref, now, allowFold)
}

// recordDiskMiss remembers a miss observed by a lookup that started at gen. A
// miss is dropped when the generation moved on during the query, because the
// row may have been written meanwhile.
func (s *Store) recordDiskMiss(key string, gen uint64, now time.Time, present TableRef) {
	s.mu.Lock()
	if gen != s.diskGen {
		s.mu.Unlock()

		return
	}

	added, firstRefusal := s.diskMisses.record(key, now, present)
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

// invalidateDiskMissesLocked forgets every remembered miss, for a request
// to recheck every table: RefreshAll, and ClearNegativeCache on save.
func (s *Store) invalidateDiskMissesLocked() {
	s.diskGen++
	s.costGen.Add(1)
	s.diskMisses.reset()
}

func (s *Store) invalidateDiskMissFor(ref TableRef) {
	s.mu.Lock()
	s.invalidateDiskMissForLocked(ref)
	s.mu.Unlock()
}

// invalidateDiskMissForLocked records a change to the disk row of ref. Only
// the miss for ref is forgotten: the disk cache is keyed by table, so a row
// written for one table cannot answer a lookup of another. The generation
// still moves, so a read or miss in flight, which may predate the change,
// is not kept.
func (s *Store) invalidateDiskMissForLocked(ref TableRef) {
	s.diskGen++
	s.costGen.Add(1)
	s.diskMisses.forget(diskMissKey(ref))
}

func (s *Store) pruneDiskMissesLocked(now time.Time) {
	s.diskMisses.evictExpired(now)
}
