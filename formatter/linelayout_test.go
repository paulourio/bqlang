package formatter_test

import (
	"os"
	"path"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestLineLayoutRules(t *testing.T) {
	t.Parallel()

	t.Run("select_and_clause_river", func(t *testing.T) {
		t.Parallel()

		// Enter after SELECT abc -> column 7.
		l, ok := formatter.LineLayout("SELECT abc\n", 0, len("SELECT abc\n"), nil)
		require.True(t, ok)
		assert.Equal(t, 7, l.Column)
		assertStrictlyAscendingContains(t, l.Stops, l.Column)

		// Typing FROM -> column 2.
		src := "SELECT abc\n       FROM "
		lineStart := strings.Index(src, "\n") + 1
		l, ok = formatter.LineLayout(src, 0, lineStart, nil)
		require.True(t, ok)
		assert.Equal(t, 2, l.Column)

		// Typing WHERE -> column 1.
		src = "SELECT abc\n  FROM t\n       WHERE "
		lineStart = strings.LastIndex(src, "\n") + 1
		l, ok = formatter.LineLayout(src, 0, lineStart, nil)
		require.True(t, ok)
		assert.Equal(t, 1, l.Column)

		// QUALIFY is wider than river width (6) -> clamps to 0.
		src = "SELECT abc\n  FROM t\n       QUALIFY "
		lineStart = strings.LastIndex(src, "\n") + 1
		l, ok = formatter.LineLayout(src, 0, lineStart, nil)
		require.True(t, ok)
		assert.Equal(t, 0, l.Column)
	})

	t.Run("preserves_manual_statement_offset", func(t *testing.T) {
		t.Parallel()

		src := "    SELECT abc\n      FROM "
		lineStart := strings.Index(src, "\n") + 1

		for _, stmtStart := range []int{0, 4} {
			l, ok := formatter.LineLayout(src, stmtStart, lineStart, nil)
			require.True(t, ok)
			assert.Equal(t, 6, l.Column)
		}

		l, ok := formatter.LineLayout("    SELECT abc\n", 4, len("    SELECT abc\n"), nil)
		require.True(t, ok)
		assert.Equal(t, 11, l.Column)
	})

	t.Run("align_logical_with_clauses", func(t *testing.T) {
		t.Parallel()

		src := "SELECT a\n  FROM t\n WHERE x = 1\n       AND "
		lineStart := strings.LastIndex(src, "\n") + 1

		alignedOpts := formatter.DefaultPrintOptions()
		alignedOpts.AlignLogicalWithClauses = true
		l, ok := formatter.LineLayout(src, 0, lineStart, alignedOpts)
		require.True(t, ok)
		assert.Equal(t, 3, l.Column)

		unalignedOpts := formatter.DefaultPrintOptions()
		unalignedOpts.AlignLogicalWithClauses = false
		l, ok = formatter.LineLayout(src, 0, lineStart, unalignedOpts)
		require.True(t, ok)
		assert.Equal(t, 7, l.Column)

		// Mixed WHERE ... AND ... OR ...
		mixed := "SELECT a\n  FROM t\n WHERE     x = 1\n       AND y = 2\n           OR "
		mixedStart := strings.LastIndex(mixed, "\n") + 1
		l, ok = formatter.LineLayout(mixed, 0, mixedStart, alignedOpts)
		require.True(t, ok)
		assert.Equal(t, 4, l.Column)

		// ON ... AND ...
		onSQL := "SELECT a\n  FROM t1\n       JOIN\n       t2\n       ON  t1.id = t2.id\n           AND "
		onStart := strings.LastIndex(onSQL, "\n") + 1
		l, ok = formatter.LineLayout(onSQL, 0, onStart, alignedOpts)
		require.True(t, ok)
		assert.Equal(t, 7, l.Column)
	})

	t.Run("case_when_and_else", func(t *testing.T) {
		t.Parallel()

		// Simple CASE: ELSE right-aligns to THEN.
		simple := "SELECT CASE\n         WHEN a < 0 THEN 5\n                    ELSE "
		ls := strings.LastIndex(simple, "\n") + 1
		l, ok := formatter.LineLayout(simple, 0, ls, nil)
		require.True(t, ok)
		assert.Equal(t, 20, l.Column)

		// END aligns to CASE.
		endSQL := "SELECT CASE\n         WHEN a < 0 THEN 5\n       END"
		ls = strings.LastIndex(endSQL, "\n") + 1
		l, ok = formatter.LineLayout(endSQL, 0, ls, nil)
		require.True(t, ok)
		assert.Equal(t, 7, l.Column)

		// IndentCaseWhen = false.
		noIndent := formatter.DefaultPrintOptions()
		noIndent.IndentCaseWhen = false
		whenSQL := "SELECT CASE\nWHEN "
		l, ok = formatter.LineLayout(whenSQL, 0, len("SELECT CASE\n"), noIndent)
		require.True(t, ok)
		assert.Equal(t, 7, l.Column)
	})

	t.Run("with_clause_options", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name          string
			indentClause  bool
			indentEntries bool
			wantCTE       int
			wantSelect    int
		}{
			{"both_true", true, true, 2, 4},
			{"clause_only", true, false, 2, 2},
			{"entries_only", false, true, 0, 2},
			{"both_false", false, false, 0, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				opts := formatter.DefaultPrintOptions()
				opts.IndentWithClause = tc.indentClause
				opts.IndentWithEntries = tc.indentEntries

				l, ok := formatter.LineLayout("WITH\n", 0, len("WITH\n"), opts)
				require.True(t, ok)
				assert.Equal(t, tc.wantCTE, l.Column)

				cteBody := "WITH\n" + strings.Repeat(" ", tc.wantCTE) + "a AS (\n"
				l, ok = formatter.LineLayout(cteBody, 0, len(cteBody), opts)
				require.True(t, ok)
				assert.Equal(t, tc.wantSelect, l.Column)

				// Closing ) aligns to CTE entry start.
				closeLine := cteBody + strings.Repeat(" ", tc.wantSelect) + "SELECT 1\n)"
				l, ok = formatter.LineLayout(closeLine, 0, strings.LastIndex(closeLine, "\n")+1, opts)
				require.True(t, ok)
				assert.Equal(t, tc.wantCTE, l.Column)

				// After final ), outer SELECT returns to WITH column 0.
				outerSel := closeLine + "\nSELECT 1"
				l, ok = formatter.LineLayout(outerSel, 0, strings.LastIndex(outerSel, "\n")+1, opts)
				require.True(t, ok)
				assert.Equal(t, 0, l.Column)

				// After ), comma expects another CTE entry at wantCTE.
				nextCTE := closeLine + ",\n"
				l, ok = formatter.LineLayout(nextCTE, 0, len(nextCTE), opts)
				require.True(t, ok)
				assert.Equal(t, tc.wantCTE, l.Column)
			})
		}
	})

	t.Run("procedural_blocks_and_semicolon", func(t *testing.T) {
		t.Parallel()

		sql := "IF x > y THEN\n  SELECT 1;\n  "
		ls := strings.LastIndex(sql, "\n") + 1
		l, ok := formatter.LineLayout(sql, 0, ls, nil)
		require.True(t, ok)
		assert.Equal(t, 2, l.Column)

		elseSQL := "IF x > y THEN\n  SELECT 1;\nELSE"
		ls = strings.LastIndex(elseSQL, "\n") + 1
		l, ok = formatter.LineLayout(elseSQL, 0, ls, nil)
		require.True(t, ok)
		assert.Equal(t, 0, l.Column)

		endIfSQL := "IF x > y THEN\n  SELECT 1;\nEND IF"
		ls = strings.LastIndex(endIfSQL, "\n") + 1
		l, ok = formatter.LineLayout(endIfSQL, 0, ls, nil)
		require.True(t, ok)
		assert.Equal(t, 0, l.Column)

		// Top-level semicolon resets next line to column 0.
		afterSemi := "SELECT 1;\n"
		l, ok = formatter.LineLayout(afterSemi, 0, len(afterSemi), nil)
		require.True(t, ok)
		assert.Equal(t, 0, l.Column)
	})

	t.Run("pipe_and_over", func(t *testing.T) {
		t.Parallel()

		pipeSQL := "FROM t\n|> WHERE a = 1\n|> "
		ls := strings.LastIndex(pipeSQL, "\n") + 1
		l, ok := formatter.LineLayout(pipeSQL, 0, ls, nil)
		require.True(t, ok)
		assert.Equal(t, 0, l.Column)

		indentedPipeSQL := "  FROM t\n|> WHERE a = 1\n|> "
		ls = strings.LastIndex(indentedPipeSQL, "\n") + 1
		l, ok = formatter.LineLayout(indentedPipeSQL, 0, ls, nil)
		require.True(t, ok)
		assert.Equal(t, 2, l.Column)

		overSQL := "SELECT ROW_NUMBER() OVER (\n         PARTITION BY a\n             ORDER BY b"
		ls = strings.LastIndex(overSQL, "\n") + 1
		l, ok = formatter.LineLayout(overSQL, 0, ls, nil)
		require.True(t, ok)
		assert.Equal(t, 13, l.Column)
	})

	t.Run("no_opinion_cases", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name      string
			src       string
			stmtStart int
			lineStart int
		}{
			{"negative_stmt_start", "SELECT 1\n", -1, 5},
			{"line_before_stmt", "SELECT 1\n", 5, 3},
			{"line_past_len", "SELECT 1\n", 0, 99},
			{"first_line_no_code", "SELECT 1", 0, 0},
			{"inside_string", "SELECT '''abc\n", 0, len("SELECT '''abc\n")},
			{"inside_bytes", "SELECT b\"\"\"abc\n", 0, len("SELECT b\"\"\"abc\n")},
			{"inside_block_comment", "SELECT /* abc\n", 0, len("SELECT /* abc\n")},
			{"inside_jinja_tag", "{% if cond\n", 0, len("{% if cond\n")},
			{"inside_jinja_block", "{% if x %}\nSELECT 1", 0, len("{% if x %}\n")},
			{"target_is_comment", "SELECT 1\n-- note", 0, len("SELECT 1\n")},
			{"merge_unmodeled", "MERGE t\nUSING s", 0, len("MERGE t\n")},
			{"match_recognize_unmodeled", "SELECT *\n  FROM t\n       MATCH_RECOGNIZE (\n         PARTITION BY a", 0, len("SELECT *\n  FROM t\n       MATCH_RECOGNIZE (\n")},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				_, ok := formatter.LineLayout(tc.src, tc.stmtStart, tc.lineStart, nil)
				assert.False(t, ok)
			})
		}
	})
}

