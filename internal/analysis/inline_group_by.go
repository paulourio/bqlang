package analysis

import (
	"runtime"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/wasm"
)

// groupBySuggestions completes GROUP BY with the select list items that
// are not aggregated, by alias where an item has one, and GROUP BY ALL as
// the alternative. Which items are aggregated is the analyzer's answer for
// GROUP BY ALL on the same query: no list of aggregate function names
// covers every aggregate, such as ST_UNION_AGG or HLL_COUNT.MERGE, and an
// aggregate in the suggestion would be an error.
func (e *Engine) groupBySuggestions(snap *DocumentSnapshot, st inlineStatement, off int) []InlineSuggestion {
	r := inlineToks{src: snap.Text, toks: st.before}

	n := len(r.toks)
	if n < 4 || r.word(n-2) != "GROUP" || r.word(n-1) != "BY" || !spaceBefore(snap.Text, off) || snap.Store == nil {
		return nil
	}

	text := snap.Text[r.toks[0].Start:off]
	if strings.Contains(text, "{{") || strings.Contains(text, "{%") {
		return nil // a Jinja template does not analyze as written
	}

	probeSQL := text + " ALL"
	items := wasm.WithLockResult(func() []string {
		return e.groupByItemsWASM(snap, probeSQL)
	})
	wasm.MaybeReclaim(len(probeSQL))
	if len(items) == 0 {
		return nil
	}

	return []InlineSuggestion{
		{Text: strings.Join(items, ", ")},
		{Text: formatter.FormatKeyword("ALL", snap.PrintOptions)},
	}
}

// groupByItemsWASM analyzes sql, which ends in GROUP BY ALL, and returns
// the select items that GROUP BY ALL groups by.
func (e *Engine) groupByItemsWASM(snap *DocumentSnapshot, sql string) []string {
	parseOut, stmt, err := e.parseSingleStatementWASM(sql)
	if err != nil || isNilNode(stmt) {
		return nil
	}
	defer runtime.KeepAlive(parseOut)

	cols, ok := selectColumnsEndingAt(stmt, sql, len(sql)-1)
	if !ok {
		return nil
	}

	sa, err := sqlir.NewScriptAnalyzer(snap.Store, e.analyzerOpts, sqlir.ScriptAnalyzerOptions{})
	if err != nil {
		return nil
	}
	defer runtime.KeepAlive(sa)

	sa.ReplayOverlay(snap.DeclaredVars, snap.TempTables, snap.Routines)

	out, err := googlesql.AnalyzeStatementFromParserAST(stmt, sa.AnalyzerOptions(), sql, sa.Catalog().GoogleSQLCatalog(), sa.TypeFactory())
	if err != nil || out == nil {
		return nil
	}
	defer runtime.KeepAlive(out)

	rs, err := out.ResolvedStatement()
	if err != nil || isNilNode(rs) {
		return nil
	}

	grouped := groupedSelectColumns(rs, cols)
	if len(grouped) == 0 {
		return nil
	}

	items := make([]string, 0, len(grouped))
	for i, c := range cols {
		if grouped[i] {
			items = append(items, c.text)
		}
	}

	return items
}

// selectColumn is one item of a select list: its span, and the text that
// names it in GROUP BY, its alias or else its expression.
type selectColumn struct {
	start, end int
	text       string
}

// selectColumnsEndingAt returns the select list of the innermost SELECT
// covering off. It reports false when an item is a star, which GROUP BY
// cannot name.
func selectColumnsEndingAt(root googlesql.ASTNode, sql string, off int) ([]selectColumn, bool) {
	var sel *googlesql.ASTSelect

	walkASTNodes(root, func(n googlesql.ASTNode) bool {
		s, e, ok := astNodeByteRange(n)
		if ok && (off < s || off >= e) {
			return false
		}

		if cand, isSel := n.(*googlesql.ASTSelect); isSel {
			sel = cand
		}

		return true
	})

	if sel == nil {
		return nil, false
	}

	list, err := sel.SelectList()
	if err != nil || isNilNode(list) {
		return nil, false
	}

	var cols []selectColumn

	n := astNumChildren(list)
	for i := int32(0); int(i) < n; i++ {
		sc, err := list.Columns(i)
		if err != nil || isNilNode(sc) {
			break
		}

		col, ok := selectColumnOf(sc, sql)
		if !ok {
			return nil, false
		}

		cols = append(cols, col)
	}

	return cols, len(cols) > 0
}

