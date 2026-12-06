package syntax

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

// ScannerMode identifies the active lexical state when a token was scanned.
type ScannerMode uint8

const (
	// ModeSQL indicates standard GoogleSQL / bqlang lexing mode.
	ModeSQL ScannerMode = iota
	// ModeJinjaExpr indicates lexing inside {{ ... }}.
	ModeJinjaExpr
	// ModeJinjaTag indicates lexing inside {% ... %}.
	ModeJinjaTag
	// ModeJinjaRaw indicates verbatim lexing inside {% raw %} ... {% endraw %}.
	ModeJinjaRaw
	// ModeJinjaComment indicates lexing a {# ... #} comment.
	ModeJinjaComment
)

var scannerModeNames = [...]string{
	ModeSQL:          "sql",
	ModeJinjaExpr:    "jinja_expr",
	ModeJinjaTag:     "jinja_tag",
	ModeJinjaRaw:     "jinja_raw",
	ModeJinjaComment: "jinja_comment",
}

// String returns the human-readable name of m.
func (m ScannerMode) String() string {
	if int(m) < len(scannerModeNames) {
		return scannerModeNames[m]
	}

	return "unknown"
}

// TokenKind classifies a lexical token emitted by Scan.
type TokenKind uint8

const (
	// TokenInvalid represents an unrecognized byte or invalid UTF-8 sequence.
	TokenInvalid TokenKind = iota
	// TokenWhitespace represents horizontal whitespace (' ', '\t', '\v', '\f',
	// and in SQL mode also '\b', which the GoogleSQL lexer skips).
	TokenWhitespace
	// TokenNewline represents a line terminator ("\r\n", "\n", or "\r").
	TokenNewline
	// TokenComment represents a SQL line or block comment (--, #, //, /* ... */).
	TokenComment
	// TokenIdent represents an unquoted SQL identifier or keyword.
	TokenIdent
	// TokenBacktickIdent represents a backtick-quoted SQL identifier (`...`).
	TokenBacktickIdent
	// TokenString represents a SQL single-, double-, or triple-quoted string literal.
	TokenString
	// TokenBytes represents a SQL bytes literal (b'...', rb'...', br'...').
	TokenBytes
	// TokenNumber represents a SQL numeric or hex literal.
	TokenNumber
	// TokenParam represents a named query parameter (@name).
	TokenParam
	// TokenSysVar represents a BigQuery system variable sigil (@@name or bare @@).
	TokenSysVar
	// TokenOperator represents a SQL operator (|>, ->, =>, ||, +, -, etc.).
	TokenOperator
	// TokenPunct represents SQL punctuation ((, ), [, ], {, }, ,, ., ;, :, ?, $, @).
	TokenPunct

	// TokenJinjaComment represents a Jinja2 comment ({# ... #}).
	TokenJinjaComment
	// TokenJinjaExprOpen represents {{, {{-, or {{+.
	TokenJinjaExprOpen
	// TokenJinjaExprClose represents }} or -}}.
	TokenJinjaExprClose
	// TokenJinjaBlockOpen represents {%, {%-, or {%+.
	TokenJinjaBlockOpen
	// TokenJinjaBlockClose represents %}, -%}, or +%}.
	TokenJinjaBlockClose
	// TokenJinjaTagKeyword represents the leading tag keyword inside {% ... %}.
	TokenJinjaTagKeyword
	// TokenJinjaKeyword represents a Jinja2 expression keyword (in, not, and, or, etc.).
	TokenJinjaKeyword
	// TokenJinjaIdent represents an identifier inside {{ ... }} or {% ... %}.
	TokenJinjaIdent
	// TokenJinjaString represents a string literal inside {{ ... }} or {% ... %}.
	TokenJinjaString
	// TokenJinjaNumber represents a numeric literal inside {{ ... }} or {% ... %}.
	TokenJinjaNumber
	// TokenJinjaOperator represents an operator inside {{ ... }} or {% ... %}.
	TokenJinjaOperator
	// TokenJinjaPunct represents punctuation inside {{ ... }} or {% ... %}.
	TokenJinjaPunct
	// TokenJinjaRawBody represents verbatim content inside {% raw %} ... {% endraw %}.
	TokenJinjaRawBody
)

// String returns the human-readable name of k.
func (k TokenKind) String() string {
	switch k {
	case TokenInvalid:
		return "invalid"
	case TokenWhitespace:
		return "whitespace"
	case TokenNewline:
		return "newline"
	case TokenComment:
		return "comment"
	case TokenIdent:
		return "ident"
	case TokenBacktickIdent:
		return "backtick_ident"
	case TokenString:
		return "string"
	case TokenBytes:
		return "bytes"
	case TokenNumber:
		return "number"
	case TokenParam:
		return "param"
	case TokenSysVar:
		return "sysvar"
	case TokenOperator:
		return "operator"
	case TokenPunct:
		return "punct"
	case TokenJinjaComment:
		return "jinja_comment"
	case TokenJinjaExprOpen:
		return "jinja_expr_open"
	case TokenJinjaExprClose:
		return "jinja_expr_close"
	case TokenJinjaBlockOpen:
		return "jinja_block_open"
	case TokenJinjaBlockClose:
		return "jinja_block_close"
	case TokenJinjaTagKeyword:
		return "jinja_tag_keyword"
	case TokenJinjaKeyword:
		return "jinja_keyword"
	case TokenJinjaIdent:
		return "jinja_ident"
	case TokenJinjaString:
		return "jinja_string"
	case TokenJinjaNumber:
		return "jinja_number"
	case TokenJinjaOperator:
		return "jinja_operator"
	case TokenJinjaPunct:
		return "jinja_punct"
	case TokenJinjaRawBody:
		return "jinja_raw_body"
	default:
		return "unknown"
	}
}

// MaxSourceBytes is the largest SQL buffer whose byte spans fit a token.
const MaxSourceBytes = math.MaxInt32

// CheckSourceSize checks external input before allocating or scanning its tokens.
func CheckSourceSize(n int) error {
	if n > MaxSourceBytes {
		return fmt.Errorf("SQL source is %d bytes, maximum is %d", n, MaxSourceBytes)
	}
	return nil
}

// Token represents a non-empty half-open byte slice [Start, End) of source input.
type Token struct {
	Kind     TokenKind
	Mode     ScannerMode
	Unclosed bool
	Start    int32
	End      int32
}

// TokenSize is the storage per token used in memory estimates.
const TokenSize = int(unsafe.Sizeof(Token{}))

// Len returns the byte length of the token.
func (t Token) Len() int {
	return int(t.End) - int(t.Start)
}

// MatchesShifted reports whether shifting t by delta gives other.
func (t Token) MatchesShifted(other Token, delta int) bool {
	return t.Kind == other.Kind && t.Mode == other.Mode && t.Unclosed == other.Unclosed &&
		int(other.Start)-int(t.Start) == delta && int(other.End)-int(t.End) == delta
}

// Text safely slices the token's text from src.
func (t Token) Text(src string) string {
	start := max(0, min(int(t.Start), len(src)))
	end := max(start, min(int(t.End), len(src)))

	return src[start:end]
}

// IsTrivia reports whether t is whitespace, a newline, or any comment.
func (t Token) IsTrivia() bool {
	return t.Kind == TokenWhitespace ||
		t.Kind == TokenNewline ||
		t.Kind == TokenComment ||
		t.Kind == TokenJinjaComment
}

// IsComment reports whether t is a SQL or Jinja2 comment.
func (t Token) IsComment() bool {
	return t.Kind == TokenComment || t.Kind == TokenJinjaComment
}

// IsJinja reports whether t was scanned outside ModeSQL.
func (t Token) IsJinja() bool {
	return t.Mode != ModeSQL
}

// Byte classes of byteClasses. The scanner looks up every byte it reads in
// one 256-entry table instead of chains of comparisons or byte-keyed maps.
const (
	classIdentStart uint8 = 1 << iota // [A-Za-z_]
	classDigit                        // [0-9]
	classSQLSpace                     // horizontal whitespace to GoogleSQL
	classSQLOp                        // a one-byte SQL operator
	classSQLPunct                     // one-byte SQL punctuation
	classJinjaOp                      // a one-byte Jinja operator
	classJinjaPunct                   // one-byte Jinja punctuation

	classIdentCont = classIdentStart | classDigit
)

