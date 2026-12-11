package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrInfoSchemaRefreshOffline is returned by RefreshInformationSchema when
// the store cannot reach BigQuery: the BigQuery API is off or no billing
// project is set.
var ErrInfoSchemaRefreshOffline = errors.New("catalog: INFORMATION_SCHEMA refresh needs the BigQuery API and a billing project")

// InfoSchemaRefresh reports what RefreshInformationSchema loaded.
type InfoSchemaRefresh struct {
	Queries int // INFORMATION_SCHEMA.TABLES queries run: one per project and location
	// ColumnQueries counts the INFORMATION_SCHEMA.COLUMNS queries run, one
	// per project and location, when IndexConfig.UseInformationSchema is on.
	ColumnQueries int
	Datasets      int // datasets whose tables the queries answered
	Listed        int // datasets listed one by one with tables.list (not answered, or partial)
	Failed        int // datasets whose listing failed
}

// RefreshInformationSchema reloads the tables of every dataset the catalog
// knows in locations (nil or empty: every location), with one
// INFORMATION_SCHEMA.TABLES query per project and location. The queries run
// in the billing project under the index's caps and labels (bqlang's
// bounds: InfoSchemaMaxPerDataset, InfoSchemaMaxTotalRows and
// InfoSchemaMaxBytesBilled). Datasets a query does not answer, and partial
// ones, are listed one by one.
//
// It runs in the caller's goroutine, whether or not the background index
// is on, and returns when every dataset has been tried or ctx ends. A
// failed query that is not a limit or a tombstone stops the refresh and
// returns its error. A dataset that fails to list is counted in Failed and
// the first such error is returned after the rest are done.
//
// With IndexConfig.UseInformationSchema on, it also reloads the partitioning
// and clustering columns of the same projects and locations, with one
// regional INFORMATION_SCHEMA.COLUMNS query each, or, where BigQuery denies
// the regional view, with batched queries of the dataset views.
//
// It also makes the next RefreshObjectTimes run for those projects a full
// one: it forgets the remembered TABLE_STORAGE and VIEWS refusals and the
// watermarks, so every time is read again.
func (s *Store) RefreshInformationSchema(ctx context.Context, locations []string) (InfoSchemaRefresh, error) {
	var out InfoSchemaRefresh

	if s == nil || s.indexer == nil || s.rest == nil || !s.opts.BigQueryAPIEnabled {
		return out, ErrInfoSchemaRefreshOffline
	}

	idx := s.indexer
	cfg := s.currentIndexConfig()

	billing := idx.infoSchemaBillingProject(cfg)
	if billing == "" {
		return out, ErrInfoSchemaRefreshOffline
	}

	s.infoRefreshMu.Lock()
	defer s.infoRefreshMu.Unlock()

	want := locationSet(locations)
	now := s.now()

	projects, _ := idx.selectActiveProjects(cfg)

	// A refresh the user asked for makes the next RefreshObjectTimes run a
	// full one, refused regional views included. It sends no times query
	// itself.
	idx.resetObjectTimes(projects)

	firstErr, err := s.fetchMissingDatasetLists(ctx, projects)
	if err != nil {
		return out, err
	}

	due := idx.collectInfoSchemaDatasets(projects, want)

	// Threshold 1: every project and location goes to INFORMATION_SCHEMA,
	// since the caller asked for it.
	groups, fallback := idx.partitionInfoSchemaGroups(billing, due, 1, now)

	groupFallback, err := idx.refreshInfoSchemaGroups(ctx, cfg, billing, groups, now, &out)
	if err != nil {
		return out, err
	}

	fallback = append(fallback, groupFallback...)

	if err := idx.refreshLiveColumns(ctx, cfg, billing, groups, &out); err != nil {
		return out, err
	}

	listErr, ctxErr := idx.listInfoSchemaFallback(ctx, cfg, fallback, &out)
	if ctxErr != nil {
		return out, ctxErr
	}

	if firstErr == nil {
		firstErr = listErr
	}

	return out, firstErr
}

// fetchMissingDatasetLists lists datasets for any active project whose
// dataset list is not cached yet, so the refresh sees locations even when
// the background index is off. It returns the first listing error alongside
// any context cancellation error that stopped the walk.
func (s *Store) fetchMissingDatasetLists(ctx context.Context, projects []string) (firstErr, ctxErr error) {
	for _, proj := range projects {
		if err := ctx.Err(); err != nil {
			return firstErr, err
		}

		if s.DatasetListCached(proj) {
			continue
		}

		var budget liveSearchBudget

		s.liveFetchDatasetList(ctx, proj, &budget)

		if budget.result.err != nil && firstErr == nil {
			firstErr = budget.result.err
		}
	}

	return firstErr, nil
}

// collectInfoSchemaDatasets gathers datasets for projects filtered by want.
// The same dataset comes from the disk cache and from memory, and a copy may
// lack its location: keep one per dataset, the one with a location if there
// is one.
func (idx *catalogIndexer) collectInfoSchemaDatasets(projects []string, want map[string]bool) []DatasetSummary {
	var due []DatasetSummary

	at := make(map[string]int)

	for _, proj := range projects {
		idx.collectProjectDatasetsForStage3(proj, func(ds DatasetSummary) {
			if !datasetMatchesIndexScope(ds, "") {
				return
			}

			if len(want) > 0 && !want[strings.ToLower(strings.TrimSpace(ds.Location))] {
				return
			}

			key := strings.ToLower(ds.Ref.Project + "." + ds.Ref.Dataset)
			if i, dup := at[key]; dup {
				if due[i].Location == "" && ds.Location != "" {
					due[i] = ds
				}

				return
			}

			at[key] = len(due)
			due = append(due, ds)
		})
	}

	return due
}

