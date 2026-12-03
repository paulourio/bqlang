package analysis

import (
	"strings"

	"github.com/paulourio/bqlang/catalog"
)

// anyUnresolvedNowCached reports whether any ref that a cached statement
// failed to resolve is now in the catalog, which invalidates that cached
// result. Each distinct ref is looked up at most once per analysis pass, so
// many cached statements that share a missing table cost one lookup.
func (s *scriptState) anyUnresolvedNowCached(refs []catalog.TableRef) bool {
	store := s.Store()
	if store == nil || len(refs) == 0 {
		return false
	}

	for _, ref := range refs {
		key := strings.ToLower(ref.FullName())
		found, probed := s.probe[key]
		if !probed {
			_, found = store.GetTable(ref)
			if s.probe == nil {
				s.probe = make(map[string]bool)
			}

			s.probe[key] = found
		}

		if found {
			return true
		}
	}

	return false
}
