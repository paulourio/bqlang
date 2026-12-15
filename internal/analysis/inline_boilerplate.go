package analysis

import (
	"strings"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
)

// Boilerplate the catalog determines: the column lists of INSERT and
// MERGE, and the join column of USING and ON. Each needs every table it
// reads in the catalog cache, and reads only the statement's tokens, so a
// table the cache lacks, a subquery or an UNNEST gets nothing.

// inlineToks reads the non-trivia tokens of the statement before the
// cursor.
type inlineToks struct {
	src  string
	toks []syntax.Token
}

func (r inlineToks) word(i int) string {
	if i < 0 || i >= len(r.toks) {
		return ""
	}

	return strings.ToUpper(r.toks[i].Text(r.src))
}

func (r inlineToks) text(i int) string { return r.toks[i].Text(r.src) }

func (r inlineToks) isName(i int) bool {
	if i < 0 || i >= len(r.toks) {
		return false
	}

	k := r.toks[i].Kind
	if k == syntax.TokenBacktickIdent {
		return true
	}
	if k != syntax.TokenIdent {
		return false
	}

	txt := r.toks[i].Text(r.src)

	return !isContinuationKeyword(txt) && !isTablePathReservedName(txt)
}

// path reads a table path starting at i, returning its parts, split at
// dots inside backticks too, and the index after it.
func (r inlineToks) path(i int) ([]string, int, bool) {
	if !r.isName(i) {
		return nil, i, false
	}

	var parts []string
	for {
		parts = append(parts, strings.Split(strings.Trim(r.text(i), "`"), ".")...)
		if i+2 < len(r.toks) && r.text(i+1) == "." && r.isName(i+2) {
			i += 2

			continue
		}

		return parts, i + 1, true
	}
}

// alias reads an optional [AS] alias at i, returning it and the index
// after it.
func (r inlineToks) alias(i int) (string, int) {
	if r.word(i) == "AS" && r.isName(i+1) {
		return strings.Trim(r.text(i+1), "`"), i + 2
	}

	if r.isName(i) {
		return strings.Trim(r.text(i), "`"), i + 1
	}

	return "", i
}

// inlineTable is a table the statement reads, with the name that
// qualifies its columns: its alias, or its last path part.
type inlineTable struct {
	meta      *catalog.TableMeta
	qual      string
	tableName string
	hasAlias  bool
}

func cachedTable(snap *DocumentSnapshot, parts []string, alias string) (inlineTable, bool) {
	if snap.Store == nil || len(parts) == 0 {
		return inlineTable{}, false
	}

	defProj, defDS := storeDefaultProjectDataset(snap)

	meta, ok := snap.Store.BorrowTableFolded(tableRefFromPath(parts, defProj, defDS))
	if !ok || meta == nil || len(meta.Schema) == 0 {
		return inlineTable{}, false
	}

	tableName := parts[len(parts)-1]
	hasAlias := alias != ""
	qual := alias
	if !hasAlias {
		qual = tableName
	}

	return inlineTable{meta: meta, qual: qual, tableName: tableName, hasAlias: hasAlias}, true
}

// columnNames returns the table's top-level column names, in schema order.
func (t inlineTable) columnNames() []string {
	out := make([]string, 0, len(t.meta.Schema))
	for _, c := range t.meta.Schema {
		out = append(out, c.Name)
	}

	return out
}

func (t inlineTable) hasColumn(name string) bool {
	for _, c := range t.meta.Schema {
		if strings.EqualFold(c.Name, name) {
			return true
		}
	}

	return false
}

// quoteName backticks a column name that is not a plain identifier or that
// a keyword would take.
func quoteName(name string) string {
	if _, kw := lookupUpperASCII(bareAliasExcludedKeywords, name); kw {
		return syntax.QuoteBacktick(name)
	}

	return syntax.QuoteIdentIfNeeded(name)
}

// formatInlineIdent formats an unquoted identifier as bqfmt would under opts,
// preserving backtick-quoted names verbatim.
func formatInlineIdent(name string, opts *formatter.PrintOptions) string {
	if q := quoteName(name); q != name {
		return q
	}

	return formatter.FormatIdentifier(name, opts)
}

func (t inlineTable) formatQual(opts *formatter.PrintOptions) string {
	if t.hasAlias {
		return formatInlineIdent(t.qual, opts)
	}

	return quoteName(t.qual)
}