var byteClasses = buildByteClasses()

func buildByteClasses() [256]uint8 {
	var t [256]uint8

	set := func(class uint8, chars string) {
		for i := range len(chars) {
			t[chars[i]] |= class
		}
	}

	for c := 'a'; c <= 'z'; c++ {
		t[c] |= classIdentStart
		t[c-'a'+'A'] |= classIdentStart
	}

	set(classIdentStart, "_")
	set(classDigit, "0123456789")
	set(classSQLSpace, " \t\v\f\b")
	set(classSQLOp, "+-*/%=<>&|^~!")
	set(classSQLPunct, "()[]{},.;:?$@")
	set(classJinjaOp, "|~+-*/%<>=")
	set(classJinjaPunct, ".,()[]{}:;")

	return t
}

// isSQLTwoCharOp reports whether a followed by b is a two-byte SQL
// operator: |> -> => || << >> <> != <= >= += -=.
func isSQLTwoCharOp(a, b byte) bool {
	switch a {
	case '|':
		return b == '>' || b == '|'
	case '-':
		return b == '>' || b == '='
	case '=':
		return b == '>'
	case '!', '+':
		return b == '='
	case '<':
		return b == '<' || b == '>' || b == '='
	case '>':
		return b == '>' || b == '='
	default:
		return false
	}
}

// isJinjaTwoCharOp reports whether a followed by b is a two-byte Jinja
// operator: == != <= >= ** //.
func isJinjaTwoCharOp(a, b byte) bool {
	switch a {
	case '=', '!', '<', '>':
		return b == '='
	case '*', '/':
		return b == a
	default:
		return false
	}
}

var (
	jinjaTagKeywords = map[string]struct{}{
		"if": {}, "elif": {}, "else": {}, "endif": {},
		"for": {}, "endfor": {}, "set": {}, "endset": {},
		"macro": {}, "endmacro": {}, "call": {}, "endcall": {},
		"do": {}, "raw": {}, "endraw": {}, "block": {}, "endblock": {},
		"extends": {}, "include": {}, "import": {}, "from": {},
		"filter": {}, "endfilter": {}, "with": {}, "endwith": {},
		"break": {}, "continue": {}, "print": {}, "autoescape": {},
		"endautoescape": {}, "trans": {}, "endtrans": {}, "debug": {},
	}
	jinjaExprKeywords = map[string]struct{}{
		"in": {}, "not": {}, "and": {}, "or": {}, "is": {},
		"true": {}, "false": {}, "none": {},
		"True": {}, "False": {}, "None": {},
		"if": {}, "else": {}, "as": {}, "with": {}, "without": {}, "recursive": {},
	}
)

// TokenTriggerMask is a 64-bit bitmask of lexical triggers collected during ScanWithFlags.
type TokenTriggerMask uint64

const (
	// MaskHasJinja indicates any token scanned outside ModeSQL.
	MaskHasJinja TokenTriggerMask = 1 << iota
	// MaskHasComment indicates any SQL or Jinja2 comment token.
	MaskHasComment
	// MaskHasNoqa indicates a case-insensitive "noqa" or "bqlint:" directive in a comment.
	MaskHasNoqa
	// MaskHasSemicolon indicates any ';' punctuation token in ModeSQL.
	MaskHasSemicolon
	// MaskHasConsecutiveSemicolon indicates consecutive ';' tokens in ModeSQL across trivia.
	MaskHasConsecutiveSemicolon
	// MaskHasLegacySQL indicates a #legacySQL pragma comment.
	MaskHasLegacySQL
	// MaskHasStandardSQL indicates a #standardSQL pragma comment.
	MaskHasStandardSQL
	// MaskHasLegacyRef indicates legacy [project:dataset.table] or TABLE_DATE_RANGE/TABLE_QUERY syntax.
	MaskHasLegacyRef

	// MaskHasStar indicates a '*' operator token in ModeSQL.
	MaskHasStar
	// MaskHasNotIn indicates 'NOT' followed by 'IN' in ModeSQL (across trivia or Jinja).
	MaskHasNotIn
	// MaskHasUnnest indicates an 'UNNEST' identifier in ModeSQL.
	MaskHasUnnest
	// MaskHasMerge indicates a 'MERGE' identifier in ModeSQL.
	MaskHasMerge
	// MaskHasRollback indicates a 'ROLLBACK' identifier in ModeSQL.
	MaskHasRollback
	// MaskHasGraph indicates 'GRAPH_TABLE' or 'PROPERTY GRAPH' in ModeSQL.
	MaskHasGraph
	// MaskHasModel indicates a 'MODEL' identifier in ModeSQL.
	MaskHasModel
	// MaskHasML indicates 'ML' followed by '.' in ModeSQL.
	MaskHasML
	// MaskHasAI indicates 'AI' followed by '.' in ModeSQL.
	MaskHasAI
	// MaskHasWith indicates a 'WITH' identifier in ModeSQL.
	MaskHasWith
	// MaskHasCase indicates a 'CASE' identifier in ModeSQL.
	MaskHasCase
	// MaskHasDistinct indicates a 'DISTINCT' identifier in ModeSQL.
	MaskHasDistinct
	// MaskHasJoin indicates a 'JOIN' identifier in ModeSQL.
	MaskHasJoin
	// MaskHasRight indicates a 'RIGHT' identifier in ModeSQL.
	MaskHasRight
	// MaskHasUsing indicates a 'USING' identifier in ModeSQL.
	MaskHasUsing
	// MaskHasSetOp indicates 'UNION', 'INTERSECT', or 'EXCEPT' in ModeSQL.
	MaskHasSetOp
	// MaskHasOrder indicates an 'ORDER' identifier in ModeSQL.
	MaskHasOrder
	// MaskHasLimit indicates a 'LIMIT' identifier in ModeSQL.
	MaskHasLimit
	// MaskHasGroup indicates a 'GROUP' identifier in ModeSQL.
	MaskHasGroup
	// MaskHasNull indicates a 'NULL' identifier in ModeSQL.
	MaskHasNull
	// MaskHasNotEqual indicates '!=' or '<>' in ModeSQL.
	MaskHasNotEqual
	// MaskHasCount indicates a 'COUNT' identifier in ModeSQL.
	MaskHasCount
	// MaskHasIfNull indicates an 'IFNULL' identifier in ModeSQL.
	MaskHasIfNull
	// MaskHasCast indicates a 'CAST' identifier in ModeSQL.
	MaskHasCast
	// MaskHasQualify indicates a 'QUALIFY' identifier in ModeSQL.
	MaskHasQualify
	// MaskHasOver indicates an 'OVER' identifier in ModeSQL.
	MaskHasOver
	// MaskHasPipe indicates a '|>' pipe operator in ModeSQL.
	MaskHasPipe
	// MaskHasDivide indicates a '/' operator in ModeSQL.
	MaskHasDivide
	// MaskHasComma indicates a ',' punctuation token in ModeSQL.
	MaskHasComma
	// MaskHasBacktick indicates a backtick-quoted identifier in ModeSQL.
	MaskHasBacktick
	// MaskHasDDL indicates 'CREATE', 'ALTER', 'DROP', or 'TRUNCATE' in ModeSQL.
	MaskHasDDL
	// MaskHasDML indicates 'INSERT', 'UPDATE', 'DELETE', 'MERGE', or 'TRUNCATE' in ModeSQL.
	MaskHasDML
	// MaskHasLoop indicates 'FOR', 'WHILE', 'LOOP', or 'REPEAT' in ModeSQL.
	MaskHasLoop
	// MaskHasDeclare indicates a 'DECLARE' identifier in ModeSQL.
	MaskHasDeclare
	// MaskHasInfoSchema indicates an 'INFORMATION_SCHEMA' identifier in
	// ModeSQL, bare or inside a backtick-quoted path. A backtick identifier
	// with an escape sequence or a non-ASCII byte also sets it, since either
	// can spell the name once unescaped or Unicode case-folded.
	MaskHasInfoSchema
	// MaskHasWildcardTable indicates a backtick-quoted identifier in ModeSQL
	// that may name a wildcard table: it contains '*' or an escape sequence.
	// GoogleSQL accepts '*' in a table name only inside backticks.
	MaskHasWildcardTable
	// MaskHasDirective indicates a case-insensitive "bqlang:" directive in a comment.
	MaskHasDirective
)