func TestLineLayoutBound(t *testing.T) {
	t.Parallel()

	tail := "\n  FROM tbl"
	prefix := "SELECT " + strings.Repeat("a,", (formatter.MaxLineLayoutBytes-len("SELECT ")-10)/2)
	under := prefix + "\n" + "  FROM tbl"
	lineStart := len(prefix) + 1
	require.Less(t, lineStart, formatter.MaxLineLayoutBytes)
	require.Greater(t, lineStart, formatter.MaxLineLayoutBytes-32)

	l, ok := formatter.LineLayout(under, 0, lineStart, nil)
	require.True(t, ok)
	assert.Equal(t, 2, l.Column)

	overPrefix := "SELECT " + strings.Repeat("a,", (formatter.MaxLineLayoutBytes-len("SELECT "))/2+4)
	over := overPrefix + tail
	overLineStart := len(overPrefix) + 1
	require.Greater(t, overLineStart, formatter.MaxLineLayoutBytes)

	_, ok = formatter.LineLayout(over, 0, overLineStart, nil)
	assert.False(t, ok)
}

func TestLineLayoutCorpus(t *testing.T) {
	t.Parallel()

	files, err := os.ReadDir("testdata")
	require.NoError(t, err)

	var (
		totalLines       int
		pass1Opinionated int
		pass1NoOpinion   int
		pass1Mismatches  []string
		pass2Eligible    int
		pass2Opinionated int
		pass2NoOpinion   int
		pass2Mismatches  []string
	)

	for _, file := range files {
		if file.IsDir() || path.Ext(file.Name()) != ".toml" {
			continue
		}

		td := MustReadTest(t, path.Join("testdata", file.Name()))
		opts := formatter.DefaultPrintOptions()
		if td.Setup != nil && td.Setup.PrintOptions != nil {
			opts = td.Setup.PrintOptions
		}

		for caseIdx, c := range td.Cases {
			formatted := strings.TrimRight(c.Formatted, "\n")
			if formatted == "" {
				continue
			}

			offset := 0
			lines := strings.Split(formatted, "\n")
			stmtStarts := lineStmtStarts(formatted, len(lines))
			for lineIdx, line := range lines {
				lineStart := offset
				offset += len(line) + 1
				stmtStart := stmtStarts[lineIdx]

				trimmed := strings.TrimLeft(line, " \t")
				if trimmed == "" {
					continue
				}
				actualCol := utf8.RuneCountInString(line[:len(line)-len(trimmed)])

				totalLines++

				// Pass 1: space / first-word case on the formatted line.
				l1, ok1 := formatter.LineLayout(formatted, stmtStart, lineStart, opts)
				if !ok1 {
					pass1NoOpinion++
				} else {
					pass1Opinionated++
					assertStrictlyAscendingContains(t, l1.Stops, l1.Column)
					if l1.Column != actualCol {
						pass1Mismatches = append(pass1Mismatches,
							formatMismatch(file.Name(), caseIdx, lineIdx, actualCol, l1.Column, line))
					}
				}

				// Pass 2: Enter / empty-line case for lines whose first token falls under rule 5.
				if isRule5Line(formatted[lineStart:]) {
					pass2Eligible++
					l2, ok2 := formatter.LineLayout(formatted[:lineStart], stmtStart, lineStart, opts)
					if !ok2 {
						pass2NoOpinion++
					} else {
						pass2Opinionated++
						assertStrictlyAscendingContains(t, l2.Stops, l2.Column)
						if l2.Column != actualCol {
							pass2Mismatches = append(pass2Mismatches,
								formatMismatch(file.Name(), caseIdx, lineIdx, actualCol, l2.Column, line))
						}
					}
				}
			}
		}
	}

	const (
		// Ceilings recorded from the first 0-mismatch passing corpus run
		// (38.33% overall pass 1 including statement-start lines and comments;
		// 49.68% overall pass 2 over Rule 5 lines including statement-start lines).
		maxCorpusPass1NoOpinionPct = 39.0
		maxCorpusPass2NoOpinionPct = 50.5
	)

	noOpPct1 := 100.0 * float64(pass1NoOpinion) / float64(max(1, totalLines))
	noOpPct2 := 100.0 * float64(pass2NoOpinion) / float64(max(1, pass2Eligible))
	t.Logf("Corpus pass 1: total=%d opinionated=%d no_opinion=%d (%.2f%%) mismatches=%d",
		totalLines, pass1Opinionated, pass1NoOpinion, noOpPct1, len(pass1Mismatches))
	t.Logf("Corpus pass 2 (Enter rule 5): eligible=%d opinionated=%d no_opinion=%d (%.2f%%) mismatches=%d",
		pass2Eligible, pass2Opinionated, pass2NoOpinion, noOpPct2, len(pass2Mismatches))

	for i := range min(30, len(pass1Mismatches)) {
		t.Logf("P1 mismatch: %s", pass1Mismatches[i])
	}
	for i := range min(30, len(pass2Mismatches)) {
		t.Logf("P2 mismatch: %s", pass2Mismatches[i])
	}

	assert.Empty(t, pass1Mismatches, "pass 1 (first-word) must have zero wrong columns")
	assert.Empty(t, pass2Mismatches, "pass 2 (Enter) must have zero wrong columns")
	assert.LessOrEqual(t, noOpPct1, maxCorpusPass1NoOpinionPct, "pass 1 no-opinion share exceeded floor")
	assert.LessOrEqual(t, noOpPct2, maxCorpusPass2NoOpinionPct, "pass 2 no-opinion share exceeded floor")
}

