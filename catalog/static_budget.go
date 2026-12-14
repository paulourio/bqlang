package catalog

import (
	"fmt"
	"strings"
	"time"
	"unsafe"
)

// Pinned tables cannot be evicted by the dynamic cache. Bound both their
// aggregate size and count across all schema directories and PutTable calls.
const (
	defaultMaxStaticBytes = 128 << 20
	maxSchemaRoots        = 64
	// The JSON decoder accepts 10,000 nested containers. Each record
	// consumes an array and an object. Keep file and Go inputs compatible.
	maxStaticDepth = 5000
)

// StaticLimitError returns the first limit that prevented loading a static
// table or schema directory. A nil error means no such limit was reached.
func (s *Store) StaticLimitError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.staticLimitErr
}

func (s *Store) staticLimit(err error) {
	s.mu.Lock()
	if s.staticLimitErr == nil {
		s.staticLimitErr = err
	}
	s.mu.Unlock()
	s.logger.Warn(err.Error())
}

func (s *Store) staticTableLimit(ref TableRef, name string, limit int64) {
	// Bound diagnostics even for arbitrarily large caller-supplied names.
	short := func(v string) string {
		if len(v) > 256 {
			return v[:256] + "..."
		}
		return v
	}
	ref.Project, ref.Dataset, ref.Table = short(ref.Project), short(ref.Dataset), short(ref.Table)
	s.staticLimit(fmt.Errorf("skipping table %q at static schema limit (%s=%d)", ref.FullName(), name, limit))
}

// A replacement can reuse the old table's space. Recheck under the write
// lock after measuring and copying the new table.
func (s *Store) staticAllowanceLocked(key string) (int64, bool) {
	prev := s.mem[key]
	return s.maxStaticBytes - s.staticBytes + prev.staticBytes,
		prev.static || len(s.mem)-s.memDynamic < s.memLimit()
}

func (s *Store) staticAllowance(ref TableRef) (int64, bool) {
	// Reject names that cannot fit alongside their identity key before
	// allocating it. Subtract each length separately to avoid overflow.
	remaining := s.maxStaticBytes
	for _, part := range [...]string{ref.Project, ref.Dataset, ref.Table} {
		if int64(len(part)) > remaining {
			s.staticTableLimit(ref, "max_bytes", s.maxStaticBytes)
			return 0, false
		}
		remaining -= int64(len(part))
	}
	n := fullNameLen(ref)
	if n == 0 {
		return 0, false
	}
	if n < 0 || int64(n) > remaining {
		s.staticTableLimit(ref, "max_bytes", s.maxStaticBytes)
		return 0, false
	}
	key := ref.IdentityKey()
	s.mu.RLock()
	available, ok := s.staticAllowanceLocked(key)
	s.mu.RUnlock()
	if !ok {
		s.staticTableLimit(ref, "max_tables", int64(s.memLimit()))
	}
	return available, ok
}

func sharesExternalSchema(m *TableMeta) bool {
	ext := m.ExternalDataConfig
	return ext != nil && ext.Schema != nil && len(m.Schema) > 0 &&
		len(m.Schema) == len(ext.Schema.Fields) && &m.Schema[0] == &ext.Schema.Fields[0]
}

// Bound caller-owned metadata before Clone and Normalize recurse or allocate.
// Rebuild labels only once, when copying their keys and values for storage.
func (s *Store) putStaticCopy(meta *TableMeta) {
	input := *meta
	input.Ref = input.Ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	available, ok := s.staticAllowance(input.Ref)
	if !ok {
		return
	}
	if sharesExternalSchema(&input) {
		// Normalize will restore the alias after cloning the fields once.
		input.Schema = nil
	}
	if _, ok := s.measureStatic(&input, available, false); !ok {
		return
	}
	input.Labels = nil
	cp := input.Clone()
	cp.Labels = meta.Labels
	cp.Normalize(TableRef{})
	s.putStatic(cp)
}

// putStatic receives an owned, normalized table. Labels may still be shared.
func (s *Store) putStatic(meta *TableMeta) {
	available, ok := s.staticAllowance(meta.Ref)
	if !ok {
		return
	}
	size, ok := s.measureStatic(meta, available, true)
	if !ok {
		return
	}
	// An incomplete reference's key can itself be a substring.
	key := meta.Ref.IdentityKey()
	s.mu.Lock()
	available, ok = s.staticAllowanceLocked(key)
	if !ok || size > available {
		s.mu.Unlock()
		if !ok {
			s.staticTableLimit(meta.Ref, "max_tables", int64(s.memLimit()))
		} else {
			s.staticTableLimit(meta.Ref, "max_bytes", s.maxStaticBytes)
		}
		return
	}
	s.staticBytes += size - s.mem[key].staticBytes
	s.putLocked(meta, time.Time{}, true)
	entry := s.mem[key]
	entry.staticBytes = size
	s.mem[key] = entry
	s.invalidateDiskMissForLocked(meta.Ref)
	s.mu.Unlock()
}

