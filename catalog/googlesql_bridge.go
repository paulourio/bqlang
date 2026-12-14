package catalog

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/wasm"
)

const maxStubArity = 16

// DefaultLSPLanguageOptions returns bqlang.DefaultLanguageOptions, which
// includes all BigQuery SQL, scripting, DDL/DML, Pipe, graph, JSON, array,
// math, date, RANGE, UUID, and encryption features.
//
// Important: googlesql.ParserOptions.SetLanguageOptions moves/consumes the
// passed *googlesql.LanguageOptions handle. Callers creating both ParserOptions
// and AnalyzerOptions must construct separate instances rather than sharing
// one pointer.
func DefaultLSPLanguageOptions() *googlesql.LanguageOptions {
	return bqlang.DefaultLanguageOptions()
}

// RegisterBigQuerySystemVariables registers BigQuery @@system variables on opts.
func RegisterBigQuerySystemVariables(opts *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) error {
	return wasm.RegisterBigQuerySystemVariables(opts, tf)
}

// AnalyzeType resolves a GoogleSQL type expression against the shared read-only
// BigQuery built-ins catalog. Using the built-ins catalog instead of a per-script
// MultiCatalog ensures the returned TypeNode never pins a script Catalog or
// ScriptOverlay in a reference cycle.
func AnalyzeType(typeSQL string, opts *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) (googlesql.Googlesql_TypeNode, error) {
	builtinsCat, err := getDefaultBuiltinsCatalog()
	if err != nil {
		return nil, err
	}

	return googlesql.AnalyzeType(typeSQL, opts, builtinsCat, tf)
}

// OverlayColumn defines a column for a script-scoped temporary table.
type OverlayColumn struct {
	Name string
	Type googlesql.Googlesql_TypeNode
}

type overlayTableEntry struct {
	ref     TableRef
	meta    *TableMeta
	version uint64
}

// ScriptOverlay holds script-scoped DECLARE variables and CREATE [TEMP] TABLE
// definitions accumulated across prior statements in a BigQuery script.
type ScriptOverlay struct {
	mu          sync.RWMutex
	tf          *googlesql.TypeFactory
	variables   map[string]*googlesql.SimpleConstant
	tables      map[string]overlayTableEntry
	routines    []ScriptRoutine
	nextVersion uint64
}

// NewScriptOverlay creates an empty ScriptOverlay bound to tf (or a new TypeFactory).
func NewScriptOverlay(tf *googlesql.TypeFactory) (*ScriptOverlay, error) {
	if tf == nil {
		var err error
		tf, err = googlesql.NewTypeFactory()
		if err != nil {
			return nil, fmt.Errorf("NewScriptOverlay: %w", err)
		}
	}

	return &ScriptOverlay{
		tf:        tf,
		variables: make(map[string]*googlesql.SimpleConstant),
		tables:    make(map[string]overlayTableEntry),
	}, nil
}

// AddVariable registers a script DECLARE variable with the given GoogleSQL type.
func (o *ScriptOverlay) AddVariable(name string, typeNode googlesql.Googlesql_TypeNode) error {
	if o == nil || name == "" || typeNode == nil {
		return errors.New("ScriptOverlay.AddVariable: invalid variable or type")
	}

	val, err := googlesql.NewValueNull(typeNode)
	if err != nil {
		return fmt.Errorf("ScriptOverlay.AddVariable value %q: %w", name, err)
	}

	constant, err := googlesql.NewSimpleConstantCreate([]string{name}, val)
	if err != nil {
		return fmt.Errorf("ScriptOverlay.AddVariable constant %q: %w", name, err)
	}

	o.mu.Lock()
	o.variables[strings.ToLower(name)] = constant
	o.mu.Unlock()

	return nil
}

// NewOverlayTableMeta constructs a TableMeta from resolved overlay columns.
func NewOverlayTableMeta(ref TableRef, cols []OverlayColumn, isTemp bool) *TableMeta {
	meta := &TableMeta{
		Ref:       ref,
		Type:      TableTypeTable,
		IsTemp:    isTemp,
		IsOverlay: true,
	}

	for _, col := range cols {
		meta.Schema = append(meta.Schema, googlesqlTypeToColumnMeta(col.Name, col.Type))
	}

	return meta
}

// AddTempTable registers a script-scoped CREATE [TEMP] TABLE using resolved OverlayColumns.
func (o *ScriptOverlay) AddTempTable(ref TableRef, cols []OverlayColumn) error {
	if o == nil || ref.Table == "" {
		return errors.New("ScriptOverlay.AddTempTable: empty table name")
	}

	meta := NewOverlayTableMeta(ref, cols, true)

	o.mu.Lock()
	o.nextVersion++
	o.tables[strings.ToLower(ref.FullName())] = overlayTableEntry{
		ref:     ref,
		meta:    meta,
		version: o.nextVersion,
	}
	o.mu.Unlock()

	return nil
}

func googlesqlTypeToColumnMeta(name string, t googlesql.Googlesql_TypeNode) ColumnMeta {
	col := ColumnMeta{Name: name, Type: "STRING", Mode: ModeNullable}
	if isTypedNil(t) {
		return col
	}

	if ok, err := t.IsArray(); err == nil && ok {
		if elem, elemErr := t.GetElementType(); elemErr == nil {
			inner := googlesqlTypeToColumnMeta(name, elem)
			inner.Mode = ModeRepeated

			return inner
		}
	}

	if ok, err := t.IsStruct(); err == nil && ok {
		return structToColumnMeta(name, t)
	}

	if ok, err := t.IsRange(); err == nil && ok {
		return rangeToColumnMeta(name, t)
	}

	if tnNode, ok := t.(interface {
		TypeName(googlesql.ProductMode) (string, error)
	}); ok {
		if tn, err := tnNode.TypeName(googlesql.ProductModeProductExternal); err == nil && tn != "" {
			col.Type = normalizeTypeName(tn)

			return col
		}
	}

	if dbg, err := t.DebugString(false); err == nil && dbg != "" {
		col.Type = normalizeTypeName(dbg)
	}

	return col
}

func structToColumnMeta(name string, t googlesql.Googlesql_TypeNode) ColumnMeta {
	col := ColumnMeta{Name: name, Type: "STRUCT", Mode: ModeNullable}
	st, err := t.AsStruct()
	if err != nil {
		return col
	}

	fields, err := st.Fields()
	if err != nil {
		return col
	}

	for _, f := range fields {
		col.Fields = append(col.Fields, googlesqlTypeToColumnMeta(f.Name, f.Type_))
	}

	return col
}

func rangeToColumnMeta(name string, t googlesql.Googlesql_TypeNode) ColumnMeta {
	col := ColumnMeta{Name: name, Type: "RANGE", Mode: ModeNullable}
	rt, err := t.AsRange()
	if err != nil {
		return col
	}

	elem, err := rt.ElementType()
	if err != nil {
		return col
	}

	elemMeta := googlesqlTypeToColumnMeta("", elem)
	col.RangeElementType = &RangeElementType{Type: elemMeta.Type}

	return col
}

// AddTableMeta registers a TableMeta in the script overlay.
func (o *ScriptOverlay) AddTableMeta(meta *TableMeta) error {
	if o == nil || meta == nil || meta.Ref.Table == "" {
		return errors.New("ScriptOverlay.AddTableMeta: invalid table metadata")
	}

	cp := meta.Clone()
	cp.Normalize(TableRef{})

	o.mu.Lock()
	o.nextVersion++
	key := cp.Ref.IdentityKey()
	if cp.IsTemp {
		key = cp.Ref.NormalizedKey()
	}
	o.tables[key] = overlayTableEntry{
		ref:     cp.Ref,
		meta:    cp,
		version: o.nextVersion,
	}
	o.mu.Unlock()

	return nil
}

func (o *ScriptOverlay) buildConstantsCatalog() (*googlesql.SimpleCatalog, error) {
	if o == nil {
		return nil, nil //nolint:nilnil // nil SimpleCatalog indicates no overlay constants to include
	}

	o.mu.RLock()
	if len(o.variables) == 0 {
		o.mu.RUnlock()

		return nil, nil //nolint:nilnil // nil SimpleCatalog indicates no overlay constants to include
	}

	vars := make([]*googlesql.SimpleConstant, 0, len(o.variables))
	for _, c := range o.variables {
		vars = append(vars, c)
	}
	tf := o.tf
	o.mu.RUnlock()

	cat, err := googlesql.NewSimpleCatalog("script_overlay", tf)
	if err != nil {
		return nil, fmt.Errorf("buildConstantsCatalog: %w", err)
	}

	for _, c := range vars {
		if err := cat.AddConstant(c); err != nil {
			return nil, fmt.Errorf("buildConstantsCatalog add constant: %w", err)
		}
	}

	return cat, nil
}

func isSessionOverlayParts(parts []string, defaultProj string) (name string, isThreePart, ok bool) {
	if len(parts) == 2 && strings.EqualFold(parts[0], "_SESSION") {
		return parts[1], false, true
	}

	if len(parts) == 3 && strings.EqualFold(parts[1], "_SESSION") && (defaultProj == "" || strings.EqualFold(parts[0], defaultProj)) {
		return parts[2], true, true
	}

	return "", false, false
}

func overlayTempAliasKeys(parts []string, defaultProj, defaultDS string) []string {
	if len(parts) == 1 {
		name := parts[0]

		return []string{
			strings.ToLower(name),
			"_session." + strings.ToLower(name),
			strings.ToLower(normalizeTableParts([]string{"_SESSION", name}, defaultProj, defaultDS).FullName()),
			strings.ToLower(normalizeTableParts([]string{name}, defaultProj, defaultDS).FullName()),
		}
	}

	if name, isThreePart, ok := isSessionOverlayParts(parts, defaultProj); ok {
		keys := []string{
			strings.ToLower(name),
			strings.ToLower(normalizeTableParts([]string{name}, defaultProj, defaultDS).FullName()),
		}
		if isThreePart {
			keys = append(keys, "_session."+strings.ToLower(name))
		}

		return keys
	}

	return nil
}