// boilerplateSuggestions returns the column list or join column the
// statement before the cursor calls for, or nil.
func boilerplateSuggestions(snap *DocumentSnapshot, st inlineStatement, off int) []InlineSuggestion {
	r := inlineToks{src: snap.Text, toks: st.before}
	if text := insertColumnList(snap, r, off); text != "" {
		return []InlineSuggestion{{Text: text}}
	}
	if text := joinColumn(snap, r, off); text != "" {
		return []InlineSuggestion{{Text: text}}
	}
	if text := mergeAction(snap, r, off); text != "" {
		return []InlineSuggestion{{Text: text}}
	}

	return nil
}

// insertColumnList completes INSERT [INTO] t ( with t's columns.
func insertColumnList(snap *DocumentSnapshot, r inlineToks, _ int) string {
	n := len(r.toks)
	if n < 3 || r.word(0) != "INSERT" || r.text(n-1) != "(" {
		return ""
	}

	i := 1
	if r.word(i) == "INTO" {
		i++
	}

	parts, next, ok := r.path(i)
	if !ok || next != n-1 {
		return ""
	}

	t, ok := cachedTable(snap, parts, "")
	if !ok {
		return ""
	}

	cols := t.columnNames()
	for i := range cols {
		cols[i] = formatInlineIdent(cols[i], snap.PrintOptions)
	}

	return strings.Join(cols, ", ") + ")"
}

// joinColumn completes JOIN u USING ( and JOIN u ON with the one column
// the tables before the join and u share, when exactly one table before it
// has that column.
func joinColumn(snap *DocumentSnapshot, r inlineToks, off int) string {
	n := len(r.toks)

	usingParen := n >= 2 && r.word(n-2) == "USING" && r.text(n-1) == "("
	on := r.word(n-1) == "ON" && spaceBefore(snap.Text, off)
	if !usingParen && !on {
		return ""
	}

	tail := n - 1
	if usingParen {
		tail = n - 2
	}

	left, right, ok := joinSides(snap, r, tail)
	if !ok {
		return ""
	}

	var (
		shared string
		owner  inlineTable
	)

	for _, col := range right.columnNames() {
		var owners []inlineTable
		for _, l := range left {
			if l.hasColumn(col) {
				owners = append(owners, l)
			}
		}

		if len(owners) == 0 {
			continue
		}

		if shared != "" || len(owners) > 1 {
			return "" // more than one shared column, or an ambiguous one
		}

		shared, owner = col, owners[0]
	}

	if shared == "" {
		return ""
	}

	col := formatInlineIdent(shared, snap.PrintOptions)
	if usingParen {
		return col + ")"
	}

	return owner.formatQual(snap.PrintOptions) + "." + col + " = " + right.formatQual(snap.PrintOptions) + "." + col
}

func findMatchingFromBefore(r inlineToks, tail int) int {
	relDepth := 0
	for i := tail - 1; i >= 0; i-- {
		switch r.text(i) {
		case ")", "]":
			relDepth++
		case "(", "[":
			relDepth--
		default:
			if relDepth == 0 && r.word(i) == "FROM" {
				return i
			}
		}
	}

	return -1
}

// joinSides reads the FROM clause that ends with JOIN <path> [[AS] alias]
// just before toks[tail], returning the tables before the join and the
// joined one. Every item of the clause must be a cached table.
func joinSides(snap *DocumentSnapshot, r inlineToks, tail int) ([]inlineTable, inlineTable, bool) {
	from := findMatchingFromBefore(r, tail)
	if from < 0 {
		return nil, inlineTable{}, false
	}

	// Items start after FROM, after a top-level comma, and after JOIN.
	var tables []inlineTable

	depth, lastEnd := 0, -1
	for i := from + 1; i < tail; {
		atItem := i == from+1 || (depth == 0 && (r.text(i-1) == "," || r.word(i-1) == "JOIN"))
		if !atItem {
			switch r.text(i) {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			}

			i++

			continue
		}

		parts, next, ok := r.path(i)
		if !ok {
			return nil, inlineTable{}, false
		}

		alias, next := r.alias(next)

		t, ok := cachedTable(snap, parts, alias)
		if !ok {
			return nil, inlineTable{}, false
		}

		tables = append(tables, t)
		i, lastEnd = next, next
	}

	// The joined table is the last item, right before ON or USING, and a
	// JOIN precedes it.
	if len(tables) < 2 || lastEnd != tail || !joinedLast(r, from, tail) {
		return nil, inlineTable{}, false
	}

	return tables[:len(tables)-1], tables[len(tables)-1], true
}

// joinedLast reports whether the last FROM item before tail follows a JOIN
// keyword, rather than a comma or FROM itself.
func joinedLast(r inlineToks, from, tail int) bool {
	depth := 0
	for i := tail - 1; i > from; i-- {
		switch r.text(i) {
		case ")", "]":
			depth++
		case "(", "[":
			depth--
		case ",":
			if depth == 0 {
				return false
			}
		}

		if depth == 0 && r.word(i) == "JOIN" {
			return true
		}
	}

	return false
}

