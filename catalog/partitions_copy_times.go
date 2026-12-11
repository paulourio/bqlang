package catalog

import (
	"context"
	"crypto/sha1" //nolint:gosec // a cache key, not a security boundary
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// PartitionsCopy names a user-maintained copy of INFORMATION_SCHEMA.PARTITIONS
// and its columns as the caller resolved them. bqlang validates the names
// but does not inspect the table: a wrong name fails the query, which is
// reported in ObjectTimesStatus.CopyError.
type PartitionsCopy struct {
	Table         TableRef // the copy, such as proj.ds.partitions
	Location      string   // the copy's dataset location (the job location)
	ProjectColumn string   // project_id or table_catalog
	DatasetColumn string   // dataset_id or table_schema
	TableColumn   string   // table_id or table_name
	// TimeColumn is last_modified_time when the copy has it, else its
	// time-partitioning column (when that partition's records were last
	// updated).
	TimeColumn      string
	TimeType        string // "TIMESTAMP", "DATETIME" or "DATE"
	PartitionColumn string // the copy's time-partitioning column; "" if none
	PartitionType   string // its type, same values as TimeType
	// MaxBytesBilled caps the copy query; <= 0 uses
	// IndexConfig.InfoSchemaMaxBytesBilled.
	MaxBytesBilled int64
}

const (
	// copyWatermarkSlack re-reads a day before the newest copy time: the
	// copy is written by the user's own scheduled job, which may land late.
	copyWatermarkSlack = 24 * time.Hour
	copyKeyPrefix      = "partitions_copy#"
)

var copyColumnRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,299}$`)

func isCopyTimeType(t string) bool {
	switch t {
	case "TIMESTAMP", "DATETIME", "DATE":
		return true
	default:
		return false
	}
}

func isValidCopyTable(name string) bool {
	// BigQuery table names allow more than dataset IDs do (Unicode, '-',
	// ' '), but a copy that bqlang reads stays within dataset characters.
	return isValidInfoSchemaDataset(name)
}

// validatePartitionsCopy normalizes c and reports the first invalid field.
func validatePartitionsCopy(c PartitionsCopy) (PartitionsCopy, error) {
	c.Table.Project = strings.TrimSpace(c.Table.Project)
	c.Table.Dataset = strings.TrimSpace(c.Table.Dataset)
	c.Table.Table = strings.TrimSpace(c.Table.Table)
	c.Location = strings.TrimSpace(c.Location)
	c.TimeType = strings.ToUpper(strings.TrimSpace(c.TimeType))
	c.PartitionType = strings.ToUpper(strings.TrimSpace(c.PartitionType))
	c.PartitionColumn = strings.TrimSpace(c.PartitionColumn)

	switch {
	case !isValidInfoSchemaProject(c.Table.Project) || !isValidInfoSchemaDataset(c.Table.Dataset) || !isValidCopyTable(c.Table.Table):
		return c, fmt.Errorf("%w: invalid PARTITIONS copy table %q", ErrInvalidTableRef, c.Table.FullName())
	case !isValidInfoSchemaRegion(c.Location):
		return c, fmt.Errorf("%w: invalid PARTITIONS copy location %q", ErrInvalidTableRef, c.Location)
	case !isCopyTimeType(c.TimeType):
		return c, fmt.Errorf("%w: invalid PARTITIONS copy time type %q", ErrInvalidTableRef, c.TimeType)
	case c.PartitionColumn != "" && !isCopyTimeType(c.PartitionType):
		return c, fmt.Errorf("%w: invalid PARTITIONS copy partition type %q", ErrInvalidTableRef, c.PartitionType)
	}

	for _, col := range []string{c.ProjectColumn, c.DatasetColumn, c.TableColumn, c.TimeColumn} {
		if !copyColumnRE.MatchString(col) {
			return c, fmt.Errorf("%w: invalid PARTITIONS copy column %q", ErrInvalidTableRef, col)
		}
	}

	if c.PartitionColumn != "" && !copyColumnRE.MatchString(c.PartitionColumn) {
		return c, fmt.Errorf("%w: invalid PARTITIONS copy column %q", ErrInvalidTableRef, c.PartitionColumn)
	}

	return c, nil
}

// copyKey identifies a copy and its columns, so a changed setting gets its
// own watermark and freshness.
func copyKey(c PartitionsCopy) string {
	h := sha1.Sum([]byte(strings.ToLower(strings.Join([]string{ //nolint:gosec // see import
		c.Table.Project, c.Table.Dataset, c.Table.Table, c.Location,
		c.ProjectColumn, c.DatasetColumn, c.TableColumn,
		c.TimeColumn, c.TimeType, c.PartitionColumn, c.PartitionType,
	}, "\x00"))))

	return copyKeyPrefix + hex.EncodeToString(h[:])[:16]
}

// copyTimePredicate filters col of typ to values after the @w watermark
// (Unix microseconds), or at it too when inclusive. A DATE column keeps the
// watermark's own day.
func copyTimePredicate(col, typ string, inclusive bool) string {
	op := ">"
	if inclusive {
		op = ">="
	}

	switch typ {
	case "DATE":
		return "`" + col + "` >= DATE(TIMESTAMP_MICROS(@w))"
	case "DATETIME":
		return "`" + col + "` " + op + " DATETIME(TIMESTAMP_MICROS(@w))"
	default:
		return "`" + col + "` " + op + " TIMESTAMP_MICROS(@w)"
	}
}

// buildPartitionsCopyTimesSQL aggregates the copy to each table's latest
// time past @w, oldest first, with one row past maxRows so a cut result
// shows. When the copy is partitioned on a column other than its time
// column, the same bound is applied to the partition column so BigQuery
// prunes partitions. That is safe because a copy row's partition time
// (when its records were last updated) is never earlier than the time it
// records, so every row past the time bound also passes the partition bound.
//
// Rows come in (millisecond, CONCAT(project, '.', dataset, '.', table))
// order. With keyset, the
// run continues a capped one: it reads the watermark's millisecond again
// and skips the rows up to @key, the last one received. Without it, a DATE
// copy, whose times are all midnights, or more tables than the cap sharing
// a millisecond would return the same capped rows on every run.
func buildPartitionsCopyTimesSQL(c PartitionsCopy, maxRows int, keyset bool) string {
	var b strings.Builder

	fmt.Fprintf(&b, " SELECT `%s`, `%s`, `%s`,\n"+
		"        UNIX_MICROS(MAX(TIMESTAMP(`%s`))) AS modified_us\n"+
		"   FROM `%s`.`%s`.`%s`\n"+
		"  WHERE %s",
		c.ProjectColumn, c.DatasetColumn, c.TableColumn, c.TimeColumn,
		c.Table.Project, c.Table.Dataset, c.Table.Table,
		copyTimePredicate(c.TimeColumn, c.TimeType, keyset))

	if c.PartitionColumn != "" && !strings.EqualFold(c.PartitionColumn, c.TimeColumn) {
		fmt.Fprintf(&b, "\n    AND %s", copyTimePredicate(c.PartitionColumn, c.PartitionType, keyset))
	}

	b.WriteString("\n  GROUP BY 1, 2, 3")

	if keyset {
		fmt.Fprintf(&b, "\n HAVING DIV(modified_us, 1000) > DIV(@w, 1000)"+
			"\n     OR (DIV(modified_us, 1000) = DIV(@w, 1000)"+
			"\n         AND CONCAT(`%s`, '.', `%s`, '.', `%s`) > @key)",
			c.ProjectColumn, c.DatasetColumn, c.TableColumn)
	}

	// The order is the keyset's own expression: a column-by-column order
	// disagrees with the string compare when one project ID is a prefix of
	// another (`acme` and `acme-prod`), and a resume would skip rows.
	fmt.Fprintf(&b, "\n  ORDER BY DIV(modified_us, 1000) ASC, CONCAT(`%s`, '.', `%s`, '.', `%s`) ASC\n  LIMIT %d",
		c.ProjectColumn, c.DatasetColumn, c.TableColumn, max(maxRows, 1)+1)

	return b.String()
}

// copyPlan is the copy part of one RefreshObjectTimes call.
type copyPlan struct {
	spec PartitionsCopy
	key  string
	due  bool
}

func (p *copyPlan) project() string { return p.spec.Table.Project }

func (s *Store) copyFresh(billing string, p *copyPlan, now time.Time) bool {
	return s.indexer.hasIndexMetaScope(objectTimesScope, billing, p.project(), p.key, now)
}

// setCopyError records the copy's last error in the status.
func (s *Store) setCopyError(scope string, err error) {
	st := &s.objectTimes

	st.mu.Lock()
	st.status.CopyError, st.status.CopyErrorAt = scope+": "+err.Error(), s.now()
	st.mu.Unlock()

	s.notifyIndexStatusSubscribers()
}

// clearCopyError forgets the copy error, notifying subscribers only when
// there was one.
func (s *Store) clearCopyError() {
	st := &s.objectTimes

	st.mu.Lock()
	had := st.status.CopyError != ""
	st.status.CopyError, st.status.CopyErrorAt = "", time.Time{}
	st.mu.Unlock()

	if had {
		s.notifyIndexStatusSubscribers()
	}
}

// refreshCopyTimes runs the copy query of plan and applies its rows. It
// returns an error only when the whole run must stop.
func (s *Store) refreshCopyTimes(ctx context.Context, plan objectTimesPlan, r *objectTimesRun) error {
	idx := s.indexer
	st := &s.objectTimes
	cp := plan.copy
	scope := "PARTITIONS copy " + cp.spec.Table.FullName()
	maxRows := clampInfoSchemaCap(plan.cfg.InfoSchemaMaxTotalRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows)

	st.update(r, func(o *ObjectTimesRefresh) { o.CopyQueried = true })

	wm := s.readWatermark(cp.project(), cp.key)
	keyset := wm.capped && wm.lastKey != ""

	params := []bqQueryParam{int64QueryParam("w", wm.since(copyWatermarkSlack))}
	if keyset {
		params = append(params, stringQueryParam("key", wm.lastKey))
	}

	maxBytes := cp.spec.MaxBytesBilled
	if maxBytes <= 0 {
		maxBytes = plan.cfg.InfoSchemaMaxBytesBilled
	}

	rows, truncated, err := idx.timesQuery(ctx, infoSchemaRowsQuery{
		billing:        plan.billing,
		location:       cp.spec.Location,
		source:         scope,
		sql:            buildPartitionsCopyTimesSQL(cp.spec, maxRows, keyset),
		maxBytesBilled: maxBytes,
		labels:         plan.cfg.InfoSchemaLabels,
		params:         params,
	}, maxRows)

	switch idx.classifyTimesErr(ctx, scope, err) {
	case timesErrNone:
	case timesErrStop:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		return fmt.Errorf("%w: object times refresh stopped", ErrRateLimited)
	case timesErrRefusal:
		// A copy that cannot be read is a setting to fix: show it, and
		// try again tomorrow or when the setting changes (a new key).
		s.setCopyError(scope, err)
		s.markCopyFresh(plan.billing, cp)

		return nil
	case timesErrFailure:
		s.setCopyError(scope, err)

		return nil
	}

	parsed, newest := parseCopyTimeRows(rows)
	if !s.disk.applyCopyTimes(parsed, s.now()) {
		err = fmt.Errorf("%w: could not write copy times to cache.db", ErrAPIError)
		idx.recordError(scope, err)
		s.setCopyError(scope, err)

		return nil
	}

	if newest > 0 {
		lastKey := ""
		if truncated && len(rows) > 0 {
			f := &rows[len(rows)-1].F
			lastKey = queryCellString(f[0].V) + "." + queryCellString(f[1].V) + "." + queryCellString(f[2].V)
		}
		s.writeWatermarkAfter(cp.project(), cp.key, newest, truncated, lastKey)
	}

	s.clearCopyError()
	s.markCopyFresh(plan.billing, cp)
	st.mu.Lock()
	r.result.CopyRows += len(rows)
	r.result.Capped = r.result.Capped || truncated
	r.changed.add(copyRowRefs(parsed), st.changedTablesCap())
	st.mu.Unlock()

	return nil
}

func (s *Store) markCopyFresh(billing string, cp *copyPlan) {
	now := s.now()
	s.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    objectTimesScope,
		BillingLower: billing,
		ProjectLower: cp.project(),
		DatasetLower: cp.key,
		Status:       "ok",
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(objectTimesTTL).UnixNano(),
	}, now)
}

// parseCopyTimeRows reads (project, dataset, table, modified_us) rows and
// returns them with the newest time received.
func parseCopyTimeRows(rows []bqInfoSchemaRow) (out []copyTimeRow, newest int64) {
	out = make([]copyTimeRow, 0, len(rows))

	for i := range rows {
		f := &rows[i].F
		ref := TableRef{
			Project: strings.TrimSpace(queryCellString(f[0].V)),
			Dataset: strings.TrimSpace(queryCellString(f[1].V)),
			Table:   strings.TrimSpace(queryCellString(f[2].V)),
		}
		modified := cellMicrosToNS(f[3].V)
		newest = max(newest, modified)

		if !ref.IsComplete() || isTempDataset(ref.Dataset) || modified == 0 {
			continue
		}

		out = append(out, copyTimeRow{ref: ref, modified: modified})
	}

	return out, newest
}