// RemoveTable deletes any script overlay table entry matching parts
// (including unqualified <-> _SESSION.<name> aliases) under defaultProj/defaultDS.
// Returns true if an entry was removed.
func (o *ScriptOverlay) RemoveTable(parts []string, defaultProj, defaultDS string) bool {
	if o == nil || len(parts) == 0 {
		return false
	}

	normParts := normalizePathParts(parts)
	if len(normParts) == 0 || len(normParts) > 3 {
		return false
	}

	rawRef := normalizeTableParts(normParts, "", "")
	normRef := normalizeTableParts(normParts, defaultProj, defaultDS)
	rawKey, normKey := rawRef.IdentityKey(), normRef.IdentityKey()
	if _, _, session := isSessionOverlayParts(normParts, defaultProj); session {
		rawKey, normKey = rawRef.NormalizedKey(), normRef.NormalizedKey()
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	if len(o.tables) == 0 {
		return false
	}

	removed := o.removeMatchingTableLocked(normParts, rawKey, normKey, defaultProj, defaultDS)
	if removed {
		o.nextVersion++
	}

	return removed
}

func (o *ScriptOverlay) removeMatchingTableLocked(parts []string, rawKey, normKey, defaultProj, defaultDS string) bool {
	removed := false
	for _, k := range overlayTempAliasKeys(parts, defaultProj, defaultDS) {
		if entry, ok := o.tables[k]; ok && entry.meta != nil && entry.meta.IsTemp {
			delete(o.tables, k)
			removed = true
		}
	}

	if len(parts) == 1 && removed {
		return true
	}

	_, _, isSession := isSessionOverlayParts(parts, defaultProj)
	isQualifiedPermanent := len(parts) >= 2 && !isSession

	for _, k := range []string{rawKey, normKey} {
		entry, ok := o.tables[k]
		if !ok {
			continue
		}
		if isQualifiedPermanent && entry.meta != nil && entry.meta.IsTemp {
			continue
		}
		delete(o.tables, k)
		removed = true
	}

	return removed
}

func appendLowerKeyPart(dst []byte, s string) []byte {
	start := len(dst)
	for i := range len(s) {
		c := s[i]
		if c >= 0x80 {
			return append(dst[:start], strings.ToLower(s)...)
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}

	return dst
}

func appendLowerJoinDot(dst []byte, parts []string) []byte {
	for i, p := range parts {
		if i > 0 {
			dst = append(dst, '.')
		}
		dst = appendLowerKeyPart(dst, p)
	}

	return dst
}

func appendLowerTableRefKey(dst []byte, ref TableRef) []byte {
	switch {
	case ref.Project != "" && ref.Dataset != "" && ref.Table != "":
		dst = appendLowerKeyPart(dst, ref.Project)
		dst = append(dst, '.')
		dst = appendLowerKeyPart(dst, ref.Dataset)
		dst = append(dst, '.')

		return appendLowerKeyPart(dst, ref.Table)
	case ref.Dataset != "" && ref.Table != "":
		dst = appendLowerKeyPart(dst, ref.Dataset)
		dst = append(dst, '.')

		return appendLowerKeyPart(dst, ref.Table)
	case ref.Project != "" && ref.Dataset != "":
		dst = appendLowerKeyPart(dst, ref.Project)
		dst = append(dst, '.')

		return appendLowerKeyPart(dst, ref.Dataset)
	default:
		return appendLowerKeyPart(dst, ref.Table)
	}
}

func (o *ScriptOverlay) lookupTempKeyLocked(key []byte) (overlayTableEntry, bool) {
	if entry, ok := o.tables[string(key)]; ok && entry.meta != nil && entry.meta.IsTemp {
		return entry, true
	}

	return overlayTableEntry{}, false
}

func (o *ScriptOverlay) lookupTempAliasLocked(stackBuf *[256]byte, parts []string, defaultProj, defaultDS string) (overlayTableEntry, bool) {
	if len(parts) == 1 {
		name := parts[0]
		if entry, ok := o.lookupTempKeyLocked(appendLowerKeyPart(append(stackBuf[:0], "_session."...), name)); ok {
			return entry, true
		}
		if entry, ok := o.lookupTempKeyLocked(appendLowerTableRefKey(stackBuf[:0], TableRef{Project: defaultProj, Dataset: "_SESSION", Table: name})); ok {
			return entry, true
		}

		return o.lookupTempKeyLocked(appendLowerTableRefKey(stackBuf[:0], TableRef{Project: defaultProj, Dataset: defaultDS, Table: name}))
	}

	name, isThreePart, ok := isSessionOverlayParts(parts, defaultProj)
	if !ok {
		return overlayTableEntry{}, false
	}

	if entry, found := o.lookupTempKeyLocked(appendLowerKeyPart(stackBuf[:0], name)); found {
		return entry, true
	}
	if entry, found := o.lookupTempKeyLocked(appendLowerTableRefKey(stackBuf[:0], TableRef{Project: defaultProj, Dataset: defaultDS, Table: name})); found {
		return entry, true
	}
	if isThreePart {
		return o.lookupTempKeyLocked(appendLowerKeyPart(append(stackBuf[:0], "_session."...), name))
	}

	return overlayTableEntry{}, false
}

func (o *ScriptOverlay) lookup(parts []string, defaultProj, defaultDS string) (overlayTableEntry, bool) {
	if o == nil || len(parts) == 0 {
		return overlayTableEntry{}, false
	}

	o.mu.RLock()
	defer o.mu.RUnlock()

	if len(o.tables) == 0 {
		return overlayTableEntry{}, false
	}

	var stackBuf [256]byte
	if entry, ok := o.lookupTempKeyLocked(appendLowerJoinDot(stackBuf[:0], parts)); ok {
		return entry, true
	}
	raw := normalizeTableParts(parts, "", "")
	raw.Project = strings.ToLower(raw.Project)
	if entry, ok := o.tables[string(appendFullName(stackBuf[:0], raw, false))]; ok {
		return entry, true
	}

	if entry, ok := o.lookupTempAliasLocked(&stackBuf, parts, defaultProj, defaultDS); ok {
		return entry, true
	}

	ref := normalizeTableParts(parts, defaultProj, defaultDS)
	if entry, ok := o.lookupTempKeyLocked(appendLowerTableRefKey(stackBuf[:0], ref)); ok {
		return entry, true
	}
	ref.Project = strings.ToLower(ref.Project)
	if entry, ok := o.tables[string(appendFullName(stackBuf[:0], ref, false))]; ok {
		return entry, true
	}

	return overlayTableEntry{}, false
}

var (
	defaultBuiltinsMu  sync.Mutex
	defaultBuiltinsCat *googlesql.SimpleCatalog
	sharedBQFuncSet    = sync.OnceValue(buildBigQueryFuncSet)
)

func getDefaultBuiltinsCatalog() (*googlesql.SimpleCatalog, error) {
	defaultBuiltinsMu.Lock()
	defer defaultBuiltinsMu.Unlock()

	if defaultBuiltinsCat != nil {
		return defaultBuiltinsCat, nil
	}

	cat, err := googlesql.NewSimpleCatalog("bigquery_builtins", nil)
	if err != nil {
		return nil, fmt.Errorf("NewCatalogForAnalysis builtins catalog: %w", err)
	}

	if addErr := cat.AddBuiltinFunctionsAndTypes(&googlesql.BuiltinFunctionOptions{
		LanguageOptions: DefaultLSPLanguageOptions(),
	}); addErr != nil {
		return nil, fmt.Errorf("NewCatalogForAnalysis AddBuiltinFunctionsAndTypes: %w", addErr)
	}

	defaultBuiltinsCat = cat

	return defaultBuiltinsCat, nil
}

// Catalog wraps a GoogleSQL MultiCatalog backed by Store, built-in BigQuery
// functions, script overlays, and CatalogCallback table/function resolution.
//
// Concurrency hazard: go-googlesql acquires an internal WASM Module.mu lock
// during AnalyzeStatement / AnalyzeStatementFromParserAST and re-enters
// CatalogCallback on the calling goroutine. Callers MUST serialize analysis
// calls (including concurrent use of Catalog / GoogleSQLCatalog across
// goroutines) on a shared WASM runtime using an external mutex or dedicated
// analysis worker. Additionally, Store.OnUpdate / WithOnUpdate callbacks run on
// Store worker goroutines and MUST NOT call Store.Close synchronously.
type Catalog struct {
	state    *catalogState
	multi    *googlesql.MultiCatalog
	keepCats []googlesql.CatalogNode
}

type cachedOverlayTable struct {
	tbl     *googlesql.SimpleTable
	meta    *TableMeta
	version uint64
}

// catalogState holds callback-accessible state separately from Catalog.multi and
// Catalog.keepCats so go-googlesql's global callback table (which pins
// catalogCallbackAdapter until cbCat's finalizer runs UnregisterCallback) never
// forms a strong reference cycle back to cbCat or multi.
type catalogState struct {
	store   *Store
	tf      *googlesql.TypeFactory
	overlay *ScriptOverlay

	nextID atomic.Int64
	// approx records the approximated table-valued functions and script
	// functions handed out; see IsApproximationError.
	approx approximations

	mu               sync.Mutex
	tablesByFullName map[string]*TableMeta
	tablesByLower    map[string]*TableMeta
	tablesByID       map[int64]*TableMeta
	builtTables      map[string]*googlesql.SimpleTable
	builtOverlay     map[string]cachedOverlayTable
	keepTables       []*googlesql.SimpleTable
	keepCols         []*googlesql.SimpleColumn
	keepFuncs        []*googlesql.Function
	keepTVFs         []any
	keepProcs        []*googlesql.Procedure
	keepModels       []*googlesql.SimpleModel
	keepConnections  []*googlesql.SimpleConnection
	keepSequences    []*googlesql.SimpleSequence
	unresolved       map[string]TableRef
	// tvfInputs holds the TABLE argument columns of the statement being
	// analyzed; see Catalog.SetTVFInputs.
	tvfInputs map[string][]ColumnMeta
	// tvfOutputs holds the output schemas of the script table
	// functions the statement calls; see Catalog.SetTVFOutputs.
	tvfOutputs map[string][]ColumnMeta
	// callArgs is the argument count of the CALL being analyzed, or -1;
	// see Catalog.SetCallArguments.
	callArgs int
	pending  map[string]TableRef
	// missLog lists the keys of unresolved and pending in the order they
	// were first recorded, so MissedRefs reads only the misses since a
	// mark. Entries are never removed, so neither are log entries.
	missLog missLog
	// suggested lists, in call order, the lower-case targets of every table
	// suggestion asked for; see Catalog.SuggestTargets. A catalog serves
	// one script pass, so the list grows only with the lookups of a pass.
	suggested []string
	bqFuncs   map[string]struct{}
}

// keyLog records first-seen keys in insertion order with a lower-case index
// for MissedRefs' referenced names.
//
// The index holds positions, not keys: lowerLast maps a lower-case full name
// to the position in keys of its newest entry, and lowerPrev[i] is the
// position of the previous entry with the same lower-case name, or -1. A slice
// of keys per name made one small object per miss, which the garbage
// collector marks on every cycle while the catalog lives; at 3,000 misses
// that made each editor keystroke about 4% slower.
type keyLog struct {
	keys      []string
	lowerLast map[string]int
	lowerPrev []int
}

func (l *keyLog) add(key string) {
	if l.lowerLast == nil {
		l.lowerLast = make(map[string]int)
	}

	lower := strings.ToLower(key)
	prev, ok := l.lowerLast[lower]
	if !ok {
		prev = -1
	}

	l.lowerLast[lower] = len(l.keys)
	l.keys = append(l.keys, key)
	l.lowerPrev = append(l.lowerPrev, prev)
}

func (l *keyLog) missedKeys(mark int, set map[string]TableRef, referenced map[string]struct{}) []string {
	since := l.keys[min(mark, len(l.keys)):]
	keys := make(map[string]struct{}, len(since))
	for _, k := range since {
		keys[k] = struct{}{}
	}

	for lower := range referenced {
		i, ok := l.lowerLast[lower]
		for ; ok && i >= 0; i = l.lowerPrev[i] {
			k := l.keys[i]
			if _, in := set[k]; in {
				keys[k] = struct{}{}
			}
		}
	}

	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}

// missLog records first unresolved and pending refs in order, each with its
// own lower-case index so MissedRefs recovers both unresolved and pending-only
// refs recorded before a mark.
type missLog struct {
	unresolved keyLog
	pending    keyLog
}

// NewCatalogForAnalysis builds a GoogleSQL catalog layer combining optional
// ScriptOverlay, BigQuery built-ins, and Store-backed CatalogCallback.
//
// When lang is nil, a shared read-only built-ins catalog configured with
// DefaultLSPLanguageOptions is reused to avoid re-allocating BigQuery built-ins
// in WASM memory on every analysis pass.
func NewCatalogForAnalysis(store *Store, lang *googlesql.LanguageOptions, overlay *ScriptOverlay) (*Catalog, error) {
	if store == nil {
		return nil, errors.New("NewCatalogForAnalysis: nil store")
	}

	var tf *googlesql.TypeFactory
	if overlay != nil && overlay.tf != nil {
		tf = overlay.tf
	} else {
		var err error
		tf, err = googlesql.NewTypeFactory()
		if err != nil {
			return nil, fmt.Errorf("NewCatalogForAnalysis TypeFactory: %w", err)
		}
	}

	state := &catalogState{
		store:            store,
		tf:               tf,
		overlay:          overlay,
		tablesByFullName: make(map[string]*TableMeta),
		tablesByLower:    make(map[string]*TableMeta),
		tablesByID:       make(map[int64]*TableMeta),
		builtTables:      make(map[string]*googlesql.SimpleTable),
		builtOverlay:     make(map[string]cachedOverlayTable),
		unresolved:       make(map[string]TableRef),
		pending:          make(map[string]TableRef),
		bqFuncs:          sharedBQFuncSet(),
		callArgs:         -1,
	}

	c := &Catalog{state: state}

	var layers []googlesql.CatalogNode

	if overlayCat, err := overlay.buildConstantsCatalog(); err != nil {
		return nil, err
	} else if overlayCat != nil {
		layers = append(layers, overlayCat)
		c.keepCats = append(c.keepCats, overlayCat)
	}

	builtinsCat, err := resolveBuiltinsCatalog(lang, tf)
	if err != nil {
		return nil, err
	}

	layers = append(layers, builtinsCat)
	c.keepCats = append(c.keepCats, builtinsCat)

	cbCat, err := googlesql.NewCatalogFromImpl(&catalogCallbackAdapter{state: state})
	if err != nil {
		return nil, fmt.Errorf("NewCatalogForAnalysis callback catalog: %w", err)
	}

	layers = append(layers, cbCat)
	c.keepCats = append(c.keepCats, cbCat)

	multi, err := googlesql.NewMultiCatalogCreate("bqpls_root", layers)
	if err != nil {
		return nil, fmt.Errorf("NewCatalogForAnalysis MultiCatalog: %w", err)
	}

	c.multi = multi

	return c, nil
}

func resolveBuiltinsCatalog(lang *googlesql.LanguageOptions, tf *googlesql.TypeFactory) (*googlesql.SimpleCatalog, error) {
	if lang == nil {
		return getDefaultBuiltinsCatalog()
	}

	builtinsCat, err := googlesql.NewSimpleCatalog("bigquery_builtins", tf)
	if err != nil {
		return nil, fmt.Errorf("NewCatalogForAnalysis builtins catalog: %w", err)
	}

	if addErr := builtinsCat.AddBuiltinFunctionsAndTypes(&googlesql.BuiltinFunctionOptions{
		LanguageOptions: lang,
	}); addErr != nil {
		return nil, fmt.Errorf("NewCatalogForAnalysis AddBuiltinFunctionsAndTypes: %w", addErr)
	}

	return builtinsCat, nil
}

// GoogleSQLCatalog returns the root CatalogNode for AnalyzerOptions / AnalyzeStatement.
func (c *Catalog) GoogleSQLCatalog() googlesql.CatalogNode {
	return c.multi
}

// TypeFactory returns the Catalog's TypeFactory.
func (c *Catalog) TypeFactory() *googlesql.TypeFactory {
	return c.state.tf
}

// LookupTable resolves a GoogleSQL TableNode (including fresh wrappers from
// ResolvedTableScan.Table()) back to its canonical *TableMeta.
func (c *Catalog) LookupTable(node googlesql.TableNode) (*TableMeta, bool) {
	if c == nil || c.state == nil || isTypedNil(node) {
		return nil, false
	}

	st := c.state
	st.mu.Lock()
	defer st.mu.Unlock()

	if id, err := node.GetSerializationId(); err == nil && id > 0 {
		if meta, ok := st.tablesByID[id]; ok {
			return meta, true
		}
	}

	if fullName, err := node.FullName(); err == nil && fullName != "" {
		if meta, ok := st.tablesByFullName[fullName]; ok {
			return meta, true
		}

		if meta, ok := foldkey.Lower(st.tablesByLower, fullName); ok {
			return meta, true
		}
	}

	return nil, false
}

// UnresolvedRefs returns a sorted slice of TableRefs that missed during FindTable.
func (c *Catalog) UnresolvedRefs() []TableRef {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	return sortedRefsFromMap(c.state.unresolved)
}

// MissedRefs returns the table refs that one statement's analysis missed,
// for an analysis that started at mark: the refs first missed since mark,
// and earlier misses whose lower-case full names are in referenced, the
// tables the statement names. Pending refs are those among them whose fetch
// is still in flight. Both lists are sorted like UnresolvedRefs. The cost
// is in the refs returned, not in all the misses of the script.
func (c *Catalog) MissedRefs(mark AnalysisMark, referenced map[string]struct{}) (unresolved, pending []TableRef) {
	if c == nil || c.state == nil {
		return nil, nil
	}

	st := c.state

	st.mu.Lock()
	unresolvedKeys := st.missLog.unresolved.missedKeys(mark.unresolved, st.unresolved, referenced)
	pendingKeys := st.missLog.pending.missedKeys(mark.pending, st.pending, referenced)
	unresolved = refsForKeys(unresolvedKeys, st.unresolved)
	pendingAll := refsForKeys(pendingKeys, st.pending)
	st.mu.Unlock()

	for _, ref := range pendingAll {
		if st.store.IsAnyPending(ref) {
			pending = append(pending, ref)
		}
	}

	return unresolved, pending
}

func refsForKeys(keys []string, set map[string]TableRef) []TableRef {
	if len(keys) == 0 {
		return nil
	}

	out := make([]TableRef, len(keys))
	for i, k := range keys {
		out[i] = set[k]
	}

	return out
}

// PendingRefs returns a sorted slice of TableRefs that missed during FindTable
// and are currently being fetched asynchronously by Store.
func (c *Catalog) PendingRefs() []TableRef {
	c.state.mu.Lock()
	refs := sortedRefsFromMap(c.state.pending)
	c.state.mu.Unlock()

	out := make([]TableRef, 0, len(refs))
	for _, ref := range refs {
		if c.state.store.IsAnyPending(ref) {
			out = append(out, ref)
		}
	}

	return out
}

// HasPendingTables reports whether any missed table, model, or routine from
// analysis is currently pending an asynchronous fetch.
func (c *Catalog) HasPendingTables() bool {
	c.state.mu.Lock()
	refs := sortedRefsFromMap(c.state.pending)
	c.state.mu.Unlock()

	return slices.ContainsFunc(refs, c.state.store.IsAnyPending)
}

// sortedRefsFromMap returns the refs of m ordered by full name. Every key of
// m is its ref's FullName (see recordMiss), so sorting the keys gives that
// order without rebuilding names per comparison, and keys cannot tie.
func sortedRefsFromMap(m map[string]TableRef) []TableRef {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}

	slices.Sort(keys)
	out := make([]TableRef, len(keys))
	for i, key := range keys {
		out[i] = m[key]
	}

	return out
}

type catalogCallbackAdapter struct {
	googlesql.CatalogCallbackDefaults
	state *catalogState
}

func (a *catalogCallbackAdapter) FullName() (string, error) {
	return "bqpls_catalog", nil
}

func (a *catalogCallbackAdapter) FindTable(path []string, _ *googlesql.FindOptions) (googlesql.TableNode, error) {
	return a.state.findTable(path)
}

func (a *catalogCallbackAdapter) SuggestTable(mistypedPath []string) (string, error) {
	return a.state.suggestTable(normalizePathParts(mistypedPath)), nil
}

func (a *catalogCallbackAdapter) FindFunction(path []string, _ *googlesql.FindOptions) (*googlesql.Function, error) {
	return a.state.findFunction(path)
}

func (a *catalogCallbackAdapter) FindTableValuedFunction(
	path []string,
	_ *googlesql.FindOptions,
) (*googlesql.TableValuedFunction, error) {
	return a.state.findTVF(path)
}

func (a *catalogCallbackAdapter) FindModel(path []string, _ *googlesql.FindOptions) (googlesql.ModelNode, error) {
	return a.state.findModel(path)
}

func (a *catalogCallbackAdapter) FindType(
	path []string,
	_ *googlesql.FindOptions,
) (googlesql.Googlesql_TypeNode, error) {
	return nil, fmt.Errorf("type not found: %s", strings.Join(path, "."))
}

func (a *catalogCallbackAdapter) FindProcedure(
	path []string,
	_ *googlesql.FindOptions,
) (*googlesql.Procedure, error) {
	return a.state.findProcedure(path)
}

func (a *catalogCallbackAdapter) FindPropertyGraph2(
	path []string,
	_ *googlesql.FindOptions,
) (googlesql.PropertyGraphNode, error) {
	return nil, fmt.Errorf("property graph not found: %s", strings.Join(path, "."))
}

func (a *catalogCallbackAdapter) FindConnection(
	path []string,
	_ *googlesql.FindOptions,
) (googlesql.ConnectionNode, error) {
	return a.state.findConnection(path)
}

func (a *catalogCallbackAdapter) FindSequence(
	path []string,
	_ *googlesql.FindOptions,
) (googlesql.SequenceNode, error) {
	return a.state.findSequence(path)
}

func (c *catalogState) findConnection(path []string) (googlesql.ConnectionNode, error) {
	if len(path) == 0 {
		return nil, errors.New("connection not found: empty name")
	}

	name := strings.Join(path, ".")
	conn, err := googlesql.NewSimpleConnection(name)
	if err != nil {
		return nil, fmt.Errorf("NewSimpleConnection %q: %w", name, err)
	}

	c.mu.Lock()
	c.keepConnections = append(c.keepConnections, conn)
	c.mu.Unlock()

	return conn, nil
}

func (c *catalogState) findSequence(path []string) (googlesql.SequenceNode, error) {
	if len(path) == 0 {
		return nil, errors.New("sequence not found: empty name")
	}

	name := strings.Join(path, ".")
	seq, err := googlesql.NewSimpleSequence(name)
	if err != nil {
		return nil, fmt.Errorf("NewSimpleSequence %q: %w", name, err)
	}

	c.mu.Lock()
	c.keepSequences = append(c.keepSequences, seq)
	c.mu.Unlock()

	return seq, nil
}

func (c *catalogState) findTable(path []string) (googlesql.TableNode, error) {
	parts := normalizePathParts(path)
	if len(parts) == 0 || len(parts) > 3 {
		if ref, ok := infoSchemaTableRef(path, c.store.DefaultProject(), c.store.DefaultDataset()); ok {
			c.recordMiss(ref)
		}

		return nil, fmt.Errorf("table not found: %s", strings.Join(path, "."))
	}

	if entry, ok := c.overlay.lookup(parts, c.store.DefaultProject(), c.store.DefaultDataset()); ok {
		return c.materializeOverlayTable(entry)
	}

	ref := normalizeTableParts(parts, c.store.DefaultProject(), c.store.DefaultDataset())
	if strings.HasSuffix(ref.Table, "*") {
		return c.findWildcardTable(ref, parts)
	}

	key := ref.FullName()

	c.mu.Lock()
	if tbl, ok := c.builtTables[key]; ok {
		c.mu.Unlock()

		return tbl, nil
	}
	c.mu.Unlock()

	meta, ok := c.store.BorrowTable(ref)
	if !ok {
		c.recordMiss(ref)

		return nil, c.tableNotFoundError(parts)
	}

	return c.buildAndCacheSimpleTable(meta, key, false)
}

func (c *catalogState) findWildcardTable(ref TableRef, parts []string) (googlesql.TableNode, error) {
	prefix := strings.TrimSuffix(ref.Table, "*")
	cacheKey := "wildcard:" + ref.FullName()

	c.mu.Lock()
	if tbl, ok := c.builtTables[cacheKey]; ok {
		c.mu.Unlock()

		return tbl, nil
	}
	c.mu.Unlock()

	meta, ok := c.store.MatchWildcardTable(ref.Project, ref.Dataset, prefix)
	if !ok {
		c.recordMiss(ref)

		return nil, c.tableNotFoundError(parts)
	}

	cp := meta.Clone()
	cp.Ref = ref

	return c.buildAndCacheSimpleTable(cp, cacheKey, true)
}

// suggestTable returns the store's suggestion for parts and logs its
// target, so the analysis that asked can tell which catalog changes may
// change the answer.
func (c *catalogState) suggestTable(parts []string) string {
	if len(parts) == 0 {
		return ""
	}

	c.mu.Lock()
	c.suggested = append(c.suggested, suggestTarget(parts))
	c.mu.Unlock()

	return c.store.SuggestTableName(parts)
}

func (c *catalogState) tableNotFoundError(parts []string) error {
	name := strings.Join(parts, ".")
	if suggestion := c.suggestTable(parts); suggestion != "" {
		return fmt.Errorf("table not found: %s; did you mean %s?", name, suggestion)
	}

	return fmt.Errorf("table not found: %s", name)
}

func (c *catalogState) recordMiss(ref TableRef) {
	key := ref.FullName()
	isPending := c.store.IsAnyPending(ref)

	c.mu.Lock()
	if _, seen := c.unresolved[key]; !seen {
		c.missLog.unresolved.add(key)
	}

	c.unresolved[key] = ref

	if isPending {
		if _, seen := c.pending[key]; !seen {
			c.missLog.pending.add(key)
		}

		c.pending[key] = ref
	}
	c.mu.Unlock()
}

// recordPending records ref as pending an asynchronous fetch without adding it
// to c.unresolved. Used for stubbed lookups (such as in-flight stored procedure
// or ML model fetches) so pending state is visible to MissedRefs/PendingRefs
// without suppressing unrelated argument-expression diagnostics.
func (c *catalogState) recordPending(ref TableRef) {
	key := ref.FullName()

	c.mu.Lock()
	if _, seen := c.pending[key]; !seen {
		c.missLog.pending.add(key)
	}
	c.pending[key] = ref
	c.mu.Unlock()
}

func (c *catalogState) materializeOverlayTable(entry overlayTableEntry) (googlesql.TableNode, error) {
	key := strings.ToLower(entry.ref.FullName())

	c.mu.Lock()
	if cached, ok := c.builtOverlay[key]; ok && cached.meta == entry.meta && cached.version == entry.version {
		c.mu.Unlock()

		return cached.tbl, nil
	}
	c.mu.Unlock()

	tbl, cols, id, fullName, err := c.buildSimpleTable(entry.meta, false)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if cached, ok := c.builtOverlay[key]; ok && cached.meta == entry.meta && cached.version == entry.version {
		return cached.tbl, nil
	}

	if cached, ok := c.builtOverlay[key]; !ok || entry.version >= cached.version {
		c.builtOverlay[key] = cachedOverlayTable{
			tbl:     tbl,
			meta:    entry.meta,
			version: entry.version,
		}
	}

	c.keepTables = append(c.keepTables, tbl)
	c.keepCols = append(c.keepCols, cols...)

	if entry.meta != nil {
		c.tablesByID[id] = entry.meta
		c.tablesByFullName[fullName] = entry.meta
		c.tablesByLower[strings.ToLower(fullName)] = entry.meta
	}

	return tbl, nil
}

func (c *catalogState) buildSimpleTable(
	meta *TableMeta,
	isWildcard bool,
) (tbl *googlesql.SimpleTable, cols []*googlesql.SimpleColumn, id int64, fullName string, err error) {
	id = c.nextID.Add(1)
	fullName = meta.Ref.FullName()
	shortName := meta.Ref.Table
	if shortName == "" {
		shortName = fullName
	}

	tbl, err = googlesql.NewSimpleTable(shortName, id)
	if err != nil {
		return nil, nil, 0, "", fmt.Errorf("NewSimpleTable %q: %w", fullName, err)
	}

	if nameErr := tbl.SetFullName(fullName); nameErr != nil {
		return nil, nil, 0, "", fmt.Errorf("SetFullName %q: %w", fullName, nameErr)
	}

	cols, err = c.populateTableColumns(tbl, fullName, meta, isWildcard)
	if err != nil {
		return nil, nil, 0, "", err
	}

	return tbl, cols, id, fullName, nil
}

func (c *catalogState) buildAndCacheSimpleTable(
	meta *TableMeta,
	cacheKey string,
	isWildcard bool,
) (*googlesql.SimpleTable, error) {
	tbl, cols, id, fullName, err := c.buildSimpleTable(meta, isWildcard)
	if err != nil {
		return nil, err
	}

	c.registerBuiltTable(cacheKey, id, fullName, meta, tbl, cols)

	return tbl, nil
}

func (c *catalogState) populateTableColumns(
	tbl *googlesql.SimpleTable,
	fullName string,
	meta *TableMeta,
	isWildcard bool,
) ([]*googlesql.SimpleColumn, error) {
	cols := make([]*googlesql.SimpleColumn, 0, len(meta.Schema)+3)

	for i := range meta.Schema {
		colMeta := meta.Schema[i]
		colType, err := c.columnTypeToGoogleSQL(colMeta)
		if err != nil {
			return nil, fmt.Errorf("column %s.%s: %w", fullName, colMeta.Name, err)
		}

		sc, err := googlesql.NewSimpleColumn(fullName, colMeta.Name, colType, false, true)
		if err != nil {
			return nil, fmt.Errorf("NewSimpleColumn %s.%s: %w", fullName, colMeta.Name, err)
		}

		if err := tbl.AddColumn2(sc, false); err != nil {
			return nil, fmt.Errorf("AddColumn2 %s.%s: %w", fullName, colMeta.Name, err)
		}

		cols = append(cols, sc)
	}

	pseudoCols, err := c.buildPseudoColumns(tbl, fullName, meta, isWildcard)
	if err != nil {
		return nil, err
	}

	cols = append(cols, pseudoCols...)

	return cols, nil
}

func (c *catalogState) buildPseudoColumns(
	tbl *googlesql.SimpleTable,
	fullName string,
	meta *TableMeta,
	isWildcard bool,
) ([]*googlesql.SimpleColumn, error) {
	var cols []*googlesql.SimpleColumn

	if meta.IsIngestionTimePartitioned() {
		ingestionCols, err := c.addIngestionPseudoCols(tbl, fullName, meta)
		if err != nil {
			return nil, err
		}

		cols = append(cols, ingestionCols...)
	}

	if isWildcard {
		sc, err := c.addWildcardPseudoCol(tbl, fullName, meta)
		if err != nil {
			return nil, err
		}

		if sc != nil {
			cols = append(cols, sc)
		}
	}

	if meta.Type == TableTypeExternal {
		sc, err := c.addExternalFileNamePseudoCol(tbl, fullName, meta)
		if err != nil {
			return nil, err
		}

		if sc != nil {
			cols = append(cols, sc)
		}
	}

	return cols, nil
}

func (c *catalogState) addIngestionPseudoCols(
	tbl *googlesql.SimpleTable,
	fullName string,
	meta *TableMeta,
) ([]*googlesql.SimpleColumn, error) {
	var cols []*googlesql.SimpleColumn

	if _, exists := meta.FindColumn("_PARTITIONTIME"); !exists {
		tsType, err := c.tf.GetTimestamp()
		if err != nil {
			return nil, fmt.Errorf("pseudo _PARTITIONTIME type: %w", err)
		}

		sc, err := addPseudoCol(tbl, fullName, "_PARTITIONTIME", tsType)
		if err != nil {
			return nil, err
		}

		cols = append(cols, sc)
	}

	if _, exists := meta.FindColumn("_PARTITIONDATE"); !exists {
		dateType, err := c.tf.GetDate()
		if err != nil {
			return nil, fmt.Errorf("pseudo _PARTITIONDATE type: %w", err)
		}

		sc, err := addPseudoCol(tbl, fullName, "_PARTITIONDATE", dateType)
		if err != nil {
			return nil, err
		}

		cols = append(cols, sc)
	}

	return cols, nil
}

func (c *catalogState) addWildcardPseudoCol(
	tbl *googlesql.SimpleTable,
	fullName string,
	meta *TableMeta,
) (*googlesql.SimpleColumn, error) {
	if _, exists := meta.FindColumn("_TABLE_SUFFIX"); exists {
		return nil, nil //nolint:nilnil // nil SimpleColumn indicates _TABLE_SUFFIX already exists
	}

	strType, err := c.tf.GetString()
	if err != nil {
		return nil, fmt.Errorf("pseudo _TABLE_SUFFIX type: %w", err)
	}

	return addPseudoCol(tbl, fullName, "_TABLE_SUFFIX", strType)
}

func (c *catalogState) addExternalFileNamePseudoCol(
	tbl *googlesql.SimpleTable,
	fullName string,
	meta *TableMeta,
) (*googlesql.SimpleColumn, error) {
	if _, exists := meta.FindColumn("_FILE_NAME"); exists {
		return nil, nil //nolint:nilnil // nil SimpleColumn indicates _FILE_NAME already exists
	}

	strType, err := c.tf.GetString()
	if err != nil {
		return nil, fmt.Errorf("pseudo _FILE_NAME type: %w", err)
	}

	return addPseudoCol(tbl, fullName, "_FILE_NAME", strType)
}

func addPseudoCol(
	tbl *googlesql.SimpleTable,
	fullName, name string,
	typ googlesql.Googlesql_TypeNode,
) (*googlesql.SimpleColumn, error) {
	sc, err := googlesql.NewSimpleColumn(fullName, name, typ, true, false)
	if err != nil {
		return nil, fmt.Errorf("NewSimpleColumn %s.%s: %w", fullName, name, err)
	}

	if err := tbl.AddColumn2(sc, false); err != nil {
		return nil, fmt.Errorf("AddColumn2 %s.%s: %w", fullName, name, err)
	}

	return sc, nil
}

func (c *catalogState) registerBuiltTable(
	cacheKey string,
	id int64,
	fullName string,
	meta *TableMeta,
	tbl *googlesql.SimpleTable,
	cols []*googlesql.SimpleColumn,
) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if cacheKey != "" {
		c.builtTables[cacheKey] = tbl
	}
	c.keepTables = append(c.keepTables, tbl)
	c.keepCols = append(c.keepCols, cols...)

	if meta != nil {
		c.tablesByID[id] = meta
		c.tablesByFullName[fullName] = meta
		c.tablesByLower[strings.ToLower(fullName)] = meta
	}
}