func selectColumnOf(sc *googlesql.ASTSelectColumn, sql string) (selectColumn, bool) {
	s, e, ok := astNodeByteRange(sc)
	if !ok {
		return selectColumn{}, false
	}

	expr, err := sc.Expression()
	if err != nil || isNilNode(expr) || isStarExpr(expr) {
		return selectColumn{}, false
	}

	es, ee, ok := astNodeByteRange(expr)
	if !ok {
		return selectColumn{}, false
	}

	text := strings.TrimSpace(sql[es:ee])
	if al, err := sc.Alias(); err == nil && !isNilNode(al) {
		if id, err := al.Identifier(); err == nil && !isNilNode(id) {
			text = quoteName(identText(id))
		}
	}

	return selectColumn{start: s, end: e, text: text}, true
}

// groupedSelectColumns marks the select columns that the aggregate scan of
// this select list groups by. A grouping expression lies inside the select
// column it comes from; a scan with one that lies outside every column
// belongs to another SELECT.
func groupedSelectColumns(rs googlesql.ResolvedNode, cols []selectColumn) map[int]bool {
	var grouped map[int]bool

	walkResolvedNodes(rs, func(n googlesql.ResolvedNode) bool {
		agg, ok := n.(*googlesql.ResolvedAggregateScan)
		if !ok || isNilNode(agg) || grouped != nil {
			return grouped == nil
		}

		list, err := agg.GroupByList()
		if err != nil || len(list) == 0 {
			return true
		}

		marks := make(map[int]bool, len(list))
		for _, cc := range list {
			i, inside := groupingColumnIndex(cc, cols)
			if !inside {
				return true
			}

			marks[i] = true
		}

		grouped = marks

		return false
	})

	return grouped
}

func groupingColumnIndex(cc *googlesql.ResolvedComputedColumn, cols []selectColumn) (int, bool) {
	if isNilNode(cc) {
		return 0, false
	}

	expr, err := cc.Expr()
	if err != nil {
		return 0, false
	}

	s, _, ok := resolvedSubtreeByteRange(expr)
	if !ok {
		return 0, false
	}

	for i, c := range cols {
		if c.start <= s && s < c.end {
			return i, true
		}
	}

	return 0, false
}

func isStarExpr(ex googlesql.ASTNode) bool {
	if isNilNode(ex) {
		return false
	}

	switch ex.(type) {
	case *googlesql.ASTStar, *googlesql.ASTDotStar, *googlesql.ASTStarWithModifiers:
		return true
	default:
		return false
	}
}

func identText(id *googlesql.ASTIdentifier) string {
	if isNilNode(id) {
		return ""
	}
	name, _ := id.GetAsString()

	return name
}

func resolvedSubtreeByteRange(n googlesql.ResolvedNode) (start, end int, ok bool) {
	if s, e, has := resolvedNodeByteRange(n); has && e > s {
		return s, e, true
	}

	minS := int(^uint(0) >> 1)
	maxE := -1
	walkResolvedNodes(n, func(cur googlesql.ResolvedNode) bool {
		if s, e, has := resolvedNodeByteRange(cur); has && e > s {
			if s < minS {
				minS = s
			}
			if e > maxE {
				maxE = e
			}
		}

		return true
	})

	if maxE > minS {
		return minS, maxE, true
	}

	return 0, 0, false
}
