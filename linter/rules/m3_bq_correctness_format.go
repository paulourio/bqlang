package rules

import (
	"fmt"
	"strings"
	"sync"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// --- BQL003: format drift (opt-in, CLI-only bqfmt bridge) ---

// bql003MaxLCSCells bounds the line-level LCS table; larger inputs fall back
// to a single hunk spanning the first and last differing lines.
const bql003MaxLCSCells = 4_000_000

var (
	bql003ParserOnce sync.Once
	bql003Parser     *googlesql.ParserOptions
	errBQL003Parser  error
)

func bql003ParserOptions() (*googlesql.ParserOptions, error) {
	bql003ParserOnce.Do(func() {
		bql003Parser, errBQL003Parser = wasm.NewParserOptions()
	})

	return bql003Parser, errBQL003Parser
}

func bql003RuleBinding() RuleBinding {
	return RuleBinding{
		Code:         "BQL003",
		CheckLexical: checkBQL003,
	}
}

// checkBQL003 formats the whole document with bqfmt and reports each differing
// line hunk. Jinja templates and unparsable documents are skipped.
//
// The fix is one all-or-nothing edit set for the whole document, attached to
// the first finding only. The hunks are not independent: bqfmt moves comments
// across lines (a deletion hunk plus an insertion hunk) and reflows blocks
// whose partial application can fail to parse. Per-hunk fixes let the fixer
// apply the Safe insertion while I1 held back the comment-overlapping
// deletion, duplicating the comment on every pass.
func checkBQL003(ctx *LexicalContext) {
	if ctx == nil || strings.TrimSpace(ctx.Source) == "" || ctx.TriggerMask.Has(syntax.MaskHasJinja) {
		return
	}

	formatted, ok := bql003Format(ctx.Source, ctx.PrintOpts)
	if !ok || formatted == ctx.Source {
		return
	}

	hunks := bql003Hunks(ctx.Source, formatted)
	fixes := bql003Fixes(ctx, formatted, hunks)
	for i, h := range hunks {
		f := Finding{
			Code:    "BQL003",
			Span:    syntax.ByteSpan{Start: h.origStart, End: h.origEnd},
			Message: bql003Message(ctx.Source, h),
		}
		if i == 0 {
			f.Fixes = fixes
		}

		ctx.Report(f)
	}
}

// bql003Fixes returns the document-wide fix, or nil when bqfmt does not
// reproduce the document's comments verbatim and in order (a formatter defect
// the fix must not spread). The fix is Safe, unless the document carries
// suppression directives: reformatting moves lines relative to noqa comments
// and can rewrite lines a `noqa: BQL003` exempts, so it is then display-only.
// The linter's I1 still downgrades a Safe fix whose hunks touch comments.
func bql003Fixes(ctx *LexicalContext, formatted string, hunks []bql003Hunk) []FixSpec {
	if len(hunks) == 0 || !bql003CommentsPreserved(ctx.Source, ctx.Tokens, formatted) {
		return nil
	}

	applicability := ApplicabilitySafe
	if ctx.TriggerMask.Has(syntax.MaskHasNoqa) {
		applicability = ApplicabilityDisplayOnly
	}

	edits := make([]EditSpec, len(hunks))
	for i, h := range hunks {
		edits[i] = EditSpec{Start: h.origStart, End: h.origEnd, NewText: h.newText}
	}

	return []FixSpec{{
		Description:   "Apply bqfmt formatting to the document",
		Applicability: applicability,
		Cosmetic:      true,
		Edits:         edits,
	}}
}

// bql003CommentsPreserved reports whether formatted carries exactly the
// comments of src, in the same order, ignoring trailing whitespace.
func bql003CommentsPreserved(src string, srcTokens []syntax.Token, formatted string) bool {
	if srcTokens == nil {
		srcTokens = syntax.Scan(src)
	}

	want := bql003Comments(src, srcTokens)
	got := bql003Comments(formatted, syntax.Scan(formatted))
	if len(want) != len(got) {
		return false
	}

	for i := range want {
		if want[i] != got[i] {
			return false
		}
	}

	return true
}

func bql003Comments(src string, tokens []syntax.Token) []string {
	var out []string
	for _, tok := range tokens {
		if tok.IsComment() {
			out = append(out, strings.TrimRight(tok.Text(src), " \t\r\n"))
		}
	}

	return out
}

func bql003Format(src string, printOpts *formatter.PrintOptions) (string, bool) {
	po, err := bql003ParserOptions()
	if err != nil {
		return "", false
	}

	opts := []formatter.Option{formatter.WithParserOptions(po)}
	if printOpts != nil {
		opts = append(opts, formatter.WithPrintOptions(printOpts))
	}

	formatted, err := wasm.WithLockErr(func() (string, error) {
		return formatter.NewBigQueryFormatter(opts...).Format(src)
	})
	wasm.MaybeNudgeGC()
	if err != nil || formatted == "" {
		return "", false
	}

	return formatted, true
}

func bql003Message(src string, h bql003Hunk) string {
	first := strings.Count(src[:h.origStart], "\n") + 1
	last := first + strings.Count(strings.TrimSuffix(src[h.origStart:h.origEnd], "\n"), "\n")
	if h.origEnd == h.origStart || last <= first {
		return fmt.Sprintf("line %d differs from bqfmt output; run bqfmt or apply the fix", first)
	}

	return fmt.Sprintf("lines %d-%d differ from bqfmt output; run bqfmt or apply the fix", first, last)
}

type bql003Hunk struct {
	origStart int
	origEnd   int
	newText   string
}

// splitLinesKeepEOL splits s into lines that retain their trailing "\n".
func splitLinesKeepEOL(s string) []string {
	var out []string
	for s != "" {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)

			break
		}

		out = append(out, s[:i+1])
		s = s[i+1:]
	}

	return out
}