func TestLineLayoutNegativeControl(t *testing.T) {
	t.Parallel()

	td := MustReadTest(t, path.Join("testdata", "if.toml"))
	opts := td.Setup.PrintOptions.Clone()
	require.Equal(t, 2, opts.Indentation)
	opts.Indentation = 4

	mismatches := 0
	for _, c := range td.Cases {
		formatted := strings.TrimRight(c.Formatted, "\n")
		offset := 0
		for line := range strings.SplitSeq(formatted, "\n") {
			lineStart := offset
			offset += len(line) + 1
			trimmed := strings.TrimLeft(line, " \t")
			if trimmed == "" {
				continue
			}
			actualCol := utf8.RuneCountInString(line[:len(line)-len(trimmed)])
			if l, ok := formatter.LineLayout(formatted, 0, lineStart, opts); ok && l.Column != actualCol {
				mismatches++
			}
		}
	}

	assert.Positive(t, mismatches, "changing indentation from 2 to 4 must trigger mismatches")
}

func TestLineLayoutAllocIndependence(t *testing.T) {
	makeQuery := func(nCols int) (string, int) {
		var b strings.Builder
		b.WriteString("SELECT ")
		for i := range nCols {
			if i > 0 {
				b.WriteString(",\n       ")
			}
			b.WriteString("column_name_0123456789")
		}
		b.WriteString("\n  FROM my_table\n WHERE ")
		lineStart := strings.LastIndex(b.String(), "\n") + 1
		return b.String(), lineStart
	}

	smallSrc, smallStart := makeQuery(300)   // ~10 KiB
	largeSrc, largeStart := makeQuery(16000) // ~512 KiB
	require.Greater(t, len(smallSrc), 9<<10)
	require.Greater(t, len(largeSrc), 450<<10)

	allocSmall := testing.AllocsPerRun(5, func() {
		l, ok := formatter.LineLayout(smallSrc, 0, smallStart, nil)
		if !ok || l.Column != 1 {
			t.Fatalf("unexpected layout: %+v ok=%v", l, ok)
		}
	})
	allocLarge := testing.AllocsPerRun(5, func() {
		l, ok := formatter.LineLayout(largeSrc, 0, largeStart, nil)
		if !ok || l.Column != 1 {
			t.Fatalf("unexpected layout: %+v ok=%v", l, ok)
		}
	})

	assert.InDelta(t, allocSmall, allocLarge, 0, "allocations must be independent of statement length")
	assert.LessOrEqual(t, allocSmall, 2.0)
}