// Has reports whether every bit in flags is set in m (always true when flags == 0).
func (m TokenTriggerMask) Has(flags TokenTriggerMask) bool {
	return (m & flags) == flags
}

// HasAny reports whether at least one bit in flags is set in m.
func (m TokenTriggerMask) HasAny(flags TokenTriggerMask) bool {
	return (m & flags) != 0
}

// Scan tokenizes src in a single resilient pass, returning a gapless partition
// of [0, len(src)] for sources up to MaxSourceBytes, even for malformed or
// unclosed constructs. Larger buffers return no tokens. Use CheckSourceSize
// at input boundaries to report the limit to callers.
func Scan(src string) []Token {
	toks, _ := ScanWithFlags(src)

	return toks
}

// ScanWithFlags tokenizes src like Scan while accumulating lexical trigger
// flags in a single zero-extra-allocation pass.
func ScanWithFlags(src string) ([]Token, TokenTriggerMask) {
	return ScanWithFlagsSized(src, len(src)/3+4)
}

// CompactTokens returns an exact-sized copy of tokens when its backing array
// holds significant unused trailing capacity, preventing long-lived caches
// from retaining over-allocated scanner slices.
func CompactTokens(tokens []Token) []Token {
	if len(tokens) == 0 {
		return nil
	}

	slack := max(8, len(tokens)/8)
	if cap(tokens) <= len(tokens)+slack {
		return tokens
	}

	out := make([]Token, len(tokens))
	copy(out, tokens)

	return out
}

// ScanWithFlagsSized is ScanWithFlags with room for n tokens reserved up
// front. A caller that rescans an edited text passes about the token count
// of its last scan, so the token slice is allocated once: the default
// reserve of one token per four bytes fits typical SQL, about one token per
// five bytes, but a text of short names and punctuation can hold one per
// two and a half, and then the slice grows and copies itself twice.
func ScanWithFlagsSized(src string, n int) ([]Token, TokenTriggerMask) {
	if len(src) > MaxSourceBytes || src == "" {
		return nil, 0
	}

	sc := scanner{
		src:    src,
		mode:   ModeSQL,
		tokens: make([]Token, 0, max(n, 1)),
	}
	sc.run()

	return sc.tokens, sc.flags
}

// Cursor streams lexical tokens over a SQL source without allocating a token
// slice. Call Next until it returns ok == false.
type Cursor struct {
	sc scanner
}

// NewCursor returns a streaming Cursor positioned at the start of src.
// Sources larger than MaxSourceBytes produce no tokens, matching Scan.
func NewCursor(src string) Cursor {
	pos := 0
	if len(src) > MaxSourceBytes {
		pos = len(src)
	}

	return Cursor{
		sc: scanner{
			src:    src,
			pos:    pos,
			mode:   ModeSQL,
			stream: true,
		},
	}
}

// Next advances the cursor and returns the next lexical token, or false at EOF.
func (c *Cursor) Next() (Token, bool) {
	c.sc.hasLast = false

	for c.sc.pos < len(c.sc.src) && !c.sc.hasLast {
		c.sc.step()
	}

	if c.sc.hasLast {
		return c.sc.prev1, true
	}

	return Token{}, false
}

// Mode returns the scanner's active lexical mode at the current position.
func (c *Cursor) Mode() ScannerMode {
	return c.sc.mode
}

// ComputeTriggerMask reconstructs the lexical TokenTriggerMask for a
// pre-scanned token slice against src without re-tokenizing src.
func ComputeTriggerMask(src string, tokens []Token) TokenTriggerMask {
	if len(tokens) == 0 || src == "" {
		return 0
	}

	sc := scanner{
		src:  src,
		mode: ModeSQL,
	}
	for i := range tokens {
		tok := &tokens[i]
		if tok.Mode == ModeSQL && (tok.Kind == TokenWhitespace || tok.Kind == TokenNewline) {
			continue // sets no flag, as in emit
		}

		start := max(0, min(int(tok.Start), len(src)))
		end := max(start, min(int(tok.End), len(src)))
		sc.recordTokenFlags(tok.Kind, tok.Mode, start, end)
	}

	return sc.flags
}

// TokenAt returns the token containing byte offset (Start <= offset < End) and its index.
func TokenAt(tokens []Token, offset int) (Token, int, bool) {
	if len(tokens) == 0 || offset < 0 {
		return Token{}, -1, false
	}

	idx := sort.Search(len(tokens), func(i int) bool {
		return int(tokens[i].End) > offset
	})
	if idx < len(tokens) && int(tokens[idx].Start) <= offset && offset < int(tokens[idx].End) {
		return tokens[idx], idx, true
	}

	return Token{}, -1, false
}

// TokenBefore returns the token containing offset, or the token ending at offset
// when offset equals the end of the token stream.
func TokenBefore(tokens []Token, offset int) (Token, int, bool) {
	if len(tokens) == 0 || offset < 0 {
		return Token{}, -1, false
	}
	if tok, idx, ok := TokenAt(tokens, offset); ok {
		return tok, idx, true
	}
	if offset > 0 {
		if tok, idx, ok := TokenAt(tokens, offset-1); ok {
			return tok, idx, true
		}
	}

	last := tokens[len(tokens)-1]
	if offset >= int(last.End) {
		return last, len(tokens) - 1, true
	}

	return Token{}, -1, false
}

type sqlWordState uint8

const (
	sqlWordNone sqlWordState = iota
	sqlWordNot
	sqlWordAI
	sqlWordML
	sqlWordProperty
)

type scanner struct {
	src                string
	pos                int
	mode               ScannerMode
	tokens             []Token
	jinjaBrackets      []byte
	jinjaBracketCounts [3]int
	sawTagKeyword      bool
	pendingRaw         bool

	stream    bool
	hasLast   bool
	prevCount uint8
	prev1     Token
	prev2     Token

	flags              TokenTriggerMask
	lastSQLWord        sqlWordState
	lastSQLWasSemi     bool
	sawNotInSQL        bool
	legacyBracketDepth int
}

func (s *scanner) emit(kind TokenKind, mode ScannerMode, start, end int, unclosed bool) {
	tok := Token{
		Kind:     kind,
		Mode:     mode,
		Start:    int32(start), //nolint:gosec // bounded by the validated source length
		End:      int32(end),   //nolint:gosec // bounded by the validated source length
		Unclosed: unclosed,
	}
	s.pos = end

	if s.stream {
		s.prev2 = s.prev1
		s.prev1 = tok
		if s.prevCount < 2 {
			s.prevCount++
		}
		s.hasLast = true

		return
	}

	s.tokens = append(s.tokens, tok)

	// SQL whitespace sets no flag; skipping the call matters because
	// about half the tokens of a typical text are whitespace.
	if mode != ModeSQL || kind != TokenWhitespace && kind != TokenNewline {
		s.recordTokenFlags(kind, mode, start, end)
	}
}

func (s *scanner) recordTokenFlags(kind TokenKind, mode ScannerMode, start, end int) {
	if mode != ModeSQL {
		s.flags |= MaskHasJinja
		if kind == TokenJinjaComment {
			s.flags |= MaskHasComment | commentMarkerFlags(s.src[start:end])

			return
		}

		s.lastSQLWord = sqlWordNone
		s.lastSQLWasSemi = false

		return
	}

	switch kind {
	case TokenWhitespace, TokenNewline:
		return
	case TokenComment:
		s.recordSQLCommentFlags(s.src[start:end])

		return
	case TokenBacktickIdent:
		s.flags |= MaskHasBacktick | backtickIdentFlags(s.src[start:end])
	case TokenIdent:
		s.recordSQLIdentFlags(s.src[start:end])

		return
	case TokenOperator:
		s.recordSQLOperatorFlags(s.src[start:end])
	case TokenPunct:
		s.recordSQLPunctFlags(s.src[start:end])

		return
	default:
	}

	s.lastSQLWord = sqlWordNone
	s.lastSQLWasSemi = false
}