// bql003Hunks computes line-level replacement hunks turning orig into
// formatted. Applying every hunk reproduces formatted exactly.
func bql003Hunks(orig, formatted string) []bql003Hunk {
	a := splitLinesKeepEOL(orig)
	b := splitLinesKeepEOL(formatted)

	offsets := make([]int, len(a)+1)
	for i, line := range a {
		offsets[i+1] = offsets[i] + len(line)
	}

	pairs := bql003MatchLines(a, b)

	var hunks []bql003Hunk
	ai, bi := 0, 0
	for _, p := range append(pairs, [2]int{len(a), len(b)}) {
		if p[0] > ai || p[1] > bi {
			hunks = append(hunks, bql003Hunk{
				origStart: offsets[ai],
				origEnd:   offsets[p[0]],
				newText:   strings.Join(b[bi:p[1]], ""),
			})
		}

		ai, bi = p[0]+1, p[1]+1
	}

	return hunks
}

// bql003MatchLines returns matched (i, j) line index pairs of an LCS between
// a and b, after trimming the common prefix and suffix.
func bql003MatchLines(a, b []string) [][2]int {
	var pairs [][2]int
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pairs = append(pairs, [2]int{pre, pre})
		pre++
	}

	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}

	midA := a[pre : len(a)-suf]
	midB := b[pre : len(b)-suf]
	if len(midA)*len(midB) <= bql003MaxLCSCells {
		for _, p := range bql003LCS(midA, midB) {
			pairs = append(pairs, [2]int{p[0] + pre, p[1] + pre})
		}
	}

	for k := suf; k > 0; k-- {
		pairs = append(pairs, [2]int{len(a) - k, len(b) - k})
	}

	return pairs
}

func bql003LCS(a, b []string) [][2]int {
	n, m := len(a), len(b)
	if n == 0 || m == 0 {
		return nil
	}

	dp := make([][]int32, n+1)
	for i := range dp {
		dp[i] = make([]int32, m+1)
	}

	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}

	var out [][2]int
	for i, j := 0, 0; i < n && j < m; {
		switch {
		case a[i] == b[j]:
			out = append(out, [2]int{i, j})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			i++
		default:
			j++
		}
	}

	return out
}