func (idx *catalogIndexer) refreshInfoSchemaGroups(
	ctx context.Context,
	cfg IndexConfig,
	billing string,
	groups []infoSchemaRegionGroup,
	now time.Time,
	out *InfoSchemaRefresh,
) ([]DatasetSummary, error) {
	var fallback []DatasetSummary

	for _, grp := range groups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if idx.isInfoSchemaTombstoned(billing, grp.project, now) {
			fallback = append(fallback, grp.due...)

			continue
		}

		out.Queries++

		if err := idx.limiter.wait(ctx); err != nil {
			return nil, err
		}

		fetchStarted := idx.store.fetchStartTime()

		res, err := idx.store.rest.queryInfoSchemaTables(ctx, infoSchemaTablesRequest{
			BillingProject: billing,
			TargetProject:  grp.project,
			Location:       grp.location,
			MaxPerDataset:  cfg.InfoSchemaMaxPerDataset,
			MaxTotalRows:   cfg.InfoSchemaMaxTotalRows,
			MaxBytesBilled: cfg.InfoSchemaMaxBytesBilled,
			Labels:         cfg.InfoSchemaLabels,
		})
		if err != nil {
			if !idx.handleInfoSchemaError(billing, grp, err, idx.store.now()) {
				return nil, err
			}

			fallback = append(fallback, grp.due...)

			continue
		}

		idx.recordSuccess()

		fb, partial := idx.persistInfoSchemaRegion(cfg, grp, res, fetchStarted)
		out.Datasets += len(grp.due) - len(fb) - len(partial)
		fallback = append(fallback, fb...)
		fallback = append(fallback, partial...)
	}

	return fallback, nil
}

// refreshLiveColumns reloads the regional COLUMNS result of each group's
// project and location, fresh or not. Only cancellation and rate limiting
// stop it; a failed query is logged and tombstoned as in the index.
func (idx *catalogIndexer) refreshLiveColumns(
	ctx context.Context,
	cfg IndexConfig,
	billing string,
	groups []infoSchemaRegionGroup,
	out *InfoSchemaRefresh,
) error {
	if !cfg.UseInformationSchema {
		return nil
	}

	for _, grp := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}

		t := liveColumnsTarget{project: grp.project, location: grp.location}
		if idx.isLiveColumnsTombstoned(billing, t, idx.store.now()) {
			continue
		}

		queried, ok := idx.loadLiveColumns(ctx, cfg, billing, t)
		if queried {
			out.ColumnQueries++
		}

		if !ok {
			if err := ctx.Err(); err != nil {
				return err
			}

			return fmt.Errorf("%w: INFORMATION_SCHEMA.COLUMNS refresh stopped", ErrRateLimited)
		}
	}

	return nil
}

func (idx *catalogIndexer) listInfoSchemaFallback(
	ctx context.Context,
	cfg IndexConfig,
	fallback []DatasetSummary,
	out *InfoSchemaRefresh,
) (firstErr, ctxErr error) {
	for _, ds := range fallback {
		if err := ctx.Err(); err != nil {
			return firstErr, err
		}

		out.Listed++

		if err := idx.listDatasetTablesNow(ctx, cfg, ds.Ref.Project, ds.Ref.Dataset); err != nil {
			out.Failed++

			if firstErr == nil {
				firstErr = err
			}
		}
	}

	return firstErr, nil
}

// listDatasetTablesNow lists one dataset's tables with tables.list and
// persists them, as the index's refresh does, but without the index's
// lease and enabled checks: a refresh the caller asked for runs whether
// or not the background index is on.
func (idx *catalogIndexer) listDatasetTablesNow(ctx context.Context, cfg IndexConfig, project, dataset string) error {
	if err := idx.limiter.wait(ctx); err != nil {
		return err
	}

	var (
		prev    indexMetaRow
		hasPrev bool
	)
	if idx.store.disk != nil {
		prev, hasPrev = idx.store.disk.getIndexMeta("dataset", "", project, dataset)
	}

	fetchStarted := idx.store.fetchStartTime()

	// A failure is returned, not recorded as a backoff: a refresh the
	// caller asked for must not stall the background index.
	page, _, err := idx.store.rest.ListTablesWithETag(ctx, project, dataset, "")
	if err != nil {
		return err
	}

	idx.recordSuccess()
	idx.persistDatasetTablesPage(cfg, project, dataset, page, prev, hasPrev, fetchStarted, true, "")

	return nil
}

// locationSet is the lower-cased, trimmed set of locations (nil: every
// location).
func locationSet(locations []string) map[string]bool {
	if len(locations) == 0 {
		return nil
	}

	out := make(map[string]bool, len(locations))

	for _, l := range locations {
		if l = strings.ToLower(strings.TrimSpace(l)); l != "" {
			out[l] = true
		}
	}

	return out
}