func BenchmarkLineLayout(b *testing.B) {
	var qb strings.Builder
	qb.WriteString("SELECT ")
	for i := range 320 {
		if i > 0 {
			qb.WriteString(",\n       ")
		}
		qb.WriteString("column_name_0123456789")
	}
	qb.WriteString("\n  FROM my_project.my_dataset.my_table\n WHERE a = 1\n   AND ")
	src10K := qb.String()
	ls10K := strings.LastIndex(src10K, "\n") + 1

	b.Run("10KiB", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			l, ok := formatter.LineLayout(src10K, 0, ls10K, nil)
			if !ok || l.Column != 3 {
				b.Fatalf("unexpected layout: %+v ok=%v", l, ok)
			}
		}
	})

	type corpusTarget struct {
		src       string
		stmtStart int
		lineStart int
		opts      *formatter.PrintOptions
	}

	files, err := os.ReadDir("testdata")
	require.NoError(b, err)

	var targets []corpusTarget
	for _, file := range files {
		if file.IsDir() || path.Ext(file.Name()) != ".toml" {
			continue
		}
		td := MustReadTest(b, path.Join("testdata", file.Name()))
		opts := formatter.DefaultPrintOptions()
		if td.Setup != nil && td.Setup.PrintOptions != nil {
			opts = td.Setup.PrintOptions
		}
		for _, c := range td.Cases {
			formatted := strings.TrimRight(c.Formatted, "\n")
			if formatted == "" {
				continue
			}
			offset := 0
			lines := strings.Split(formatted, "\n")
			stmtStarts := lineStmtStarts(formatted, len(lines))
			for lineIdx, line := range lines {
				lineStart := offset
				offset += len(line) + 1
				if strings.TrimSpace(line) != "" {
					targets = append(targets, corpusTarget{src: formatted, stmtStart: stmtStarts[lineIdx], lineStart: lineStart, opts: opts})
				}
			}
		}
	}

	b.Run("Corpus", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for i := range targets {
				t := &targets[i]
				_, _ = formatter.LineLayout(t.src, t.stmtStart, t.lineStart, t.opts)
			}
		}
	})

	var bb strings.Builder
	bb.WriteString("SELECT ")
	for bb.Len() < formatter.MaxLineLayoutBytes-128 {
		bb.WriteString("col_0123456789,\n       ")
	}
	bb.WriteString("final_col\n  FROM tbl\n WHERE ")
	src1M := bb.String()
	ls1M := strings.LastIndex(src1M, "\n") + 1
	require.Less(b, ls1M, formatter.MaxLineLayoutBytes)

	b.Run("1MiBBound", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			l, ok := formatter.LineLayout(src1M, 0, ls1M, nil)
			if !ok || l.Column != 1 {
				b.Fatalf("unexpected layout: %+v ok=%v", l, ok)
			}
		}
	})
}