func (s *scanner) recordSQLCommentFlags(text string) {
	s.flags |= MaskHasComment | commentMarkerFlags(text)

	if len(text) > 0 && text[0] == '#' {
		rest := skipHorizSpace(text[1:])
		if hasWordFoldASCII(rest, "legacysql") {
			s.flags |= MaskHasLegacySQL
		} else if hasWordFoldASCII(rest, "standardsql") {
			s.flags |= MaskHasStandardSQL
		}
	}
}

// backtickIdentFlags returns the triggers that a backtick-quoted identifier
// sets beyond MaskHasBacktick (see MaskHasInfoSchema, MaskHasWildcardTable,
// MaskHasCount, MaskHasML, MaskHasAI, MaskHasLegacyRef).
func backtickIdentFlags(text string) TokenTriggerMask {
	var m TokenTriggerMask
	hasBackslash := false
	for i := range len(text) {
		switch c := text[i]; {
		case c == '*':
			m |= MaskHasWildcardTable
		case c == '\\':
			m |= MaskHasWildcardTable | MaskHasInfoSchema
			hasBackslash = true
		case c >= utf8.RuneSelf:
			m |= MaskHasInfoSchema
		default:
		}
	}

	if m&MaskHasInfoSchema == 0 && containsFoldASCII(text, "information_schema") {
		m |= MaskHasInfoSchema
	}

	return m | backtickKeywordTrigger(text, hasBackslash)
}

func backtickKeywordTrigger(text string, hasBackslash bool) TokenTriggerMask {
	if len(text) < 2 || text[0] != '`' || text[len(text)-1] != '`' {
		return 0
	}

	inner := text[1 : len(text)-1]
	if hasBackslash {
		if unq, ok := UnquoteBacktick(text); ok {
			inner = unq
		}
	}

	switch len(inner) {
	case 2:
		switch wordKey(inner) {
		case keyAI:
			return MaskHasAI
		case keyML:
			return MaskHasML
		}
	case 5:
		if equalFoldASCII(inner, "count") {
			return MaskHasCount
		}
	case 11:
		if equalFoldASCII(inner, "table_query") {
			return MaskHasLegacyRef
		}
	case 16:
		if equalFoldASCII(inner, "table_date_range") {
			return MaskHasLegacyRef
		}
	case 23:
		if equalFoldASCII(inner, "table_date_range_strict") {
			return MaskHasLegacyRef
		}
	}

	return 0
}

func (s *scanner) recordSQLOperatorFlags(text string) {
	if len(text) == 1 {
		switch text[0] {
		case '*':
			s.flags |= MaskHasStar
		case '/':
			s.flags |= MaskHasDivide
		default:
		}

		return
	}

	switch text {
	case "!=", "<>":
		s.flags |= MaskHasNotEqual
	case "|>":
		s.flags |= MaskHasPipe
	default:
	}
}

func (s *scanner) recordSQLPunctFlags(text string) {
	if len(text) != 1 {
		s.lastSQLWord = sqlWordNone
		s.lastSQLWasSemi = false

		return
	}

	ch := text[0]
	if ch == ';' {
		s.flags |= MaskHasSemicolon
		if s.lastSQLWasSemi {
			s.flags |= MaskHasConsecutiveSemicolon
		}
		s.lastSQLWord = sqlWordNone
		s.lastSQLWasSemi = true

		return
	}

	switch ch {
	case '.':
		if s.legacyBracketDepth > 0 {
			s.flags |= MaskHasLegacyRef
		}
		switch s.lastSQLWord {
		case sqlWordAI:
			s.flags |= MaskHasAI
		case sqlWordML:
			s.flags |= MaskHasML
		default:
		}
	case ',':
		s.flags |= MaskHasComma
	case '[':
		s.legacyBracketDepth++
	case ']':
		if s.legacyBracketDepth > 0 {
			s.legacyBracketDepth--
		}
	case ':':
		if s.legacyBracketDepth > 0 {
			s.flags |= MaskHasLegacyRef
		}
	default:
	}

	s.lastSQLWord = sqlWordNone
	s.lastSQLWasSemi = false
}

func (s *scanner) recordSQLIdentFlags(word string) {
	s.lastSQLWasSemi = false
	mask, nextWord := classifySQLIdent(word, s.lastSQLWord, s.flags.Has(MaskHasJinja) && s.sawNotInSQL)
	s.flags |= mask
	if nextWord == sqlWordNot {
		s.sawNotInSQL = true
	}
	s.lastSQLWord = nextWord
}

type sqlIdentTrigger struct {
	lower string
	mask  TokenTriggerMask
}

var sqlIdentTriggersByLen = [24][]sqlIdentTrigger{
	3: {
		{lower: "for", mask: MaskHasLoop},
	},
	4: {
		{lower: "case", mask: MaskHasCase},
		{lower: "cast", mask: MaskHasCast},
		{lower: "drop", mask: MaskHasDDL},
		{lower: "join", mask: MaskHasJoin},
		{lower: "loop", mask: MaskHasLoop},
		{lower: "null", mask: MaskHasNull},
		{lower: "over", mask: MaskHasOver},
		{lower: "with", mask: MaskHasWith},
	},
	5: {
		{lower: "alter", mask: MaskHasDDL},
		{lower: "count", mask: MaskHasCount},
		{lower: "group", mask: MaskHasGroup},
		{lower: "limit", mask: MaskHasLimit},
		{lower: "merge", mask: MaskHasMerge | MaskHasDML},
		{lower: "model", mask: MaskHasModel},
		{lower: "order", mask: MaskHasOrder},
		{lower: "right", mask: MaskHasRight},
		{lower: "union", mask: MaskHasSetOp},
		{lower: "using", mask: MaskHasUsing},
		{lower: "while", mask: MaskHasLoop},
	},
	6: {
		{lower: "create", mask: MaskHasDDL},
		{lower: "delete", mask: MaskHasDML},
		{lower: "except", mask: MaskHasSetOp},
		{lower: "ifnull", mask: MaskHasIfNull},
		{lower: "insert", mask: MaskHasDML},
		{lower: "repeat", mask: MaskHasLoop},
		{lower: "unnest", mask: MaskHasUnnest},
		{lower: "update", mask: MaskHasDML},
	},
	7: {
		{lower: "qualify", mask: MaskHasQualify},
		{lower: "declare", mask: MaskHasDeclare},
	},
	8: {
		{lower: "distinct", mask: MaskHasDistinct},
		{lower: "rollback", mask: MaskHasRollback},
		{lower: "truncate", mask: MaskHasDDL | MaskHasDML},
	},
	9: {
		{lower: "intersect", mask: MaskHasSetOp},
	},
	11: {
		{lower: "graph_table", mask: MaskHasGraph},
		{lower: "table_query", mask: MaskHasLegacyRef},
	},
	16: {
		{lower: "table_date_range", mask: MaskHasLegacyRef},
	},
	18: {
		{lower: "information_schema", mask: MaskHasInfoSchema},
	},
	23: {
		{lower: "table_date_range_strict", mask: MaskHasLegacyRef},
	},
}

// wordKeyLen is the longest word that wordKey packs.
const wordKeyLen = 8

// wordKey packs word, at most wordKeyLen bytes long, into a little-endian
// word with the ASCII case bit of each byte set. For a key made from
// lower-case ASCII letters, wordKey(word) == wordKey(letters) exactly when
// word equals letters ignoring ASCII case: setting the case bit maps only
// the two cases of a letter to that lower-case letter. Comparing keys
// costs one comparison per candidate instead of a loop over bytes.
func wordKey(word string) uint64 {
	var key uint64
	for i := range len(word) {
		key |= uint64(word[i]|0x20) << (8 * i)
	}

	return key
}

type sqlIdentKeyTrigger struct {
	key  uint64
	mask TokenTriggerMask
}

// sqlIdentKeysByLen holds the triggers of sqlIdentTriggersByLen up to
// wordKeyLen bytes long, by wordKey. Every such trigger is made of letters.
var sqlIdentKeysByLen = buildSQLIdentKeys()

func buildSQLIdentKeys() [wordKeyLen + 1][]sqlIdentKeyTrigger {
	var out [wordKeyLen + 1][]sqlIdentKeyTrigger
	for n := range out {
		for _, t := range sqlIdentTriggersByLen[n] {
			out[n] = append(out[n], sqlIdentKeyTrigger{key: wordKey(t.lower), mask: t.mask})
		}
	}

	return out
}