// The same walk measures caller input and compacts normalized metadata.
// Never retain a substring of an arbitrarily large backing allocation.
type staticBudget struct {
	n, limit      int64
	compact       bool
	depthExceeded bool
}

func (s *Store) measureStatic(m *TableMeta, limit int64, compact bool) (int64, bool) {
	b := staticBudget{limit: limit, compact: compact}
	b.table(m)
	if b.depthExceeded {
		s.staticTableLimit(m.Ref, "max_depth", maxStaticDepth)
		return 0, false
	}
	if b.n > limit {
		s.staticTableLimit(m.Ref, "max_bytes", s.maxStaticBytes)
		return 0, false
	}
	return b.n, true
}

func staticText[T ~string](b *staticBudget, p *T) {
	b.n += int64(len(*p))
	if b.compact && b.n <= b.limit {
		*p = T(strings.Clone(string(*p)))
	}
}

func (b *staticBudget) text(values ...*string) {
	for _, v := range values {
		staticText(b, v)
	}
}

func (b *staticBudget) table(m *TableMeta) {
	b.n = int64(unsafe.Sizeof(*m)) + 512 + int64(fullNameLen(m.Ref))
	b.text(&m.Ref.Project, &m.Ref.Dataset, &m.Ref.Table, &m.Kind, &m.Etag, &m.ID, &m.SelfLink, &m.FriendlyName, &m.Description, &m.Location)
	staticText(b, &m.Type)
	staticText(b, &m.PartitionSource)
	b.labels(m)
	if p := m.Partitioning; p != nil {
		staticText(b, &p.Kind)
		b.text(&p.Field, &p.Type)
	}
	if p := m.TimePartitioning; p != nil {
		b.text(&p.Type, &p.Field)
	}
	if p := m.RangePartitioning; p != nil {
		b.text(&p.Field)
	}
	if c := m.Clustering; c != nil {
		b.items(c.Fields)
	}
	if v := m.View; v != nil {
		b.text(&v.Query)
	}
	if v := m.MaterializedView; v != nil {
		b.text(&v.Query, &v.MaxStaleness)
	}
	b.columns(m.Schema, 1)
	if ext := m.ExternalDataConfig; ext != nil {
		b.text(&ext.SourceFormat, &ext.ConnectionID)
		b.items(ext.SourceUris)
		// Normalize can use the external schema as the table's own schema.
		if ext.Schema != nil && !sharesExternalSchema(m) {
			b.columns(ext.Schema.Fields, 1)
		}
	}
}

func (b *staticBudget) labels(m *TableMeta) {
	b.n += int64(len(m.Labels)) * 64
	if b.n > b.limit || m.Labels == nil {
		return
	}
	var labels map[string]string
	if b.compact {
		labels = make(map[string]string, len(m.Labels))
	}
	for k, v := range m.Labels {
		b.text(&k, &v)
		if b.n > b.limit {
			return
		}
		if b.compact {
			labels[k] = v
		}
	}
	if b.compact {
		m.Labels = labels
	}
}

func (b *staticBudget) items(items []string) {
	n := len(items)
	if b.compact {
		n = cap(items)
	}
	b.n += int64(n) * int64(unsafe.Sizeof(""))
	for i := range items {
		if b.n > b.limit {
			return
		}
		staticText(b, &items[i])
	}
}

func (b *staticBudget) columns(cols []ColumnMeta, depth int) {
	if len(cols) == 0 {
		return
	}
	if depth > maxStaticDepth {
		b.depthExceeded = true
		return
	}
	n := len(cols)
	if b.compact {
		n = cap(cols)
	}
	b.n += int64(n) * int64(unsafe.Sizeof(ColumnMeta{}))
	for i := range cols {
		if b.n > b.limit || b.depthExceeded {
			return
		}
		c := &cols[i]
		b.text(&c.Name, &c.Type, &c.Description, &c.Collation, &c.DefaultValueExpression, &c.RoundingMode)
		staticText(b, &c.Mode)
		if c.RangeElementType != nil {
			b.n += 16
			b.text(&c.RangeElementType.Type)
		}
		if c.PolicyTags != nil {
			b.n += 24
			b.items(c.PolicyTags.Names)
		}
		b.columns(c.Fields, depth+1)
	}
}