func (c *catalogState) columnTypeToGoogleSQL(col ColumnMeta) (googlesql.Googlesql_TypeNode, error) {
	base, err := c.baseColumnTypeToGoogleSQL(col)
	if err != nil {
		return nil, err
	}

	if col.EffectiveMode() == ModeRepeated {
		arrType, err := c.tf.MakeArrayType2(base)
		if err != nil {
			return nil, fmt.Errorf("MakeArrayType2 %q: %w", col.Name, err)
		}

		return arrType, nil
	}

	return base, nil
}

func (c *catalogState) baseColumnTypeToGoogleSQL(col ColumnMeta) (googlesql.Googlesql_TypeNode, error) {
	typ := normalizeTypeName(col.Type)

	switch typ {
	case "STRUCT":
		fields := make([]*googlesql.StructField, 0, len(col.Fields))
		for i := range col.Fields {
			ft, err := c.columnTypeToGoogleSQL(col.Fields[i])
			if err != nil {
				return nil, err
			}

			fields = append(fields, &googlesql.StructField{
				Name:  col.Fields[i].Name,
				Type_: ft,
			})
		}

		return c.tf.MakeStructType2(fields)
	case "RANGE":
		elemName := "DATE"
		if col.RangeElementType != nil && col.RangeElementType.Type != "" {
			elemName = normalizeTypeName(col.RangeElementType.Type)
		}

		elemType, err := c.scalarTypeToGoogleSQL(elemName)
		if err != nil {
			return nil, fmt.Errorf("RANGE element %q: %w", elemName, err)
		}

		return c.tf.MakeRangeType3(elemType)
	default:
		return c.scalarTypeToGoogleSQL(typ)
	}
}