func assertStrictlyAscendingContains(tb testing.TB, stops []int, col int) {
	tb.Helper()
	if len(stops) == 0 {
		tb.Fatalf("Stops is empty (Column=%d)", col)
	}
	found := false
	for i, s := range stops {
		if s == col {
			found = true
		}
		if i > 0 && stops[i-1] >= s {
			tb.Fatalf("Stops not strictly ascending: %v", stops)
		}
	}
	if !found {
		tb.Fatalf("Stops %v does not contain Column %d", stops, col)
	}
}

func formatMismatch(file string, caseIdx, lineIdx, want, got int, line string) string {
	return file + " case=" + itoa(caseIdx) + " line=" + itoa(lineIdx) +
		" want=" + itoa(want) + " got=" + itoa(got) + " | " + line
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func isRule5Line(tail string) bool {
	cur := syntax.NewCursor(tail)
	var k1 syntax.TokenKind
	var w1 string
	for {
		tok, ok := cur.Next()
		if !ok || tok.Kind == syntax.TokenNewline {
			break
		}
		if tok.Kind == syntax.TokenWhitespace {
			continue
		}
		if tok.Kind == syntax.TokenComment || tok.Kind == syntax.TokenJinjaComment || tok.Mode != syntax.ModeSQL {
			return false
		}
		k1 = tok.Kind
		w1 = strings.ToUpper(tok.Text(tail))
		break
	}

	if k1 == 0 {
		return false
	}
	if k1 == syntax.TokenOperator && w1 == "|>" {
		return false
	}
	if k1 == syntax.TokenPunct && (w1 == ")" || w1 == "]") {
		return false
	}
	if k1 != syntax.TokenIdent {
		return true
	}

	switch w1 {
	case "FROM", "WHERE", "GROUP", "HAVING", "QUALIFY", "WINDOW", "ORDER", "LIMIT",
		"UNION", "INTERSECT", "EXCEPT", "SET",
		"AND", "OR",
		"END", "ELSE", "ELSEIF", "WHEN", "THEN", "UNTIL", "EXCEPTION",
		"ROWS", "RANGE", "WITH", "VALUES":
		return false
	default:
		return true
	}
}

func lineStmtStarts(src string, nLines int) []int {
	starts := make([]int, nLines)
	curStmtStart := 0
	lineIdx := 0
	lineStart := 0
	needReset := false
	lineHasCode := false

	parenDepth := 0
	blockDepth := 0
	prevWord := ""
	skipEndSuffix := false
	cur := syntax.NewCursor(src)

	for {
		tok, ok := cur.Next()
		if !ok {
			break
		}
		if tok.Kind == syntax.TokenNewline {
			if lineIdx < nLines {
				starts[lineIdx] = curStmtStart
			}
			lineIdx++
			lineStart = int(tok.End)
			lineHasCode = false
			continue
		}
		if tok.Kind == syntax.TokenWhitespace || tok.Kind == syntax.TokenComment || tok.Mode != syntax.ModeSQL {
			continue
		}
		if !lineHasCode {
			lineHasCode = true
			if needReset {
				curStmtStart = lineStart
				needReset = false
			}
		}
		text := tok.Text(src)
		switch tok.Kind {
		case syntax.TokenPunct:
			switch text {
			case "(":
				parenDepth++
			case ")":
				if parenDepth > 0 {
					parenDepth--
				}
			case ";":
				if parenDepth == 0 && blockDepth == 0 {
					needReset = true
				}
			}
			prevWord = text
			skipEndSuffix = false
		case syntax.TokenIdent:
			uw := strings.ToUpper(text)
			if skipEndSuffix {
				skipEndSuffix = false
				if uw == "IF" || uw == "CASE" || uw == "LOOP" || uw == "WHILE" || uw == "FOR" || uw == "REPEAT" {
					prevWord = uw
					continue
				}
			}
			switch uw {
			case "CASE", "LOOP", "WHILE", "REPEAT":
				if parenDepth == 0 && (uw == "CASE" || prevWord == "" || prevWord == ";" || prevWord == "THEN" || prevWord == "ELSE" || prevWord == "BEGIN" || prevWord == "DO" || prevWord == "LOOP" || prevWord == ":") {
					blockDepth++
				}
			case "BEGIN":
				if parenDepth == 0 {
					blockDepth++
				}
			case "TRANSACTION":
				if prevWord == "BEGIN" && blockDepth > 0 {
					blockDepth--
				}
			case "IF", "FOR":
				if parenDepth == 0 && (prevWord == "" || prevWord == ";" || prevWord == "THEN" || prevWord == "ELSE" || prevWord == "BEGIN" || prevWord == "DO" || prevWord == "LOOP" || prevWord == ":") {
					blockDepth++
				}
			case "END":
				if blockDepth > 0 {
					blockDepth--
					skipEndSuffix = true
				}
			}
			prevWord = uw
		default:
			prevWord = ""
			skipEndSuffix = false
		}
	}
	if lineIdx < nLines {
		starts[lineIdx] = curStmtStart
	}

	return starts
}

func TestLineLayoutPipeLogicalAlignment(t *testing.T) {
	t.Parallel()

	aligned := formatter.DefaultPrintOptions()
	aligned.AlignLogicalWithClauses = true

	unaligned := formatter.DefaultPrintOptions()
	unaligned.AlignLogicalWithClauses = false

	tests := []struct {
		name    string
		src     string
		opts    *formatter.PrintOptions
		wantCol int
	}{
		{
			name:    "pipe WHERE AND aligned",
			src:     "FROM t\n|> WHERE a = 1\n     AND b = 2\n",
			opts:    aligned,
			wantCol: 5,
		},
		{
			name:    "pipe WHERE OR aligned",
			src:     "FROM t\n|> WHERE a = 1\n      OR b = 2\n",
			opts:    aligned,
			wantCol: 6,
		},
		{
			name:    "pipe WHERE AND unaligned",
			src:     "FROM t\n|> WHERE     a = 1\n         AND b = 2\n",
			opts:    unaligned,
			wantCol: 9,
		},
		{
			name:    "pipe JOIN ON AND aligned",
			src:     "FROM t\n|> JOIN s ON  t.a = s.a\n          AND t.b = s.b\n",
			opts:    aligned,
			wantCol: 10,
		},
		{
			name:    "pipe JOIN ON AND unaligned",
			src:     "FROM t\n|> JOIN s ON     t.a = s.a\n             AND t.b = s.b\n",
			opts:    unaligned,
			wantCol: 13,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			trimmed := strings.TrimRight(tc.src, "\n")
			lineStart := strings.LastIndexByte(trimmed, '\n') + 1
			got, ok := formatter.LineLayout(tc.src, 0, lineStart, tc.opts)
			require.True(t, ok)
			assert.Equal(t, tc.wantCol, got.Column)
		})
	}
}

