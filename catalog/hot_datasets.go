package catalog

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// maxHotDatasets bounds the answer of HotDatasets and the dataset_usage rows
// it reads from cache.db.
const maxHotDatasets = 32

// HotDatasets returns at most limit datasets the user is likely to query
// next: the starred datasets (IndexConfig.PriorityDatasets) in their
// configured order, then the datasets with the highest decayed usage score
// (RecordDatasetHit, PutTableList and the tables queries read), down to the
// indexer's warm threshold, so a dataset last used weeks ago drops out.
// Datasets ranked by usage come back lowercased, as the usage table keys
// them. It reads only local state: the configuration, the buffered hits and
// at most maxHotDatasets rows of cache.db. Temporary datasets are left out.
func (s *Store) HotDatasets(limit int) []DatasetRef {
	if s == nil || limit <= 0 {
		return nil
	}

	limit = min(limit, maxHotDatasets)
	seen := make(map[datasetUsageKey]bool, limit)
	out := make([]DatasetRef, 0, limit)

	add := func(project, dataset string) {
		key := datasetUsageKey{
			projectLower: strings.ToLower(strings.TrimSpace(project)),
			datasetLower: strings.ToLower(strings.TrimSpace(dataset)),
		}
		if len(out) >= limit || key.projectLower == "" || key.datasetLower == "" || isTempDataset(key.datasetLower) || seen[key] {
			return
		}

		seen[key] = true
		out = append(out, DatasetRef{Project: strings.TrimSpace(project), Dataset: strings.TrimSpace(dataset)})
	}

	for _, ref := range s.IndexConfig().PriorityDatasets {
		add(ref.Project, ref.Dataset)
	}

	for _, key := range s.usedDatasets() {
		add(key.projectLower, key.datasetLower)
	}

	return out
}

// usedDatasets returns the warm datasets, highest decayed score first:
// the top maxHotDatasets rows of cache.db merged with the hits not yet
// flushed, or the in-memory usage of a store without a disk cache.
func (s *Store) usedDatasets() []datasetUsageKey {
	if s.usage == nil {
		return nil
	}

	rows := make(map[datasetUsageKey]usageRow, maxHotDatasets)

	if s.canPersistUsage() {
		if db, release, err := s.disk.acquireDB(false); err == nil {
			maps.Copy(rows, queryAllUsageRowsFromDB(diskReadContext(), db, maxHotDatasets))
			release()
		}
	}

	pending, mem := s.usage.snapshotPendingAndMem()
	for key, hit := range pending {
		rows[key] = mergeUsageRow(rows[key], hit)
	}

	maps.Copy(rows, mem)

	type scored struct {
		key   datasetUsageKey
		score float64
		last  int64
	}

	nowNS := s.now().UnixNano()
	ranked := make([]scored, 0, len(rows))

	for key, row := range rows {
		if score := decayUsageScore(row.hitScore, row.lastHitAt, nowNS); score >= usageWarmScoreThreshold {
			ranked = append(ranked, scored{key: key, score: score, last: row.lastHitAt})
		}
	}

	slices.SortFunc(ranked, func(a, b scored) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}

		if c := cmp.Compare(b.last, a.last); c != 0 {
			return c
		}

		return cmp.Or(cmp.Compare(a.key.projectLower, b.key.projectLower), cmp.Compare(a.key.datasetLower, b.key.datasetLower))
	})

	keys := make([]datasetUsageKey, 0, min(len(ranked), maxHotDatasets))
	for _, r := range ranked[:min(len(ranked), maxHotDatasets)] {
		keys = append(keys, r.key)
	}

	return keys
}
