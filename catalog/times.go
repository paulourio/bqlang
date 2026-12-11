package catalog

import (
	"math"
	"time"
)

// Object times are stored in cache.db as Unix nanoseconds truncated to the
// millisecond, with 0 meaning unknown. tables.list and tables.get report
// milliseconds while INFORMATION_SCHEMA reports microseconds; truncating every
// source to the millisecond keeps a re-listed table's creation time equal to
// the stored one, so mergeStoredTimes does not mistake it for a recreated
// table.

// objectTimes holds an object's creation and last modification times in
// stored form (ms-truncated Unix nanoseconds, 0 = unknown).
type objectTimes struct {
	created, modified int64
}

func (t objectTimes) known() bool { return t.created != 0 || t.modified != 0 }

// timeNS converts t to stored form. The zero time and instants at or before
// the Unix epoch map to 0 (unknown); instants past the int64 range clamp.
func timeNS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}

	ms := t.UnixMilli()
	if ms <= 0 {
		return 0
	}

	return msToNS(ms)
}

// msToNS converts Unix milliseconds to stored form.
func msToNS(ms int64) int64 {
	if ms <= 0 {
		return 0
	}
	if ms > math.MaxInt64/int64(time.Millisecond) {
		return math.MaxInt64 / int64(time.Millisecond) * int64(time.Millisecond)
	}

	return ms * int64(time.Millisecond)
}

// microsToNS converts Unix microseconds to stored form (truncated to ms).
func microsToNS(us int64) int64 {
	if us <= 0 {
		return 0
	}

	return msToNS(us / 1000)
}

// nsToTime converts stored form back to a UTC time.Time; 0 yields the zero time.
func nsToTime(ns int64) time.Time {
	if ns <= 0 {
		return time.Time{}
	}

	return time.Unix(0, ns).UTC()
}

// truncTime normalizes t to millisecond precision in UTC, the precision the
// cache stores, so in-memory and on-disk matching agree.
func truncTime(t time.Time) time.Time {
	return nsToTime(timeNS(t))
}

func timesOf(created, modified time.Time) objectTimes {
	return objectTimes{created: timeNS(created), modified: timeNS(modified)}
}

func (t objectTimes) createdTime() time.Time  { return nsToTime(t.created) }
func (t objectTimes) modifiedTime() time.Time { return nsToTime(t.modified) }

// mergeStoredTimes merges a stored entry's times (old) with a newly written
// one (next). Two different non-zero creation times mean the object was
// dropped and recreated, so next wins whole. Otherwise the known creation time
// is kept and the later modification time wins.
func mergeStoredTimes(old, next objectTimes) objectTimes {
	if old.created != 0 && next.created != 0 && old.created != next.created {
		return next
	}

	out := objectTimes{created: next.created, modified: max(old.modified, next.modified)}
	if out.created == 0 {
		out.created = old.created
	}

	return out
}

// mergeHitTimes merges the times of two sources describing the same search
// hit: each time takes the later known value.
func mergeHitTimes(a, b objectTimes) objectTimes {
	return objectTimes{created: max(a.created, b.created), modified: max(a.modified, b.modified)}
}

// timesFromMeta reads tables.get times (ms) from meta.
func timesFromMeta(meta *TableMeta) objectTimes {
	if meta == nil {
		return objectTimes{}
	}

	return objectTimes{created: msToNS(meta.CreationTime.Int64()), modified: msToNS(meta.LastModifiedTime.Int64())}
}

// storedTimesMergeSQL returns the SET expressions that apply mergeStoredTimes
// to table tbl, reading the new times from the expressions newCreated and
// newModified. SQLite evaluates every SET expression against the old row, so
// modified_ns sees the old creation_ns.
func storedTimesMergeSQL(tbl, newCreated, newModified string) string {
	return `modified_ns = CASE WHEN ` + newCreated + ` != 0 AND ` + tbl + `.creation_ns != 0
			                  AND ` + newCreated + ` != ` + tbl + `.creation_ns
			             THEN ` + newModified + `
			             ELSE max(` + tbl + `.modified_ns, ` + newModified + `) END,
			creation_ns = CASE WHEN ` + newCreated + ` != 0 THEN ` + newCreated + ` ELSE ` + tbl + `.creation_ns END`
}