// mergeAction completes a MERGE's WHEN MATCHED ... THEN UPDATE SET with
// col = S.col for the columns target and source share, except those the ON
// condition names, and WHEN NOT MATCHED ... THEN INSERT with the target's
// columns and VALUES from the source when it has them all.
func mergeAction(snap *DocumentSnapshot, r inlineToks, off int) string {
	n := len(r.toks)
	if n < 8 || r.word(0) != "MERGE" || !spaceBefore(snap.Text, off) {
		return ""
	}

	update := r.word(n-3) == "THEN" && r.word(n-2) == "UPDATE" && r.word(n-1) == "SET"
	insert := r.word(n-2) == "THEN" && r.word(n-1) == "INSERT"
	if !update && !insert {
		return ""
	}

	target, source, onKeys, when, ok := mergeTables(snap, r)
	if !ok {
		return ""
	}

	// The WHEN clause the action belongs to. NOT MATCHED BY SOURCE has no
	// source row to read.
	matched := r.word(when+1) == "MATCHED"
	notMatched := r.word(when+1) == "NOT" && r.word(when+2) == "MATCHED"
	byTarget := notMatched && (r.word(when+3) != "BY" || r.word(when+4) == "TARGET")

	switch {
	case update && matched:
		return mergeUpdateSet(target, source, onKeys, snap.PrintOptions)
	case insert && byTarget:
		return mergeInsertValues(target, source, snap)
	default:
		return ""
	}
}

func mergeUpdateSet(target, source inlineTable, onKeys map[string]bool, opts *formatter.PrintOptions) string {
	var sets []string
	srcQual := source.formatQual(opts)
	for _, col := range target.columnNames() {
		if source.hasColumn(col) && !onKeys[strings.ToLower(col)] {
			formatted := formatInlineIdent(col, opts)
			sets = append(sets, formatted+" = "+srcQual+"."+formatted)
		}
	}

	return strings.Join(sets, ", ")
}

func mergeInsertValues(target, source inlineTable, snap *DocumentSnapshot) string {
	cols := target.columnNames()
	vals := make([]string, len(cols))
	srcQual := source.formatQual(snap.PrintOptions)

	for i, col := range cols {
		if !source.hasColumn(col) {
			return ""
		}

		cols[i] = formatInlineIdent(col, snap.PrintOptions)
		vals[i] = srcQual + "." + cols[i]
	}

	return "(" + strings.Join(cols, ", ") + ") " + formatter.FormatKeyword("VALUES", snap.PrintOptions) + " (" + strings.Join(vals, ", ") + ")"
}

// mergeTables reads MERGE [INTO] target [[AS] T] USING source [[AS] S] ON
// ..., returning both tables, the lower-case names the ON condition
// mentions, and the index of the last WHEN.
func mergeTables(snap *DocumentSnapshot, r inlineToks) (target, source inlineTable, onKeys map[string]bool, when int, ok bool) {
	i := 1
	if r.word(i) == "INTO" {
		i++
	}

	tParts, i, ok := r.path(i)
	if !ok {
		return target, source, nil, 0, false
	}

	tAlias, i := r.alias(i)
	if r.word(i) != "USING" {
		return target, source, nil, 0, false
	}

	sParts, i, ok := r.path(i + 1)
	if !ok {
		return target, source, nil, 0, false
	}

	sAlias, on := r.alias(i)
	if r.word(on) != "ON" {
		return target, source, nil, 0, false
	}

	if target, ok = cachedTable(snap, tParts, tAlias); !ok {
		return target, source, nil, 0, false
	}

	if source, ok = cachedTable(snap, sParts, sAlias); !ok {
		return target, source, nil, 0, false
	}

	onKeys, when = mergeOnKeys(r, on)

	return target, source, onKeys, when, when >= 0
}

// mergeOnKeys returns the lower-case names between ON, at index on, and the
// first top-level WHEN, and the index of the last top-level WHEN, or -1.
func mergeOnKeys(r inlineToks, on int) (map[string]bool, int) {
	var scopeBuf tokscan.ParenScopeBuf
	pIdx := scopeBuf.Build(r.src, r.toks)
	first, last := -1, -1
	for j := on + 1; j < len(r.toks); j++ {
		if pIdx.DepthAt(j) == 0 && strings.EqualFold(r.text(j), "WHEN") {
			if first < 0 {
				first = j
			}

			last = j
		}
	}

	keys := make(map[string]bool)
	for k := on + 1; k < first; k++ {
		if r.isName(k) {
			keys[strings.ToLower(strings.Trim(r.text(k), "`"))] = true
		}
	}

	return keys, last
}