func (c *catalogState) scalarTypeToGoogleSQL(typ string) (googlesql.Googlesql_TypeNode, error) {
	switch typ {
	case "INT64":
		return c.tf.GetInt64()
	case "STRING":
		return c.tf.GetString()
	case "BYTES":
		return c.tf.GetBytes()
	case "FLOAT64", "FLOAT", "DOUBLE":
		return c.tf.GetDouble()
	case "NUMERIC":
		return c.tf.GetNumeric()
	case "BIGNUMERIC":
		return c.tf.GetBignumeric()
	case "BOOL":
		return c.tf.GetBool()
	case "TIMESTAMP":
		return c.tf.GetTimestamp()
	case "DATE":
		return c.tf.GetDate()
	case "TIME":
		return c.tf.GetTime()
	case "DATETIME":
		return c.tf.GetDatetime()
	case "GEOGRAPHY":
		return c.tf.GetGeography()
	case "JSON":
		return c.tf.GetJson()
	case "INTERVAL":
		return c.tf.GetInterval()
	case "UUID":
		return c.tf.GetUuid()
	default:
		return c.tf.GetString()
	}
}

func (c *catalogState) findFunction(path []string) (*googlesql.Function, error) {
	if len(path) == 0 {
		return nil, errors.New("function not found: empty name")
	}

	if r, ok := c.overlay.lookupRoutine(RoutineScalarFunction, path, c.store.DefaultProject(), c.store.DefaultDataset()); ok {
		return c.scriptFunction(path, r)
	}

	upper := strings.ToUpper(strings.Join(path, "."))
	if _, ok := c.bqFuncs[upper]; !ok {
		return c.findStoredFunction(path, upper)
	}

	mode, fnOpts := functionModeAndOptions(upper)

	var (
		sigs []*googlesql.FunctionSignature
		err  error
	)

	if preservesFirstArgType(upper) {
		sigs, err = buildVariadicAny1Signatures(maxStubArity)
	} else {
		retType, retErr := c.stubFunctionReturnType(upper)
		if retErr != nil {
			return nil, retErr
		}

		sigs, err = buildVariadicArbitrarySignatures(retType, maxStubArity)
	}

	if err != nil {
		return nil, err
	}

	fn, err := googlesql.NewFunction(path, "BigQuery", mode, sigs, fnOpts)
	if err != nil {
		return nil, fmt.Errorf("NewFunction %q: %w", upper, err)
	}

	c.mu.Lock()
	c.keepFuncs = append(c.keepFuncs, fn)
	c.mu.Unlock()
	c.approx.addStub(upper)

	return fn, nil
}