var (
	keyAI       = wordKey("ai")
	keyML       = wordKey("ml")
	keyIn       = wordKey("in")
	keyNot      = wordKey("not")
	keyGraph    = wordKey("graph")
	keyProperty = wordKey("property")
)

func classifySQLIdent(word string, prev sqlWordState, sawNotWithJinja bool) (TokenTriggerMask, sqlWordState) {
	if len(word) > wordKeyLen {
		return classifyLongSQLIdent(word), sqlWordNone
	}

	key := wordKey(word)
	switch len(word) {
	case 2:
		switch key {
		case keyAI:
			return 0, sqlWordAI
		case keyML:
			return 0, sqlWordML
		case keyIn:
			if prev == sqlWordNot || sawNotWithJinja {
				return MaskHasNotIn, sqlWordNone
			}

			return 0, sqlWordNone
		default:
		}
	case 3:
		if key == keyNot {
			return 0, sqlWordNot
		}
	case 5:
		if prev == sqlWordProperty && key == keyGraph {
			return MaskHasGraph, sqlWordNone
		}
	case wordKeyLen:
		if key == keyProperty {
			return 0, sqlWordProperty
		}
	default:
	}

	for _, c := range sqlIdentKeysByLen[len(word)] {
		if c.key == key {
			return c.mask, sqlWordNone
		}
	}

	return 0, sqlWordNone
}

// classifyLongSQLIdent returns the mask of word, longer than wordKeyLen
// bytes; no stateful word is that long.
func classifyLongSQLIdent(word string) TokenTriggerMask {
	if len(word) >= len(sqlIdentTriggersByLen) {
		return 0
	}

	first := toLowerASCII(word[0])
	for _, c := range sqlIdentTriggersByLen[len(word)] {
		if c.lower[0] == first && equalFoldASCII(word, c.lower) {
			return c.mask
		}
	}

	return 0
}

func (s *scanner) run() {
	for s.pos < len(s.src) {
		s.step()
	}
}

// step scans the next token in the current mode, or leaves a Jinja comment
// for SQL mode.
func (s *scanner) step() {
	switch s.mode {
	case ModeSQL:
		s.scanSQL()
	case ModeJinjaExpr:
		s.scanJinjaInner(true)
	case ModeJinjaTag:
		s.scanJinjaInner(false)
	case ModeJinjaRaw:
		s.scanJinjaRaw()
	case ModeJinjaComment:
		s.mode = ModeSQL
	}
}

// scanSQL scans one SQL-mode token. After trivia it dispatches on the
// first byte, so a token pays only for the checks that byte can start:
// comments, then Jinja delimiters, then literals, then symbols.
func (s *scanner) scanSQL() {
	if s.tryScanTrivia(ModeSQL) {
		return
	}

	switch s.src[s.pos] {
	case '#':
		s.scanSQLLineComment(s.pos + 1)

		return
	case '-':
		if hasPrefixAt(s.src, s.pos, "--") {
			s.scanSQLLineComment(s.pos + 2)

			return
		}
	case '/':
		if hasPrefixAt(s.src, s.pos, "//") {
			s.scanSQLLineComment(s.pos + 2)

			return
		}
		if hasPrefixAt(s.src, s.pos, "/*") {
			s.scanSQLBlockComment()

			return
		}
	case '{':
		if s.tryScanSQLJinja() {
			return
		}
	default:
	}

	if s.tryScanSQLLiteral() {
		return
	}
	s.scanSQLSymbol()
}

// UTF8BOM is the UTF-8 encoded byte order mark. A leading BOM is scanned as
// whitespace and blanked to spaces by ProjectSQL, so byte offsets stay
// stable and the parser never sees it.
const UTF8BOM = "\xEF\xBB\xBF"

func (s *scanner) tryScanTrivia(mode ScannerMode) bool {
	b := s.src[s.pos]
	if b == UTF8BOM[0] && s.pos == 0 && strings.HasPrefix(s.src, UTF8BOM) {
		s.emit(TokenWhitespace, mode, 0, len(UTF8BOM), false)

		return true
	}

	sql := mode == ModeSQL
	if isModeHorizSpace(b, sql) {
		end := s.pos + 1
		for end < len(s.src) && isModeHorizSpace(s.src[end], sql) {
			end++
		}
		s.emit(TokenWhitespace, mode, s.pos, end, false)

		return true
	}
	if b == '\r' || b == '\n' {
		end := s.pos + 1
		if b == '\r' && end < len(s.src) && s.src[end] == '\n' {
			end++
		}
		s.emit(TokenNewline, mode, s.pos, end, false)

		return true
	}

	return false
}

// isModeHorizSpace is isSQLHorizSpace when sql is set and isHorizSpace
// otherwise.
func isModeHorizSpace(b byte, sql bool) bool {
	return byteClasses[b]&classSQLSpace != 0 && (sql || b != '\b')
}

// scanSQLLineComment emits the comment that starts at s.pos and whose
// marker ends at from; the comment runs to the next line terminator.
func (s *scanner) scanSQLLineComment(from int) {
	s.emit(TokenComment, ModeSQL, s.pos, lineEnd(s.src, from), false)
}

func (s *scanner) scanSQLBlockComment() {
	closeIdx := strings.Index(s.src[s.pos+2:], "*/")
	if closeIdx < 0 {
		s.emit(TokenComment, ModeSQL, s.pos, len(s.src), true)
	} else {
		s.emit(TokenComment, ModeSQL, s.pos, s.pos+2+closeIdx+2, false)
	}
}

// lineEnd returns the offset of the first '\r' or '\n' at or after from,
// or len(src). strings.IndexByte compares many bytes per instruction, and
// only the bytes before the first '\n' can hold an earlier '\r'.
func lineEnd(src string, from int) int {
	rest := src[from:]
	n := strings.IndexByte(rest, '\n')
	if n < 0 {
		n = len(rest)
	}
	if r := strings.IndexByte(rest[:n], '\r'); r >= 0 {
		n = r
	}

	return from + n
}

func (s *scanner) tryScanSQLJinja() bool {
	if hasPrefixAt(s.src, s.pos, "{#") {
		s.scanJinjaComment()

		return true
	}
	if hasPrefixAt(s.src, s.pos, "{{") {
		end := s.pos + 2
		if end < len(s.src) && (s.src[end] == '-' || s.src[end] == '+') {
			end++
		}
		s.jinjaBrackets = s.jinjaBrackets[:0]
		s.jinjaBracketCounts = [3]int{}
		s.mode = ModeJinjaExpr
		s.emit(TokenJinjaExprOpen, ModeJinjaExpr, s.pos, end, false)

		return true
	}
	if hasPrefixAt(s.src, s.pos, "{%") {
		end := s.pos + 2
		if end < len(s.src) && (s.src[end] == '-' || s.src[end] == '+') {
			end++
		}
		s.jinjaBrackets = s.jinjaBrackets[:0]
		s.jinjaBracketCounts = [3]int{}
		s.sawTagKeyword = false
		s.pendingRaw = false
		s.mode = ModeJinjaTag
		s.emit(TokenJinjaBlockOpen, ModeJinjaTag, s.pos, end, false)

		return true
	}

	return false
}

func (s *scanner) scanJinjaComment() {
	start := s.pos
	scanFrom := start + 2
	if scanFrom < len(s.src) && (s.src[scanFrom] == '-' || s.src[scanFrom] == '+') {
		scanFrom++
	}
	closeIdx := strings.Index(s.src[scanFrom:], "#}")
	if closeIdx < 0 {
		s.emit(TokenJinjaComment, ModeJinjaComment, start, len(s.src), true)

		return
	}
	s.emit(TokenJinjaComment, ModeJinjaComment, start, scanFrom+closeIdx+2, false)
}