func TestLineLayoutNoCascadeOnPasteOrLogicalOps(t *testing.T) {
	t.Parallel()

	t.Run("repeated_enter_and_paste_does_not_cascade", func(t *testing.T) {
		t.Parallel()

		unaligned := formatter.DefaultPrintOptions()
		unaligned.AlignLogicalWithClauses = false

		cases := []struct {
			name     string
			opts     *formatter.PrintOptions
			seed     string
			pastes   []string
			wantCols []int
		}{
			{
				name:     "where_paste_and_expr_gt_0",
				opts:     formatter.DefaultPrintOptions(),
				seed:     "SELECT *\n  FROM t\n WHERE a > 0",
				pastes:   []string{"and expr > 0", "and expr > 0", "and expr > 0", "and expr > 0"},
				wantCols: []int{7, 7, 7, 7},
			},
			{
				name:     "where_paste_or_expr_gt_0",
				opts:     formatter.DefaultPrintOptions(),
				seed:     "SELECT *\n  FROM t\n WHERE a > 0",
				pastes:   []string{"or expr > 0", "or expr > 0", "or expr > 0"},
				wantCols: []int{7, 7, 7},
			},
			{
				name:     "where_paste_and_newline_expr",
				opts:     formatter.DefaultPrintOptions(),
				seed:     "SELECT *\n  FROM t\n WHERE a > 0",
				pastes:   []string{"and", "expr > 0", "and", "expr > 0", "and", "expr > 0"},
				wantCols: []int{7, 7, 7, 7, 7, 7},
			},
			{
				name:     "where_unaligned_paste_and_expr",
				opts:     unaligned,
				seed:     "SELECT *\n  FROM t\n WHERE a > 0",
				pastes:   []string{"and expr > 0", "and expr > 0", "and expr > 0"},
				wantCols: []int{7, 7, 7},
			},
			{
				name:     "having_paste_and_expr",
				opts:     formatter.DefaultPrintOptions(),
				seed:     "SELECT a\n  FROM t\n GROUP BY a\nHAVING SUM(x) > 0",
				pastes:   []string{"and expr > 0", "and expr > 0", "and expr > 0"},
				wantCols: []int{7, 7, 7},
			},
			{
				name:     "qualify_paste_and_expr",
				opts:     formatter.DefaultPrintOptions(),
				seed:     " SELECT a\n   FROM t\nQUALIFY ROW_NUMBER() OVER (ORDER BY a) > 0",
				pastes:   []string{"and expr > 0", "and expr > 0", "and expr > 0"},
				wantCols: []int{8, 8, 8},
			},
			{
				name:     "join_on_paste_and_expr",
				opts:     formatter.DefaultPrintOptions(),
				seed:     "SELECT *\n  FROM a\n       JOIN b\n       ON a.id = b.id",
				pastes:   []string{"and expr > 0", "and expr > 0", "and expr > 0"},
				wantCols: []int{7, 7, 7},
			},
			{
				name:     "pasted_clauses_do_not_widen_river",
				opts:     formatter.DefaultPrintOptions(),
				seed:     "SELECT *",
				pastes:   []string{"from t", "where a > 0", "and expr > 0", "and expr > 0"},
				wantCols: []int{7, 7, 7, 7},
			},
			{
				name:     "where_multiline_paste_block_repeated",
				opts:     formatter.DefaultPrintOptions(),
				seed:     "SELECT *\n  FROM t\n WHERE a > 0",
				pastes:   []string{"and expr1 > 0\nand expr2 > 0", "and expr3 > 0\nand expr4 > 0", "and expr5 > 0\nand expr6 > 0"},
				wantCols: []int{7, 7, 7},
			},
			{
				name:     "where_multiline_paren_paste_block_repeated",
				opts:     formatter.DefaultPrintOptions(),
				seed:     "SELECT *\n  FROM t\n WHERE a > 0",
				pastes:   []string{"and (\n  expr1\n  + expr2\n) > 0", "and (\n  expr3\n  + expr4\n) > 0", "and (\n  expr5\n  + expr6\n) > 0"},
				wantCols: []int{7, 7, 7},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				var doc strings.Builder
				doc.WriteString(tc.seed)
				gotCols := make([]int, 0, len(tc.pastes))
				for _, pasted := range tc.pastes {
					doc.WriteByte('\n')
					lineStart := doc.Len()
					l, ok := formatter.LineLayout(doc.String(), 0, lineStart, tc.opts)
					require.True(t, ok)
					gotCols = append(gotCols, l.Column)
					doc.WriteString(strings.Repeat(" ", l.Column))
					doc.WriteString(pasted)
				}
				assert.Equal(t, tc.wantCols, gotCols)
			})
		}
	})

	t.Run("join_on_unaligned_and_stays_constant", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.AlignLogicalWithClauses = false

		var doc strings.Builder
		doc.WriteString("SELECT *\n  FROM a\n       JOIN b\n       ON a.id = b.id")
		var gotCols []int
		for range 4 {
			doc.WriteByte('\n')
			lineStart := doc.Len()
			lEnter, ok := formatter.LineLayout(doc.String(), 0, lineStart, opts)
			require.True(t, ok)
			withAnd := doc.String() + strings.Repeat(" ", lEnter.Column) + "AND "
			lAnd, ok := formatter.LineLayout(withAnd, 0, lineStart, opts)
			require.True(t, ok)
			gotCols = append(gotCols, lAnd.Column)
			doc.WriteString(strings.Repeat(" ", lAnd.Column))
			doc.WriteString("AND a.x > 0")
		}
		assert.Equal(t, []int{10, 10, 10, 10}, gotCols)
	})

	t.Run("where_leading_group_or_case_does_not_misanchor_and", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		cases := []struct {
			name    string
			src     string
			wantCol int
		}{
			{
				name:    "inline_paren_gt_0",
				src:     "SELECT *\n  FROM t\n WHERE (a + b + c + d) > 0\n       AND ",
				wantCol: 3,
			},
			{
				name:    "multiline_paren_gt_0",
				src:     "SELECT *\n  FROM t\n WHERE (\n         a + b\n       ) > 0\n       AND ",
				wantCol: 3,
			},
			{
				name:    "case_end_gt_0",
				src:     "SELECT *\n  FROM t\n WHERE CASE WHEN x = 1 THEN 1 ELSE 0 END > 0\n       AND ",
				wantCol: 3,
			},
			{
				name:    "array_literal_gt_0",
				src:     "SELECT *\n  FROM t\n WHERE [1, 2, 3][OFFSET(0)] > 0\n       AND ",
				wantCol: 3,
			},
			{
				name:    "jinja_expr_gt_0",
				src:     "SELECT *\n  FROM t\n WHERE {{ metric_expr }} > 0\n       AND ",
				wantCol: 3,
			},
			{
				name:    "padded_where_paren_preserves_mixed_and_offset",
				src:     "SELECT *\n  FROM t\n WHERE     (a + b + c + d) > 0\n       AND ",
				wantCol: 7,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				lineStart := strings.LastIndexByte(tc.src, '\n') + 1
				got, ok := formatter.LineLayout(tc.src, 0, lineStart, opts)
				require.True(t, ok)
				assert.Equal(t, tc.wantCol, got.Column)
			})
		}
	})

	t.Run("logical_op_still_anchors_same_line_paren_without_ratcheting", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.AlignLogicalWithClauses = false

		// Inside AND (, body indents from col 11 -> 13 and ) closes at 11.
		openParen := "SELECT *\n  FROM t\n WHERE     a = 1\n       AND (\n"
		lBody, ok := formatter.LineLayout(openParen, 0, len(openParen), opts)
		require.True(t, ok)
		assert.Equal(t, 13, lBody.Column)

		closeParen := openParen + "             b = 2\n           )"
		lClose, ok := formatter.LineLayout(closeParen, 0, strings.LastIndexByte(closeParen, '\n')+1, opts)
		require.True(t, ok)
		assert.Equal(t, 11, lClose.Column)

		// After ), Enter returns to the clause operand column (7), not 11.
		afterClose := closeParen + "\n"
		lNext, ok := formatter.LineLayout(afterClose, 0, len(afterClose), opts)
		require.True(t, ok)
		assert.Equal(t, 7, lNext.Column)
	})

	t.Run("multiline_paste_reindented_line_by_line_does_not_drift", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		pastedLines := []string{
			"and (",
			"  expr1",
			"  + expr2",
			") > 0",
			"and expr3 > 0",
		}

		var doc strings.Builder
		doc.WriteString("SELECT *\n  FROM t\n WHERE a > 0")
		var gotCols []int
		for range 2 {
			for _, raw := range pastedLines {
				doc.WriteByte('\n')
				lineStart := doc.Len()
				trimmed := strings.TrimLeft(raw, " \t")
				l, ok := formatter.LineLayout(doc.String()+trimmed, 0, lineStart, opts)
				require.True(t, ok)
				gotCols = append(gotCols, l.Column)
				doc.WriteString(strings.Repeat(" ", l.Column))
				doc.WriteString(trimmed)
			}
		}

		assert.Equal(t, []int{3, 9, 9, 7, 3, 3, 9, 9, 7, 3}, gotCols)
	})

	t.Run("join_on_operator_continuation_uses_on_operand_col", func(t *testing.T) {
		t.Parallel()

		unaligned := formatter.DefaultPrintOptions()
		unaligned.AlignLogicalWithClauses = false

		// Operator continuation stays at onOperandCol (10) instead of falling back to FROM (7).
		opCont := "SELECT *\n  FROM a\n       JOIN b\n       ON a.id = b.id\n          AND expr1\n+ expr2"
		opLineStart := strings.LastIndexByte(opCont, '\n') + 1
		lOp, ok := formatter.LineLayout(opCont, 0, opLineStart, unaligned)
		require.True(t, ok)
		assert.Equal(t, 10, lOp.Column)

		// Control: a following LEFT JOIN still lands at FROM's operandCol (7).
		nextJoin := "SELECT *\n  FROM a\n       JOIN b\n       ON a.id = b.id\nLEFT JOIN c"
		joinLineStart := strings.LastIndexByte(nextJoin, '\n') + 1
		lJoin, ok := formatter.LineLayout(nextJoin, 0, joinLineStart, unaligned)
		require.True(t, ok)
		assert.Equal(t, 7, lJoin.Column)
	})
}