func (c *catalogState) findStoredFunction(path []string, upper string) (*googlesql.Function, error) {
	norm := normalizePathParts(path)
	if !isDatasetQualifiedRoutine(norm) {
		return nil, fmt.Errorf("function not found: %s", strings.Join(path, "."))
	}

	ref := TableRefFromPath(norm, c.store.DefaultProject(), c.store.DefaultDataset())
	if ref.IsComplete() {
		if meta, ok := c.store.GetRoutine(ref); ok {
			switch meta.RoutineType {
			case "", "SCALAR_FUNCTION":
				return c.scriptFunction(path, ScriptRoutine{
					Kind:    RoutineScalarFunction,
					Name:    path,
					Args:    meta.Args,
					Returns: meta.ReturnType,
				})
			case "AGGREGATE_FUNCTION":
				return c.scriptFunction(path, ScriptRoutine{
					Kind:    RoutineAggregateFunction,
					Name:    path,
					Args:    meta.Args,
					Returns: meta.ReturnType,
				})
			default:
				return nil, fmt.Errorf("function not found: %s", strings.Join(path, "."))
			}
		}

		if c.store.IsRoutineNotFound(ref) {
			return nil, fmt.Errorf("function not found: %s", strings.Join(path, "."))
		}

		if c.store.IsRoutinePending(ref) {
			c.recordPending(ref)
		}
	}

	// Offline or while routines.get is in flight: stub dataset-qualified UDFs
	// with an opaque placeholder return type so argument expressions are still
	// type-checked without false "function not found" errors.
	strType, err := c.tf.GetString()
	if err != nil {
		return nil, err
	}

	sigs, err := buildVariadicArbitrarySignatures(strType, maxStubArity)
	if err != nil {
		return nil, err
	}

	fn, err := googlesql.NewFunction(path, "BigQuery", googlesql.FunctionEnums_ModeScalar, sigs, &googlesql.FunctionOptions{
		SupportsSafeErrorMode: true,
	})
	if err != nil {
		return nil, fmt.Errorf("NewFunction %q: %w", upper, err)
	}

	c.mu.Lock()
	c.keepFuncs = append(c.keepFuncs, fn)
	c.mu.Unlock()
	c.approx.addOpaque(path)
	c.approx.addStub(upper)

	return fn, nil
}