func (s *scanner) tryScanSQLLiteral() bool {
	b := s.src[s.pos]
	switch b {
	case '\'', '"', 'r', 'R', 'b', 'B': // the bytes that can start a string
		if prefixLen, isBytes, ok := matchSQLStringPrefix(s.src, s.pos); ok {
			s.scanSQLQuoted(prefixLen, isBytes)

			return true
		}
	case '`':
		s.scanSQLBacktick()

		return true
	case '@':
		s.scanSQLSigil()

		return true
	case '.':
		if s.pos+1 < len(s.src) && isDigit(s.src[s.pos+1]) && !s.dotFollowsPathAnchor() {
			s.scanSQLNumber()

			return true
		}

		return false
	default:
	}

	class := byteClasses[b]
	if class&classDigit != 0 {
		if s.followsPathDot() {
			s.emit(TokenIdent, ModeSQL, s.pos, identEnd(s.src, s.pos+1), false)

			return true
		}
		s.scanSQLNumber()

		return true
	}
	if class&classIdentStart != 0 {
		s.emit(TokenIdent, ModeSQL, s.pos, identEnd(s.src, s.pos+1), false)

		return true
	}

	return false
}

// identEnd returns the offset of the first byte at or after from that
// cannot continue an ASCII identifier, or len(src).
func identEnd(src string, from int) int {
	for from < len(src) && isASCIIIdentCont(src[from]) {
		from++
	}

	return from
}

func (s *scanner) followsPathDot() bool {
	var dot, anchor Token
	if s.stream {
		if s.prevCount < 2 {
			return false
		}
		dot = s.prev1
		anchor = s.prev2
	} else {
		if len(s.tokens) < 2 {
			return false
		}
		dot = s.tokens[len(s.tokens)-1]
		anchor = s.tokens[len(s.tokens)-2]
	}

	if dot.Kind != TokenPunct || int(dot.End) != s.pos || s.src[dot.Start] != '.' {
		return false
	}

	return isPathAnchorToken(s.src, anchor, int(dot.Start))
}

func (s *scanner) dotFollowsPathAnchor() bool {
	var prev Token
	if s.stream {
		if s.prevCount == 0 {
			return false
		}
		prev = s.prev1
	} else {
		if len(s.tokens) == 0 {
			return false
		}
		prev = s.tokens[len(s.tokens)-1]
	}

	return isPathAnchorToken(s.src, prev, s.pos)
}

func isPathAnchorToken(src string, tok Token, expectedEnd int) bool {
	if int(tok.End) != expectedEnd {
		return false
	}
	switch tok.Kind {
	case TokenIdent, TokenBacktickIdent, TokenSysVar, TokenParam, TokenJinjaExprClose:
		return true
	case TokenPunct:
		ch := src[tok.Start]
		return ch == ']' || ch == ')'
	default:
		return false
	}
}

func (s *scanner) scanSQLQuoted(prefixLen int, isBytes bool) {
	kind := TokenString
	if isBytes {
		kind = TokenBytes
	}

	quotePos := s.pos + prefixLen
	quote := s.src[quotePos]
	if quotePos+2 < len(s.src) && s.src[quotePos+1] == quote && s.src[quotePos+2] == quote {
		end, unclosed := scanTripleQuoted(s.src, quotePos+3, quote)
		s.emit(kind, ModeSQL, s.pos, end, unclosed)

		return
	}

	end, unclosed := scanSingleLineQuoted(s.src, quotePos+1, quote)
	s.emit(kind, ModeSQL, s.pos, end, unclosed)
}

func (s *scanner) scanSQLBacktick() {
	end, unclosed := scanSingleLineQuoted(s.src, s.pos+1, '`')
	s.emit(TokenBacktickIdent, ModeSQL, s.pos, end, unclosed)
}

func (s *scanner) scanSQLSigil() {
	if s.pos+1 < len(s.src) && s.src[s.pos+1] == '@' {
		if s.pos+2 < len(s.src) && isASCIIIdentStart(s.src[s.pos+2]) {
			s.emit(TokenSysVar, ModeSQL, s.pos, identEnd(s.src, s.pos+3), false)

			return
		}
		s.emit(TokenSysVar, ModeSQL, s.pos, s.pos+2, true)

		return
	}

	if s.pos+1 < len(s.src) && isASCIIIdentStart(s.src[s.pos+1]) {
		s.emit(TokenParam, ModeSQL, s.pos, identEnd(s.src, s.pos+2), false)

		return
	}

	s.emit(TokenPunct, ModeSQL, s.pos, s.pos+1, false)
}

func (s *scanner) scanSQLNumber() {
	start := s.pos
	if s.src[start] == '0' && start+2 < len(s.src) && (s.src[start+1] == 'x' || s.src[start+1] == 'X') && isHexDigit(s.src[start+2]) {
		end := start + 3
		for end < len(s.src) && isHexDigit(s.src[end]) {
			end++
		}
		s.emit(TokenNumber, ModeSQL, start, end, false)

		return
	}

	end := start
	for end < len(s.src) && isDigit(s.src[end]) {
		end++
	}
	if end < len(s.src) && s.src[end] == '.' && (end+1 >= len(s.src) || s.src[end+1] != '.') {
		end++
		for end < len(s.src) && isDigit(s.src[end]) {
			end++
		}
	}
	end = consumeExponent(s.src, end, false)
	s.emit(TokenNumber, ModeSQL, start, end, false)
}

func (s *scanner) scanSQLSymbol() {
	b := s.src[s.pos]
	if s.pos+1 < len(s.src) && isSQLTwoCharOp(b, s.src[s.pos+1]) {
		s.emit(TokenOperator, ModeSQL, s.pos, s.pos+2, false)

		return
	}

	class := byteClasses[b]
	if class&classSQLOp != 0 {
		s.emit(TokenOperator, ModeSQL, s.pos, s.pos+1, false)

		return
	}
	if class&classSQLPunct != 0 {
		s.emit(TokenPunct, ModeSQL, s.pos, s.pos+1, false)

		return
	}

	_, size := utf8.DecodeRuneInString(s.src[s.pos:])
	if size < 1 {
		size = 1
	}
	s.emit(TokenInvalid, ModeSQL, s.pos, s.pos+size, false)
}

func (s *scanner) scanJinjaInner(isExpr bool) {
	canClose := !isExpr || len(s.jinjaBrackets) == 0 || s.jinjaBrackets[len(s.jinjaBrackets)-1] != '}'
	if canClose && s.tryScanJinjaClose(isExpr) {
		return
	}
	if s.tryScanTrivia(s.mode) {
		return
	}
	b := s.src[s.pos]
	if b == '\'' || b == '"' {
		end, unclosed := scanMultilineJinjaString(s.src, s.pos+1, b)
		s.emit(TokenJinjaString, s.mode, s.pos, end, unclosed)

		return
	}
	if isDigit(b) || (b == '.' && s.pos+1 < len(s.src) && isDigit(s.src[s.pos+1])) {
		s.scanJinjaNumber()

		return
	}
	if s.tryScanJinjaIdent() {
		return
	}
	s.scanJinjaSymbol()
}

func (s *scanner) tryScanJinjaClose(isExpr bool) bool {
	if isExpr {
		var closeLen int
		switch {
		case hasPrefixAt(s.src, s.pos, "-}}"):
			closeLen = 3
		case hasPrefixAt(s.src, s.pos, "}}"):
			closeLen = 2
		default:
			return false
		}
		s.emit(TokenJinjaExprClose, ModeJinjaExpr, s.pos, s.pos+closeLen, false)
		s.mode = ModeSQL

		return true
	}

	var closeLen int
	switch {
	case hasPrefixAt(s.src, s.pos, "-%}"), hasPrefixAt(s.src, s.pos, "+%}"):
		closeLen = 3
	case hasPrefixAt(s.src, s.pos, "%}"):
		closeLen = 2
	default:
		return false
	}
	s.emit(TokenJinjaBlockClose, ModeJinjaTag, s.pos, s.pos+closeLen, false)
	if s.pendingRaw {
		s.pendingRaw = false
		s.mode = ModeJinjaRaw
	} else {
		s.mode = ModeSQL
	}

	return true
}

