package catalog

import (
	"strings"
	"time"
)

const (
	// diskMissTTL bounds how long a disk cache miss is remembered. Rows written
	// by another process become visible to this Store within this delay.
	diskMissTTL = liveListRecheckCooldown
	// maxDiskMisses caps the miss memo; it is cleared when full.
	maxDiskMisses = 4096
)

// diskMiss records a disk cache lookup that found no usable row. gen is the
// Store's disk generation when the lookup started; any local write or
// invalidation bumps the generation and forgets every miss.
type diskMiss struct {
	gen uint64
	at  time.Time
}

func diskMissKey(ref TableRef) string {
	return strings.ToLower(ref.FullName())
}

// recentDiskMiss reports the current disk generation and whether a fresh miss
// for key is remembered, in which case the SQLite query can be skipped.
func (s *Store) recentDiskMiss(key string, now time.Time) (gen uint64, skip bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	miss, ok := s.diskMisses[key]

	return s.diskGen, ok && miss.gen == s.diskGen && now.Sub(miss.at) < diskMissTTL
}

// recordDiskMiss remembers a miss observed by a lookup that started at gen. A
// miss is dropped when the generation moved on during the query, because the
// row may have been written meanwhile.
func (s *Store) recordDiskMiss(key string, gen uint64, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if gen != s.diskGen {
		return
	}

	if s.diskMisses == nil || len(s.diskMisses) >= maxDiskMisses {
		s.diskMisses = make(map[string]diskMiss)
	}

	s.diskMisses[key] = diskMiss{gen: gen, at: now}
}

func (s *Store) invalidateDiskMisses() {
	s.mu.Lock()
	s.invalidateDiskMissesLocked()
	s.mu.Unlock()
}

func (s *Store) invalidateDiskMissesLocked() {
	s.diskGen++
	clear(s.diskMisses)
}

func (s *Store) pruneDiskMissesLocked(now time.Time) {
	for key, miss := range s.diskMisses {
		if miss.gen != s.diskGen || now.Sub(miss.at) >= diskMissTTL {
			delete(s.diskMisses, key)
		}
	}
}