func functionModeAndOptions(upperName string) (googlesql.FunctionEnums_Mode, *googlesql.FunctionOptions) {
	if isBigQueryAggregateFunc(upperName) {
		return googlesql.FunctionEnums_ModeAggregate, &googlesql.FunctionOptions{
			SupportsOverClause:    true,
			SupportsSafeErrorMode: true,
		}
	}

	if isBigQueryAnalyticFunc(upperName) {
		// GoogleSQL aborts when an analytic function does not support OVER.
		return googlesql.FunctionEnums_ModeAnalytic, &googlesql.FunctionOptions{SupportsOverClause: true}
	}

	return googlesql.FunctionEnums_ModeScalar, &googlesql.FunctionOptions{
		SupportsSafeErrorMode: true,
	}
}

func isBigQueryAggregateFunc(upperName string) bool {
	switch upperName {
	case "MAX_BY",
		"MIN_BY",
		"ANY_VALUE",
		"ARRAY_AGG",
		"ARRAY_CONCAT_AGG",
		"AVG",
		"BIT_AND",
		"BIT_OR",
		"BIT_XOR",
		"COUNT",
		"COUNTIF",
		"GROUPING",
		"LOGICAL_AND",
		"LOGICAL_OR",
		"MAX",
		"MIN",
		"STRING_AGG",
		"SUM",
		"CORR",
		"COVAR_POP",
		"COVAR_SAMP",
		"STDDEV",
		"STDDEV_POP",
		"STDDEV_SAMP",
		"VAR_POP",
		"VAR_SAMP",
		"VARIANCE",
		"APPROX_COUNT_DISTINCT",
		"APPROX_QUANTILES",
		"APPROX_TOP_COUNT",
		"APPROX_TOP_SUM",
		"HLL_COUNT.EXTRACT",
		"HLL_COUNT.INIT",
		"HLL_COUNT.MERGE",
		"HLL_COUNT.MERGE_PARTIAL",
		"ST_CENTROID_AGG",
		"ST_UNION_AGG",
		"AGG",
		"AI.AGG",
		"KLL_QUANTILES.INIT_FLOAT64",
		"KLL_QUANTILES.INIT_INT64",
		"KLL_QUANTILES.MERGE_FLOAT64",
		"KLL_QUANTILES.MERGE_INT64",
		"KLL_QUANTILES.MERGE_PARTIAL",
		"KLL_QUANTILES.MERGE_POINT_FLOAT64",
		"KLL_QUANTILES.MERGE_POINT_INT64":
		return true
	default:
		return false
	}
}

func isBigQueryAnalyticFunc(upperName string) bool {
	switch upperName {
	case "CUME_DIST",
		"DENSE_RANK",
		"NTILE",
		"PERCENT_RANK",
		"RANK",
		"ROW_NUMBER",
		"FIRST_VALUE",
		"LAG",
		"LAST_VALUE",
		"LEAD",
		"NTH_VALUE",
		"PERCENTILE_CONT",
		"PERCENTILE_DISC",
		// BigQuery ML preprocessing functions that take an OVER clause.
		"ML.LABEL_ENCODER",
		"ML.MAX_ABS_SCALER",
		"ML.MIN_MAX_SCALER",
		"ML.MULTI_HOT_ENCODER",
		"ML.ONE_HOT_ENCODER",
		"ML.QUANTILE_BUCKETIZE",
		"ML.ROBUST_SCALER",
		"ML.STANDARD_SCALER":
		return true
	default:
		return false
	}
}

func preservesFirstArgType(upperName string) bool {
	switch upperName {
	case "MAX_BY", "MIN_BY", "ANY_VALUE", "MAX", "MIN", "FIRST_VALUE", "LAST_VALUE", "LAG", "LEAD", "NTH_VALUE",
		"REGEXP_SUBSTR":
		return true
	default:
		return false
	}
}

func buildVariadicAny1Signatures(maxArgs int) ([]*googlesql.FunctionSignature, error) {
	retArg, err := googlesql.NewFunctionArgumentType4(
		googlesql.SignatureArgumentKindArgTypeAny1,
		-1,
	)
	if err != nil {
		return nil, err
	}

	sigs := make([]*googlesql.FunctionSignature, 0, maxArgs)
	for n := 1; n <= maxArgs; n++ {
		args := make([]*googlesql.FunctionArgumentType, 0, n)

		firstArg, firstErr := googlesql.NewFunctionArgumentType4(
			googlesql.SignatureArgumentKindArgTypeAny1,
			-1,
		)
		if firstErr != nil {
			return nil, firstErr
		}

		args = append(args, firstArg)

		for range n - 1 {
			arg, argErr := googlesql.NewFunctionArgumentType4(
				googlesql.SignatureArgumentKindArgTypeArbitrary,
				-1,
			)
			if argErr != nil {
				return nil, argErr
			}

			args = append(args, arg)
		}

		sig, sigErr := googlesql.NewFunctionSignature3(retArg, args, int64(n))
		if sigErr != nil {
			return nil, sigErr
		}

		sigs = append(sigs, sig)
	}

	return sigs, nil
}

// stubFunctionReturnType returns the result type of a stubbed BigQuery
// function: an explicit type for the AI functions whose documentation
// describes the result in prose, the documented type when it names exactly
// one type (see docReturnType), and STRING otherwise.
func (c *catalogState) stubFunctionReturnType(upperName string) (googlesql.Googlesql_TypeNode, error) {
	switch upperName {
	case "AI.IF", "SEARCH":
		return c.tf.GetBool()
	case "AI.SCORE", "AI.SIMILARITY":
		return c.tf.GetDouble()
	case "AI.GENERATE", "AI.GENERATE_BOOL", "AI.GENERATE_INT", "AI.GENERATE_DOUBLE":
		// https://cloud.google.com/bigquery/docs/reference/standard-sql/bigqueryml-syntax-ai-generate#output
		// and the matching pages for the typed variants: the same STRUCT,
		// with result typed by the function name.
		return c.columnTypeToGoogleSQL(ColumnMeta{Type: "STRUCT", Fields: []ColumnMeta{
			{Name: "result", Type: aiGenerateResultType(upperName)},
			{Name: "full_response", Type: "JSON"},
			{Name: "status", Type: "STRING"},
		}})
	case "AI.EMBED":
		// https://cloud.google.com/bigquery/docs/reference/standard-sql/bigqueryml-syntax-ai-embed#output
		return c.columnTypeToGoogleSQL(ColumnMeta{Type: "STRUCT", Fields: []ColumnMeta{
			{Name: "result", Type: "FLOAT64", Mode: ModeRepeated},
			{Name: "status", Type: "STRING"},
		}})
	}

	if col, ok := documentedReturnTypes()[upperName]; ok {
		return c.columnTypeToGoogleSQL(col)
	}

	return c.tf.GetString()
}

// aiGenerateResultType returns the type of the result field in the STRUCT
// that AI.GENERATE and its typed variants return.
func aiGenerateResultType(upperName string) string {
	switch upperName {
	case "AI.GENERATE_BOOL":
		return "BOOL"
	case "AI.GENERATE_INT":
		return "INT64"
	case "AI.GENERATE_DOUBLE":
		return "FLOAT64"
	default:
		return "STRING"
	}
}

func (c *catalogState) findTVF(path []string) (*googlesql.TableValuedFunction, error) {
	if len(path) == 0 {
		return nil, errors.New("table-valued function not found: empty name")
	}

	if r, ok := c.overlay.lookupRoutine(RoutineTableFunction, path, c.store.DefaultProject(), c.store.DefaultDataset()); ok {
		return c.scriptTVF(path, r)
	}

	upper := strings.ToUpper(strings.Join(path, "."))
	if !isBigQueryTVF(upper) {
		return c.findStoredTVF(path, upper)
	}

	// An output computed for this statement's calls, such as ML.PREDICT on
	// a known model, is exact, so no approximation is recorded for it.
	c.mu.Lock()
	cols, exact := c.tvfOutputs[upper]
	c.mu.Unlock()

	if !exact {
		cols = c.builtinTVFColumns(upper)
	}

	relSchema, err := c.tvfRelation(cols)
	if err != nil {
		return nil, fmt.Errorf("TVF %q: %w", upper, err)
	}

	sigs, err := buildTVFSignatures(upper)
	if err != nil {
		return nil, err
	}

	tvf, err := googlesql.NewFixedOutputSchemaTVF3(path, sigs, relSchema, nil)
	if err != nil {
		return nil, fmt.Errorf("NewFixedOutputSchemaTVF3 %q: %w", upper, err)
	}

	c.keepTVF(tvf)
	if !exact {
		c.approx.addTVF(builtinTVFProfile(upper))
	}
	c.approx.addStub(upper)

	return tvf.TableValuedFunction, nil
}

// keepTVF pins a FixedOutputSchemaTVF or ForwardInputSchemaToOutputSchemaTVF
// for the life of the catalog. The finalizer that frees the WASM object
// belongs to that wrapper, not to its embedded TableValuedFunction, so the
// wrapper itself must stay reachable while the analyzer and its output refer
// to the function.
func (c *catalogState) keepTVF(tvf any) {
	c.mu.Lock()
	c.keepTVFs = append(c.keepTVFs, tvf)
	c.mu.Unlock()
}

func (c *catalogState) tvfRelation(cols []ColumnMeta) (*googlesql.TVFRelation, error) {
	schemaCols := make([]*googlesql.TVFSchemaColumn, 0, len(cols))
	for _, col := range cols {
		colType, err := c.columnTypeToGoogleSQL(col)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", col.Name, err)
		}

		schemaCols = append(schemaCols, &googlesql.TVFSchemaColumn{Name: col.Name, Type_: colType})
	}

	relSchema, err := googlesql.NewTVFRelation(schemaCols)
	if err != nil {
		return nil, fmt.Errorf("NewTVFRelation: %w", err)
	}

	return relSchema, nil
}