func (s *scanner) scanJinjaNumber() {
	start := s.pos
	if s.src[start] == '0' && start+2 < len(s.src) {
		if end, ok := scanJinjaPrefixedInt(s.src, start); ok {
			s.emit(TokenJinjaNumber, s.mode, start, end, false)

			return
		}
	}

	end := start
	for end < len(s.src) && (isDigit(s.src[end]) || s.src[end] == '_') {
		end++
	}
	if end < len(s.src) && s.src[end] == '.' && end+1 < len(s.src) && isDigit(s.src[end+1]) {
		end++
		for end < len(s.src) && (isDigit(s.src[end]) || s.src[end] == '_') {
			end++
		}
	}
	end = consumeExponent(s.src, end, true)
	s.emit(TokenJinjaNumber, s.mode, start, end, false)
}

func (s *scanner) tryScanJinjaIdent() bool {
	r, size := utf8.DecodeRuneInString(s.src[s.pos:])
	if r != '_' && !unicode.IsLetter(r) {
		return false
	}

	end := s.pos + size
	for end < len(s.src) {
		nr, nsize := utf8.DecodeRuneInString(s.src[end:])
		if nr != '_' && !unicode.IsLetter(nr) && !unicode.IsDigit(nr) {
			break
		}
		end += nsize
	}

	word := s.src[s.pos:end]
	kind := TokenJinjaIdent
	if s.mode == ModeJinjaTag && !s.sawTagKeyword {
		s.sawTagKeyword = true
		if _, ok := jinjaTagKeywords[word]; ok {
			kind = TokenJinjaTagKeyword
			if word == "raw" {
				s.pendingRaw = true
			}
		} else if _, ok := jinjaExprKeywords[word]; ok {
			kind = TokenJinjaKeyword
		}
	} else if _, ok := jinjaExprKeywords[word]; ok {
		kind = TokenJinjaKeyword
	}

	s.emit(kind, s.mode, s.pos, end, false)

	return true
}

func (s *scanner) scanJinjaSymbol() {
	b := s.src[s.pos]
	if s.pos+1 < len(s.src) && isJinjaTwoCharOp(b, s.src[s.pos+1]) {
		s.emit(TokenJinjaOperator, s.mode, s.pos, s.pos+2, false)

		return
	}

	class := byteClasses[b]
	if class&classJinjaOp != 0 {
		s.emit(TokenJinjaOperator, s.mode, s.pos, s.pos+1, false)

		return
	}
	if class&classJinjaPunct != 0 {
		s.updateJinjaBrackets(b)
		s.emit(TokenJinjaPunct, s.mode, s.pos, s.pos+1, false)

		return
	}

	_, size := utf8.DecodeRuneInString(s.src[s.pos:])
	if size < 1 {
		size = 1
	}
	s.emit(TokenInvalid, s.mode, s.pos, s.pos+size, false)
}

func bracketSlot(b byte) int {
	switch b {
	case ')':
		return 0
	case ']':
		return 1
	case '}':
		return 2
	default:
		return -1
	}
}

func (s *scanner) popJinjaBracketsTo(idx int) {
	for _, popped := range s.jinjaBrackets[idx:] {
		if slot := bracketSlot(popped); slot >= 0 {
			s.jinjaBracketCounts[slot]--
		}
	}
	s.jinjaBrackets = s.jinjaBrackets[:idx]
}

func (s *scanner) updateJinjaBrackets(b byte) {
	switch b {
	case '(':
		s.jinjaBrackets = append(s.jinjaBrackets, ')')
		s.jinjaBracketCounts[0]++
	case '[':
		s.jinjaBrackets = append(s.jinjaBrackets, ']')
		s.jinjaBracketCounts[1]++
	case '{':
		s.jinjaBrackets = append(s.jinjaBrackets, '}')
		s.jinjaBracketCounts[2]++
	case ')', ']', '}':
		slot := bracketSlot(b)
		if s.jinjaBracketCounts[slot] == 0 {
			if n := len(s.jinjaBrackets); n > 0 && b != '}' {
				s.popJinjaBracketsTo(n - 1)
			}

			return
		}
		for idx, ch := range slices.Backward(s.jinjaBrackets) {
			if ch == b {
				s.popJinjaBracketsTo(idx)

				return
			}
		}
	default:
	}
}

func (s *scanner) scanJinjaRaw() {
	endRawPos := findEndRawTag(s.src, s.pos)
	if endRawPos < 0 {
		s.emit(TokenJinjaRawBody, ModeJinjaRaw, s.pos, len(s.src), true)

		return
	}
	if endRawPos > s.pos {
		s.emit(TokenJinjaRawBody, ModeJinjaRaw, s.pos, endRawPos, false)
	}
	s.mode = ModeSQL
}

func findEndRawTag(src string, from int) int {
	for idx := from; idx < len(src); {
		rel := strings.Index(src[idx:], "{%")
		if rel < 0 {
			return -1
		}
		tagPos := idx + rel
		cur := tagPos + 2
		if cur < len(src) && (src[cur] == '-' || src[cur] == '+') {
			cur++
		}
		for cur < len(src) && isAnySpace(src[cur]) {
			cur++
		}
		if hasPrefixAt(src, cur, "endraw") {
			afterKW := cur + len("endraw")
			for afterKW < len(src) && isAnySpace(src[afterKW]) {
				afterKW++
			}
			if hasPrefixAt(src, afterKW, "%}") || hasPrefixAt(src, afterKW, "-%}") || hasPrefixAt(src, afterKW, "+%}") {
				return tagPos
			}
		}
		idx = tagPos + 2
	}

	return -1
}

func matchSQLStringPrefix(src string, pos int) (prefixLen int, isBytes, ok bool) {
	b := src[pos]
	if b == '\'' || b == '"' {
		return 0, false, true
	}
	if pos+2 < len(src) && (src[pos+2] == '\'' || src[pos+2] == '"') {
		b0 := toLowerASCII(b)
		b1 := toLowerASCII(src[pos+1])
		if (b0 == 'r' && b1 == 'b') || (b0 == 'b' && b1 == 'r') {
			return 2, true, true
		}
	}
	if pos+1 < len(src) && (src[pos+1] == '\'' || src[pos+1] == '"') {
		switch toLowerASCII(b) {
		case 'r':
			return 1, false, true
		case 'b':
			return 1, true, true
		default:
		}
	}

	return 0, false, false
}

func scanSingleLineQuoted(src string, start int, quote byte) (end int, unclosed bool) {
	for i := start; i < len(src); {
		ch := src[i]
		if ch == '\r' || ch == '\n' {
			return i, true
		}
		if ch == quote {
			return i + 1, false
		}
		if ch == '\\' {
			if i+1 < len(src) && src[i+1] != '\r' && src[i+1] != '\n' {
				i += 2
				continue
			}
			i++
			continue
		}
		i++
	}

	return len(src), true
}

func scanTripleQuoted(src string, start int, quote byte) (end int, unclosed bool) {
	for i := start; i < len(src); {
		ch := src[i]
		if ch == quote && i+2 < len(src) && src[i+1] == quote && src[i+2] == quote {
			return i + 3, false
		}
		if ch == '\\' && i+1 < len(src) {
			i += 2
			continue
		}
		i++
	}

	return len(src), true
}

func scanMultilineJinjaString(src string, start int, quote byte) (end int, unclosed bool) {
	for i := start; i < len(src); {
		ch := src[i]
		if ch == quote {
			return i + 1, false
		}
		if ch == '\\' && i+1 < len(src) {
			i += 2
			continue
		}
		i++
	}

	return len(src), true
}

func scanJinjaPrefixedInt(src string, start int) (int, bool) {
	var valid func(byte) bool
	switch src[start+1] {
	case 'b', 'B':
		valid = func(b byte) bool { return b == '0' || b == '1' }
	case 'o', 'O':
		valid = func(b byte) bool { return b >= '0' && b <= '7' }
	case 'x', 'X':
		valid = isHexDigit
	default:
		return 0, false
	}
	if !valid(src[start+2]) {
		return 0, false
	}
	end := start + 3
	for end < len(src) && (valid(src[end]) || src[end] == '_') {
		end++
	}

	return end, true
}

func consumeExponent(src string, pos int, allowUnderscore bool) int {
	if pos >= len(src) || (src[pos] != 'e' && src[pos] != 'E') {
		return pos
	}
	cur := pos + 1
	if cur < len(src) && (src[cur] == '+' || src[cur] == '-') {
		cur++
	}
	if cur >= len(src) || !isDigit(src[cur]) {
		return pos
	}
	cur++
	for cur < len(src) && (isDigit(src[cur]) || (allowUnderscore && src[cur] == '_')) {
		cur++
	}

	return cur
}