func (c *catalogState) findProcedure(path []string) (*googlesql.Procedure, error) {
	if r, ok := c.overlay.lookupRoutine(RoutineProcedure, path, c.store.DefaultProject(), c.store.DefaultDataset()); ok {
		return c.scriptProcedure(path, r)
	}

	upper := strings.ToUpper(strings.Join(path, "."))
	if sp, ok := systemProcedures[upper]; ok {
		return c.scriptProcedure(path, ScriptRoutine{Kind: RoutineProcedure, Name: path, Args: make([]RoutineArg, sp.required)})
	}

	norm := normalizePathParts(path)
	if proc, handled, err := c.lookupStoredProcedure(path, norm, upper); handled {
		return proc, err
	}

	// When the BigQuery API is disabled and no routine was loaded, or while an
	// asynchronous routines.get fetch is still in flight or transiently failed,
	// a stored procedure outside BQ. gets a stub matching the call's arity so
	// argument expressions are still checked without flashing false errors.
	c.mu.Lock()
	arity := c.callArgs
	c.mu.Unlock()

	if arity >= 0 && (len(norm) >= 2 || len(norm) == 1 && c.store.DefaultDataset() != "") && !strings.HasPrefix(upper, "BQ.") {
		return c.scriptProcedure(path, ScriptRoutine{Kind: RoutineProcedure, Name: path, Args: make([]RoutineArg, arity)})
	}

	return nil, fmt.Errorf("procedure not found: %s", strings.Join(path, "."))
}

func (c *catalogState) lookupStoredProcedure(path, norm []string, upper string) (*googlesql.Procedure, bool, error) {
	if len(norm) == 0 || len(norm) > 3 || strings.HasPrefix(upper, "BQ.") {
		return nil, false, nil
	}

	if len(norm) == 1 && c.store.DefaultDataset() == "" {
		return nil, false, nil
	}

	ref := TableRefFromPath(norm, c.store.DefaultProject(), c.store.DefaultDataset())
	if !ref.IsComplete() {
		return nil, false, nil
	}

	if meta, ok := c.store.GetRoutine(ref); ok {
		if meta.RoutineType == "" || meta.RoutineType == "PROCEDURE" {
			proc, err := c.scriptProcedure(path, ScriptRoutine{Kind: RoutineProcedure, Name: path, Args: meta.Args})

			return proc, true, err
		}

		return nil, true, fmt.Errorf("procedure not found: %s", strings.Join(path, "."))
	}

	if c.store.IsRoutineNotFound(ref) {
		return nil, true, fmt.Errorf("procedure not found: %s", strings.Join(path, "."))
	}

	if c.store.IsRoutinePending(ref) {
		c.recordPending(ref)
	}

	return nil, false, nil
}

// stubTVFOutputColumns returns the fixed output schema of a stubbed BigQuery
// table-valued function. Most of these functions also pass through the columns
// of their input table, or add columns that depend on the model, which a fixed
// schema cannot express; IsApproximationError covers the resulting misses.
func stubTVFOutputColumns(upperName string) []ColumnMeta {
	switch upperName {
	case "ML.FORECAST":
		// https://cloud.google.com/bigquery/docs/reference/standard-sql/bigqueryml-syntax-forecast#output
		return []ColumnMeta{
			{Name: "forecast_timestamp", Type: "TIMESTAMP"},
			{Name: "forecast_value", Type: "FLOAT64"},
			{Name: "standard_error", Type: "FLOAT64"},
			{Name: "confidence_level", Type: "FLOAT64"},
			{Name: "prediction_interval_lower_bound", Type: "FLOAT64"},
			{Name: "prediction_interval_upper_bound", Type: "FLOAT64"},
			{Name: "confidence_interval_lower_bound", Type: "FLOAT64"},
			{Name: "confidence_interval_upper_bound", Type: "FLOAT64"},
		}
	case "ML.GENERATE_TEXT":
		// https://cloud.google.com/bigquery/docs/reference/standard-sql/bigqueryml-syntax-generate-text#output
		return []ColumnMeta{
			{Name: "ml_generate_text_result", Type: "JSON"},
			{Name: "ml_generate_text_llm_result", Type: "STRING"},
			{Name: "ml_generate_text_rai_result", Type: "STRING"},
			{Name: "ml_generate_text_grounding_result", Type: "STRING"},
			{Name: "ml_generate_text_status", Type: "STRING"},
		}
	default:
		return []ColumnMeta{
			{Name: "result", Type: "STRING"},
			{Name: "content", Type: "STRING"},
			{Name: "distance", Type: "FLOAT64"},
		}
	}
}

func (c *catalogState) findModel(path []string) (googlesql.ModelNode, error) {
	if len(path) == 0 {
		return nil, errors.New("model not found: empty name")
	}

	strType, err := c.tf.GetString()
	if err != nil {
		return nil, err
	}

	name := strings.Join(normalizePathParts(path), ".")

	inCol, err := googlesql.NewSimpleColumn(name, "input", strType, false, true)
	if err != nil {
		return nil, err
	}

	outCol, err := googlesql.NewSimpleColumn(name, "predicted_label", strType, false, false)
	if err != nil {
		return nil, err
	}

	id := c.nextID.Add(1)

	model, err := googlesql.NewSimpleModel(
		name,
		[]googlesql.Googlesql_ColumnNode{inCol},
		[]googlesql.Googlesql_ColumnNode{outCol},
		false,
		id,
	)
	if err != nil {
		return nil, fmt.Errorf("NewSimpleModel %q: %w", name, err)
	}

	c.mu.Lock()
	c.keepCols = append(c.keepCols, inCol, outCol)
	c.keepModels = append(c.keepModels, model)
	c.mu.Unlock()

	return model, nil
}

func buildVariadicArbitrarySignatures(
	retType googlesql.Googlesql_TypeNode,
	maxArgs int,
) ([]*googlesql.FunctionSignature, error) {
	retArg, err := googlesql.NewFunctionArgumentType3(retType, -1)
	if err != nil {
		return nil, err
	}

	sigs := make([]*googlesql.FunctionSignature, 0, maxArgs+1)
	for n := 0; n <= maxArgs; n++ {
		args := make([]*googlesql.FunctionArgumentType, 0, n)
		for range n {
			arg, argErr := googlesql.NewFunctionArgumentType4(
				googlesql.SignatureArgumentKindArgTypeArbitrary,
				-1,
			)
			if argErr != nil {
				return nil, argErr
			}

			args = append(args, arg)
		}

		sig, sigErr := googlesql.NewFunctionSignature3(retArg, args, int64(n))
		if sigErr != nil {
			return nil, sigErr
		}

		sigs = append(sigs, sig)
	}

	return sigs, nil
}

func buildTVFSignatures(upperName string) ([]*googlesql.FunctionSignature, error) {
	retArg, err := googlesql.NewFunctionArgumentTypeAnyRelation()
	if err != nil {
		return nil, err
	}

	patterns := tvfSignaturePatterns(upperName)
	sigs := make([]*googlesql.FunctionSignature, 0, len(patterns))
	for i, pat := range patterns {
		args, err := buildTVFArgs(pat)
		if err != nil {
			return nil, err
		}

		sig, err := googlesql.NewFunctionSignature3(retArg, args, int64(i))
		if err != nil {
			return nil, err
		}

		sigs = append(sigs, sig)
	}

	return sigs, nil
}

func tvfSignaturePatterns(upperName string) [][]googlesql.SignatureArgumentKind {
	switch {
	case upperName == "EXTERNAL_QUERY":
		return [][]googlesql.SignatureArgumentKind{
			{googlesql.SignatureArgumentKindArgTypeArbitrary, googlesql.SignatureArgumentKindArgTypeArbitrary},
			{googlesql.SignatureArgumentKindArgTypeArbitrary, googlesql.SignatureArgumentKindArgTypeArbitrary, googlesql.SignatureArgumentKindArgTypeArbitrary},
		}
	case upperName == "ML.FORECAST" || upperName == "ML.EXPLAIN_FORECAST" || upperName == "ML.EVALUATE_FORECAST":
		return [][]googlesql.SignatureArgumentKind{
			{googlesql.SignatureArgumentKindArgTypeModel},
			{googlesql.SignatureArgumentKindArgTypeModel, googlesql.SignatureArgumentKindArgStructAny},
			{googlesql.SignatureArgumentKindArgTypeModel, googlesql.SignatureArgumentKindArgStructAny, googlesql.SignatureArgumentKindArgTypeRelation},
		}
	case upperName == "ML.ENTITY_FEATURES_AT_TIME" || upperName == "ML.VALIDATE_DATA_DRIFT" || upperName == "ML.VALIDATE_DATA_SKEW":
		return relationPrefixPatterns(2)
	case isModelOnlyMLTVF(upperName):
		return [][]googlesql.SignatureArgumentKind{
			{googlesql.SignatureArgumentKindArgTypeModel},
			{googlesql.SignatureArgumentKindArgTypeModel, googlesql.SignatureArgumentKindArgStructAny},
		}
	case upperName == "ML.EVALUATE" || upperName == "ML.CONFUSION_MATRIX" || upperName == "ML.ROC_CURVE":
		return appendModelRelationPatterns([][]googlesql.SignatureArgumentKind{
			{googlesql.SignatureArgumentKindArgTypeModel},
			{googlesql.SignatureArgumentKindArgTypeModel, googlesql.SignatureArgumentKindArgStructAny},
		})
	case isModelRelationTVF(upperName):
		// (MODEL, STRUCT options) and (MODEL, TABLE or query, ...). The options
		// argument is ARG_STRUCT_ANY rather than arbitrary: a query in second
		// position would otherwise also match it as a scalar subquery, and
		// GoogleSQL rejects TVFs whose signatures overlap. Do not add a
		// (MODEL)-only signature here: next to the (MODEL, relation, ...)
		// signatures it makes the GoogleSQL WASM build fault on some calls.
		return appendModelRelationPatterns([][]googlesql.SignatureArgumentKind{
			{googlesql.SignatureArgumentKindArgTypeModel, googlesql.SignatureArgumentKindArgStructAny},
		})
	default:
		return relationPrefixPatterns(1)
	}
}

func relationPrefixPatterns(relCount int) [][]googlesql.SignatureArgumentKind {
	patterns := make([][]googlesql.SignatureArgumentKind, 0, maxStubArity-relCount+1)
	for extra := 0; extra <= maxStubArity-relCount; extra++ {
		pat := make([]googlesql.SignatureArgumentKind, 0, relCount+extra)
		for range relCount {
			pat = append(pat, googlesql.SignatureArgumentKindArgTypeRelation)
		}
		for range extra {
			pat = append(pat, googlesql.SignatureArgumentKindArgTypeArbitrary)
		}

		patterns = append(patterns, pat)
	}

	return patterns
}

func isModelOnlyMLTVF(upperName string) bool {
	switch upperName {
	case "ML.WEIGHTS",
		"ML.ADVANCED_WEIGHTS",
		"ML.TRAINING_INFO",
		"ML.TRIAL_INFO",
		"ML.FEATURE_INFO",
		"ML.CENTROIDS",
		"ML.PRINCIPAL_COMPONENTS",
		"ML.PRINCIPAL_COMPONENT_INFO",
		"ML.ARIMA_EVALUATE",
		"ML.ARIMA_COEFFICIENTS",
		"ML.HOLIDAY_INFO",
		"ML.GLOBAL_EXPLAIN",
		"ML.FEATURE_IMPORTANCE",
		"ML.GET_INSIGHTS":
		return true
	default:
		return false
	}
}

func isModelRelationTVF(upperName string) bool {
	switch upperName {
	case "ML.PREDICT",
		"ML.EXPLAIN_PREDICT",
		"ML.DETECT_ANOMALIES",
		"ML.RECOMMEND",
		"ML.TRANSFORM",
		"ML.GENERATE_TEXT",
		"ML.GENERATE_EMBEDDING",
		"ML.GENERATE_TABLE",
		"ML.UNDERSTAND_TEXT",
		"ML.TRANSLATE",
		"ML.PROCESS_DOCUMENT",
		"ML.TRANSCRIBE",
		"ML.ANNOTATE_IMAGE",
		"ML.DECODE_IMAGE",
		"ML.CONVERT_COLOR_SPACE",
		"ML.RESIZE_IMAGE",
		"ML.RECONSTRUCT_DATA",
		"AI.GENERATE_TABLE",
		"AI.GENERATE_TEXT":
		return true
	default:
		return false
	}
}

func (c *catalogState) findStoredTVF(path []string, upper string) (*googlesql.TableValuedFunction, error) {
	norm := normalizePathParts(path)
	if !isDatasetQualifiedRoutine(norm) {
		return nil, fmt.Errorf("table-valued function not found: %s", strings.Join(path, "."))
	}

	if tvf, handled, err := c.lookupCachedStoredTVF(path, norm); handled {
		return tvf, err
	}

	return c.buildStubStoredTVF(path, upper)
}

func (c *catalogState) lookupCachedStoredTVF(path, norm []string) (*googlesql.TableValuedFunction, bool, error) {
	ref := TableRefFromPath(norm, c.store.DefaultProject(), c.store.DefaultDataset())
	if !ref.IsComplete() {
		return nil, false, nil
	}

	if meta, ok := c.store.GetRoutine(ref); ok {
		if meta.RoutineType == "" || meta.RoutineType == "TABLE_VALUED_FUNCTION" {
			tvf, err := c.scriptTVF(path, ScriptRoutine{
				Kind:    RoutineTableFunction,
				Name:    path,
				Args:    meta.Args,
				Columns: meta.ReturnColumns,
			})

			return tvf, true, err
		}

		return nil, true, fmt.Errorf("table-valued function not found: %s", strings.Join(path, "."))
	}

	if c.store.IsRoutineNotFound(ref) {
		return nil, true, fmt.Errorf("table-valued function not found: %s", strings.Join(path, "."))
	}

	if c.store.IsRoutinePending(ref) {
		c.recordPending(ref)
	}

	return nil, false, nil
}

func (c *catalogState) buildStubStoredTVF(path []string, upper string) (*googlesql.TableValuedFunction, error) {
	retArg, err := googlesql.NewFunctionArgumentTypeAnyRelation()
	if err != nil {
		return nil, err
	}

	sigs, err := buildVariadicArbitraryTVFSignatures(retArg, maxStubArity)
	if err != nil {
		return nil, err
	}

	relSchema, err := c.tvfRelation(stubTVFOutputColumns(""))
	if err != nil {
		return nil, fmt.Errorf("TVF %q: %w", upper, err)
	}

	tvf, err := googlesql.NewFixedOutputSchemaTVF3(path, sigs, relSchema, nil)
	if err != nil {
		return nil, fmt.Errorf("NewFixedOutputSchemaTVF3 %q: %w", upper, err)
	}

	c.keepTVF(tvf)
	c.approx.addTVF(tvfProfile{open: true})
	c.approx.addStub(upper)

	return tvf.TableValuedFunction, nil
}

func buildVariadicArbitraryTVFSignatures(
	retArg *googlesql.FunctionArgumentType,
	maxArgs int,
) ([]*googlesql.FunctionSignature, error) {
	sigs := make([]*googlesql.FunctionSignature, 0, maxArgs+1)
	for n := 0; n <= maxArgs; n++ {
		args := make([]*googlesql.FunctionArgumentType, 0, n)
		for range n {
			arg, argErr := googlesql.NewFunctionArgumentType4(googlesql.SignatureArgumentKindArgTypeArbitrary, -1)
			if argErr != nil {
				return nil, argErr
			}

			args = append(args, arg)
		}

		sig, sigErr := googlesql.NewFunctionSignature3(retArg, args, int64(n))
		if sigErr != nil {
			return nil, sigErr
		}

		sigs = append(sigs, sig)
	}

	return sigs, nil
}

func isDatasetQualifiedRoutine(norm []string) bool {
	if len(norm) < 2 || len(norm) > 3 {
		return false
	}

	if len(norm) == 2 {
		switch strings.ToUpper(norm[0]) {
		case "AI", "ML", "NET", "SAFE", "KEYS", "AEAD", "HLL_COUNT", "KLL_QUANTILES", "OBJ", "BQ", "S2":
			return false
		}
	}

	return true
}

// infoSchemaTableRef recognizes 2-, 3-, and 4-segment INFORMATION_SCHEMA view
// paths (including single backticked `proj.ds.INFORMATION_SCHEMA.TABLES`
// tokens) and returns a TableRef suitable for recording an unresolved miss.
func infoSchemaTableRef(path []string, defaultProj, defaultDS string) (TableRef, bool) {
	if len(path) == 0 {
		return TableRef{}, false
	}

	var segs []string
	for _, raw := range path {
		s := strings.TrimSpace(raw)
		if len(s) >= 2 && s[0] == '`' && s[len(s)-1] == '`' {
			s = s[1 : len(s)-1]
		}
		if len(path) == 1 && strings.Contains(strings.ToUpper(s), "INFORMATION_SCHEMA.") {
			segs = append(segs, strings.Split(s, ".")...)
		} else {
			segs = append(segs, s)
		}
	}

	n := len(segs)
	if n < 2 || !strings.EqualFold(segs[n-2], "INFORMATION_SCHEMA") || segs[n-1] == "" {
		return TableRef{}, false
	}

	view := segs[n-1]
	switch n {
	case 2:
		return TableRef{Project: defaultProj, Dataset: defaultDS + ".INFORMATION_SCHEMA", Table: view}, true
	case 3:
		return TableRef{Project: defaultProj, Dataset: segs[0] + ".INFORMATION_SCHEMA", Table: view}, true
	default:
		return TableRef{Project: strings.Join(segs[:n-3], "."), Dataset: segs[n-3] + ".INFORMATION_SCHEMA", Table: view}, true
	}
}

// appendModelRelationPatterns adds (MODEL, TABLE or query, ...) patterns
// with up to maxStubArity arguments.
func appendModelRelationPatterns(patterns [][]googlesql.SignatureArgumentKind) [][]googlesql.SignatureArgumentKind {
	for extra := 0; extra <= maxStubArity-2; extra++ {
		pat := make([]googlesql.SignatureArgumentKind, 0, 2+extra)
		pat = append(pat,
			googlesql.SignatureArgumentKindArgTypeModel,
			googlesql.SignatureArgumentKindArgTypeRelation,
		)
		for range extra {
			pat = append(pat, googlesql.SignatureArgumentKindArgTypeArbitrary)
		}

		patterns = append(patterns, pat)
	}

	return patterns
}

func buildTVFArgs(kinds []googlesql.SignatureArgumentKind) ([]*googlesql.FunctionArgumentType, error) {
	args := make([]*googlesql.FunctionArgumentType, 0, len(kinds))
	for _, kind := range kinds {
		switch kind {
		case googlesql.SignatureArgumentKindArgTypeModel:
			arg, err := googlesql.NewFunctionArgumentTypeAnyModel()
			if err != nil {
				return nil, err
			}

			args = append(args, arg)
		case googlesql.SignatureArgumentKindArgTypeRelation:
			arg, err := googlesql.NewFunctionArgumentTypeAnyRelation()
			if err != nil {
				return nil, err
			}

			args = append(args, arg)
		default:
			arg, err := googlesql.NewFunctionArgumentType4(kind, -1)
			if err != nil {
				return nil, err
			}

			args = append(args, arg)
		}
	}

	return args, nil
}

func isBigQueryTVF(upperName string) bool {
	if isModelOnlyMLTVF(upperName) || isModelRelationTVF(upperName) {
		return true
	}

	switch upperName {
	case "ML.EVALUATE",
		"ML.CONFUSION_MATRIX",
		"ML.ROC_CURVE",
		"ML.ENTITY_FEATURES_AT_TIME",
		"ML.FEATURES_AT_TIME",
		"ML.FORECAST",
		"ML.EXPLAIN_FORECAST",
		"ML.EVALUATE_FORECAST",
		"ML.VALIDATE_DATA_DRIFT",
		"ML.VALIDATE_DATA_SKEW",
		"ML.DESCRIBE_DATA",
		"AI.FORECAST",
		"AI.SEARCH",
		"AI.EMBED",
		"AI.GENERATE_EMBEDDING",
		"AI.CLASSIFY",
		"AI.DETECT_ANOMALIES",
		"VECTOR_SEARCH",
		"EXTERNAL_OBJECT_TRANSFORM",
		"EXTERNAL_QUERY",
		"APPENDS",
		"CHANGES",
		"GAP_FILL",
		"RANGE_SESSIONIZE":
		return true
	default:
		return false
	}
}

// buildBigQueryFuncSet returns the functions the analyzer may stub when
// GoogleSQL does not know them: the formatter's built-in catalog, which
// covers every documented BigQuery function.
func buildBigQueryFuncSet() map[string]struct{} {
	list := formatter.BigQueryBuiltinFunctions()
	set := make(map[string]struct{}, len(list))
	for _, name := range list {
		set[strings.ToUpper(name)] = struct{}{}
	}

	return set
}

func isTypedNil(v any) bool {
	if v == nil {
		return true
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}