func hasPrefixAt(s string, pos int, prefix string) bool {
	return pos+len(prefix) <= len(s) && s[pos:pos+len(prefix)] == prefix
}

func isHorizSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\v' || b == '\f'
}

// isSQLHorizSpace reports whether b is horizontal whitespace to the
// GoogleSQL lexer, whose whitespace class is [ \n\r\t\b\f\v]: unlike Jinja,
// it also skips backspace (0x08).
func isSQLHorizSpace(b byte) bool {
	return isHorizSpace(b) || b == '\b'
}

func isAnySpace(b byte) bool {
	return isHorizSpace(b) || b == '\r' || b == '\n'
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isHexDigit(b byte) bool {
	return isDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isASCIIIdentStart(b byte) bool {
	return byteClasses[b]&classIdentStart != 0
}

func isASCIIIdentCont(b byte) bool {
	return byteClasses[b]&classIdentCont != 0
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}

	return b
}

func equalFoldASCII(s, lower string) bool {
	if len(s) != len(lower) {
		return false
	}

	for i := range len(lower) {
		if toLowerASCII(s[i]) != lower[i] {
			return false
		}
	}

	return true
}

// ContainsFoldASCII reports whether haystack contains lowerNeedle, a
// lower-case ASCII string, ignoring ASCII case, without allocating:
// strings.Contains(strings.ToUpper(s), ...) copies all of s.
func ContainsFoldASCII(haystack, lowerNeedle string) bool {
	return containsFoldASCII(haystack, lowerNeedle)
}

func containsFoldASCII(haystack, lowerNeedle string) bool {
	n := len(lowerNeedle)
	switch {
	case n == 0 || len(haystack) < n:
		return false
	case n == 1:
		return containsFoldByte(haystack, lowerNeedle[0])
	}

	found, i := containsFoldWords(haystack, lowerNeedle)
	if found {
		return true
	}

	first := lowerNeedle[0]
	for limit := len(haystack) - n; i <= limit; i++ {
		if toLowerASCII(haystack[i]) == first && equalFoldASCII(haystack[i:i+n], lowerNeedle) {
			return true
		}
	}

	return false
}

// containsFoldByte is containsFoldASCII for a one-byte needle.
func containsFoldByte(haystack string, lower byte) bool {
	switch {
	case 'A' <= lower && lower <= 'Z':
		return false // toLowerASCII never returns an upper-case letter
	case 'a' <= lower && lower <= 'z':
		return strings.IndexByte(haystack, lower) >= 0 || strings.IndexByte(haystack, lower-caseBit) >= 0
	default:
		return strings.IndexByte(haystack, lower) >= 0
	}
}

// containsFoldWords looks for lowerNeedle, two or more bytes long, at the
// offsets of haystack it can test eight at a time. It reports whether it
// found the needle, and otherwise the first offset it did not test. Only
// the offsets whose byte matches the needle's first byte and whose next
// byte matches its second are compared with the needle.
func containsFoldWords(haystack, lowerNeedle string) (bool, int) {
	fold0, pattern0 := foldPattern(lowerNeedle[0])
	fold1, pattern1 := foldPattern(lowerNeedle[1])

	n := len(lowerNeedle)
	limit := len(haystack) - n // the last offset where a match can start
	i := 0
	for ; i+9 <= len(haystack) && i <= limit; i += 8 {
		m := swarZeroBytes((load64(haystack, i)|fold0)^pattern0) &
			swarZeroBytes((load64(haystack, i+1)|fold1)^pattern1)
		for ; m != 0; m &= m - 1 {
			j := i + bits.TrailingZeros64(m)/8
			if j <= limit && equalFoldASCII(haystack[j:j+n], lowerNeedle) {
				return true, 0
			}
		}
	}

	return false, i
}

// Word-at-a-time constants: one in each byte, the high bit of each byte,
// and the ASCII case bit of each byte.
const (
	swarOnes  uint64 = 0x0101010101010101
	swarHighs uint64 = 0x8080808080808080
	swarCase  uint64 = 0x2020202020202020
)

// caseBit tells the cases of an ASCII letter apart.
const caseBit = 'a' - 'A'

// foldPattern returns what to OR into a word and the word to XOR it with
// so that exactly the bytes that equal lower ignoring ASCII case become
// zero: for a letter, setting the case bit maps only its two cases to it;
// any other byte matches only itself.
func foldPattern(lower byte) (fold, pattern uint64) {
	if 'a' <= lower && lower <= 'z' {
		fold = swarCase
	}

	return fold, swarOnes * uint64(lower)
}

// swarZeroBytes returns the high bit of each zero byte of v, and no other
// bit: adding 0x7f to the low seven bits of a byte sets its high bit
// unless they are all zero, without a carry into the next byte.
func swarZeroBytes(v uint64) uint64 {
	const low7 = ^swarHighs

	return ^((v&low7 + low7) | v | low7)
}

// load64 returns the eight bytes of s at i as a little-endian word; the
// compiler merges the byte loads into one.
func load64(s string, i int) uint64 {
	s = s[i : i+8]

	return uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
		uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
}

// ContainsDirectiveMarker reports whether text contains a case-insensitive
// "bqlang:" directive marker.
func ContainsDirectiveMarker(text string) bool {
	return (commentMarkerFlags(text) & MaskHasDirective) != 0
}

// containsNoqaMarker reports whether text contains "noqa" or "bqlint:",
// ignoring ASCII case.
func containsNoqaMarker(text string) bool {
	return (commentMarkerFlags(text) & MaskHasNoqa) != 0
}

// commentMarkerFlags reports which directive markers ("noqa", "bqlint:",
// "bqlang:") appear in text, ignoring ASCII case. Comments are about a quarter
// of the bytes of a typical text and every SQL comment is searched, so the
// search makes one pass keyed on the 'q' all three markers hold, a letter rare
// in prose: it finds the 'q' and 'Q' bytes eight at a time, the only bytes that
// setting the case bit maps to 'q', and checks the bytes around each.
func commentMarkerFlags(text string) TokenTriggerMask {
	const both = MaskHasNoqa | MaskHasDirective
	var flags TokenTriggerMask

	i := 0
	for ; i+8 <= len(text); i += 8 {
		for m := swarZeroBytes((load64(text, i) | swarCase) ^ (swarOnes * 'q')); m != 0; m &= m - 1 {
			flags |= markerFlagsAround(text, i+bits.TrailingZeros64(m)/8)
			if flags == both {
				return flags
			}
		}
	}

	for ; i < len(text); i++ {
		if text[i]|0x20 == 'q' {
			flags |= markerFlagsAround(text, i)
			if flags == both {
				return flags
			}
		}
	}

	return flags
}

// markerFlagsAround reports which markers text[q], a 'q' or 'Q', belongs to,
// ignoring ASCII case. It tests the byte before first, which rejects almost
// every 'q' that is not in a marker.
func markerFlagsAround(text string, q int) TokenTriggerMask {
	if q == 0 {
		return 0
	}

	switch text[q-1] | 0x20 {
	case 'o':
		if q >= 2 && hasPrefixFoldASCII(text[q-2:], "noqa") {
			return MaskHasNoqa
		}
	case 'b':
		if hasPrefixFoldASCII(text[q-1:], "bqlint:") {
			return MaskHasNoqa
		}

		if hasPrefixFoldASCII(text[q-1:], "bqlang:") {
			return MaskHasDirective
		}
	default:
	}

	return 0
}

func hasPrefixFoldASCII(s, lowerPrefix string) bool {
	return len(s) >= len(lowerPrefix) && equalFoldASCII(s[:len(lowerPrefix)], lowerPrefix)
}

func hasWordFoldASCII(s, lowerWord string) bool {
	if len(s) < len(lowerWord) || !equalFoldASCII(s[:len(lowerWord)], lowerWord) {
		return false
	}

	return len(s) == len(lowerWord) || !isASCIIIdentCont(s[len(lowerWord)])
}

func skipHorizSpace(s string) string {
	i := 0
	for i < len(s) && isHorizSpace(s[i]) {
		i++
	}

	return s[i:]
}
