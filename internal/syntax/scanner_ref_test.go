package syntax

// This file keeps the scanner as it was before the byte-class dispatch
// and the word-at-a-time searches, as refScanner, so tests can compare
// the scanner's tokens and trigger masks with it on any input. Only the
// functions that changed are copied; the rest are shared.

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	refSQLTwoCharOps = map[string]struct{}{
		"|>": {}, "->": {}, "=>": {}, "||": {},
		"<<": {}, ">>": {}, "<>": {}, "!=": {},
		"<=": {}, ">=": {}, "+=": {}, "-=": {},
	}
	refSQLOneCharOps = map[byte]struct{}{
		'+': {}, '-': {}, '*': {}, '/': {}, '%': {},
		'=': {}, '<': {}, '>': {}, '&': {}, '|': {},
		'^': {}, '~': {}, '!': {},
	}
	refSQLPunctChars = map[byte]struct{}{
		'(': {}, ')': {}, '[': {}, ']': {}, '{': {}, '}': {},
		',': {}, '.': {}, ';': {}, ':': {}, '?': {}, '$': {}, '@': {},
	}
	refJinjaTwoCharOps = map[string]struct{}{
		"==": {}, "!=": {}, "<=": {}, ">=": {}, "**": {}, "//": {},
	}
	refJinjaOneCharOps = map[byte]struct{}{
		'|': {}, '~': {}, '+': {}, '-': {}, '*': {},
		'/': {}, '%': {}, '<': {}, '>': {}, '=': {},
	}
	refJinjaPunctChars = map[byte]struct{}{
		'.': {}, ',': {}, '(': {}, ')': {}, '[': {},
		']': {}, '{': {}, '}': {}, ':': {}, ';': {},
	}
)

func refScanWithFlagsSized(src string, n int) ([]Token, TokenTriggerMask) {
	if src == "" {
		return nil, 0
	}

	sc := refScanner{
		src:    src,
		mode:   ModeSQL,
		tokens: make([]Token, 0, max(n, 1)),
	}
	sc.run()

	return sc.tokens, sc.flags
}

func refComputeTriggerMask(src string, tokens []Token) TokenTriggerMask {
	if len(tokens) == 0 || src == "" {
		return 0
	}

	sc := refScanner{
		src:  src,
		mode: ModeSQL,
	}
	for _, tok := range tokens {
		start := max(0, min(int(tok.Start), len(src)))
		end := max(start, min(int(tok.End), len(src)))
		sc.recordTokenFlags(tok.Kind, tok.Mode, start, end)
	}

	return sc.flags
}

type refScanner struct {
	src                string
	pos                int
	mode               ScannerMode
	tokens             []Token
	jinjaBrackets      []byte
	jinjaBracketCounts [3]int
	sawTagKeyword      bool
	pendingRaw         bool

	flags              TokenTriggerMask
	lastSQLWord        sqlWordState
	lastSQLWasSemi     bool
	sawNotInSQL        bool
	legacyBracketDepth int
}

func (s *refScanner) emit(kind TokenKind, mode ScannerMode, start, end int, unclosed bool) {
	s.tokens = append(s.tokens, Token{
		Kind:     kind,
		Mode:     mode,
		Start:    int32(start),
		End:      int32(end),
		Unclosed: unclosed,
	})
	s.recordTokenFlags(kind, mode, start, end)
	s.pos = end
}

func (s *refScanner) recordTokenFlags(kind TokenKind, mode ScannerMode, start, end int) {
	if mode != ModeSQL {
		s.flags |= MaskHasJinja
		if kind == TokenJinjaComment {
			s.flags |= MaskHasComment | refCommentMarkerFlags(s.src[start:end])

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

func (s *refScanner) recordSQLCommentFlags(text string) {
	s.flags |= MaskHasComment | refCommentMarkerFlags(text)

	if len(text) > 0 && text[0] == '#' {
		rest := skipHorizSpace(text[1:])
		if hasWordFoldASCII(rest, "legacysql") {
			s.flags |= MaskHasLegacySQL
		} else if hasWordFoldASCII(rest, "standardsql") {
			s.flags |= MaskHasStandardSQL
		}
	}
}

func (s *refScanner) recordSQLOperatorFlags(text string) {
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

func (s *refScanner) recordSQLPunctFlags(text string) {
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

func (s *refScanner) recordSQLIdentFlags(word string) {
	s.lastSQLWasSemi = false
	mask, nextWord := refClassifySQLIdent(word, s.lastSQLWord, s.flags.Has(MaskHasJinja) && s.sawNotInSQL)
	s.flags |= mask
	if nextWord == sqlWordNot {
		s.sawNotInSQL = true
	}
	s.lastSQLWord = nextWord
}

func refClassifySQLIdent(word string, prev sqlWordState, sawNotWithJinja bool) (TokenTriggerMask, sqlWordState) {
	if stateMask, nextWord, handled := refClassifyStatefulSQLIdent(word, prev, sawNotWithJinja); handled {
		return stateMask, nextWord
	}

	if len(word) >= len(sqlIdentTriggersByLen) {
		return 0, sqlWordNone
	}

	candidates := sqlIdentTriggersByLen[len(word)]
	if len(candidates) == 0 {
		return 0, sqlWordNone
	}

	first := toLowerASCII(word[0])
	for _, c := range candidates {
		if c.lower[0] == first && equalFoldASCII(word, c.lower) {
			return c.mask, sqlWordNone
		}
	}

	return 0, sqlWordNone
}

func refClassifyStatefulSQLIdent(word string, prev sqlWordState, sawNotWithJinja bool) (TokenTriggerMask, sqlWordState, bool) {
	switch len(word) {
	case 2:
		if equalFoldASCII(word, "ai") {
			return 0, sqlWordAI, true
		}
		if equalFoldASCII(word, "ml") {
			return 0, sqlWordML, true
		}
		if equalFoldASCII(word, "in") {
			if prev == sqlWordNot || sawNotWithJinja {
				return MaskHasNotIn, sqlWordNone, true
			}

			return 0, sqlWordNone, true
		}
	case 3:
		if equalFoldASCII(word, "not") {
			return 0, sqlWordNot, true
		}
	case 5:
		if prev == sqlWordProperty && equalFoldASCII(word, "graph") {
			return MaskHasGraph, sqlWordNone, true
		}
	case 8:
		if equalFoldASCII(word, "property") {
			return 0, sqlWordProperty, true
		}
	default:
	}

	return 0, sqlWordNone, false
}

func (s *refScanner) run() {
	for s.pos < len(s.src) {
		s.step()
	}
}

func (s *refScanner) step() {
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

func (s *refScanner) scanSQL() {
	if s.tryScanTrivia(ModeSQL) {
		return
	}
	if s.tryScanSQLComment() {
		return
	}
	if s.tryScanSQLJinja() {
		return
	}
	if s.tryScanSQLLiteral() {
		return
	}
	s.scanSQLSymbol()
}

func (s *refScanner) tryScanTrivia(mode ScannerMode) bool {
	if s.pos == 0 && strings.HasPrefix(s.src, UTF8BOM) {
		s.emit(TokenWhitespace, mode, 0, len(UTF8BOM), false)

		return true
	}

	b := s.src[s.pos]
	isSpace := isHorizSpace
	if mode == ModeSQL {
		isSpace = isSQLHorizSpace
	}
	if isSpace(b) {
		end := s.pos + 1
		for end < len(s.src) && isSpace(s.src[end]) {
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

func (s *refScanner) tryScanSQLComment() bool {
	b := s.src[s.pos]
	if b == '#' || hasPrefixAt(s.src, s.pos, "--") || hasPrefixAt(s.src, s.pos, "//") {
		end := s.pos + 1
		if b != '#' {
			end = s.pos + 2
		}
		for end < len(s.src) && s.src[end] != '\r' && s.src[end] != '\n' {
			end++
		}
		s.emit(TokenComment, ModeSQL, s.pos, end, false)

		return true
	}
	if hasPrefixAt(s.src, s.pos, "/*") {
		closeIdx := strings.Index(s.src[s.pos+2:], "*/")
		if closeIdx < 0 {
			s.emit(TokenComment, ModeSQL, s.pos, len(s.src), true)
		} else {
			s.emit(TokenComment, ModeSQL, s.pos, s.pos+2+closeIdx+2, false)
		}

		return true
	}

	return false
}

func (s *refScanner) tryScanSQLJinja() bool {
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

func (s *refScanner) scanJinjaComment() {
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

func (s *refScanner) tryScanSQLLiteral() bool {
	if prefixLen, isBytes, ok := matchSQLStringPrefix(s.src, s.pos); ok {
		s.scanSQLQuoted(prefixLen, isBytes)

		return true
	}
	b := s.src[s.pos]
	if b == '`' {
		s.scanSQLBacktick()

		return true
	}
	if b == '@' {
		s.scanSQLSigil()

		return true
	}
	if isDigit(b) {
		if s.followsPathDot() {
			end := s.pos + 1
			for end < len(s.src) && refIsASCIIIdentCont(s.src[end]) {
				end++
			}
			s.emit(TokenIdent, ModeSQL, s.pos, end, false)

			return true
		}
		s.scanSQLNumber()

		return true
	}
	if b == '.' && s.pos+1 < len(s.src) && isDigit(s.src[s.pos+1]) && !s.dotFollowsPathAnchor() {
		s.scanSQLNumber()

		return true
	}
	if refIsASCIIIdentStart(b) {
		end := s.pos + 1
		for end < len(s.src) && refIsASCIIIdentCont(s.src[end]) {
			end++
		}
		s.emit(TokenIdent, ModeSQL, s.pos, end, false)

		return true
	}

	return false
}

func (s *refScanner) followsPathDot() bool {
	if len(s.tokens) < 2 {
		return false
	}
	dot := s.tokens[len(s.tokens)-1]
	if dot.Kind != TokenPunct || int(dot.End) != s.pos || s.src[dot.Start] != '.' {
		return false
	}
	anchor := s.tokens[len(s.tokens)-2]

	return isPathAnchorToken(s.src, anchor, int(dot.Start))
}

func (s *refScanner) dotFollowsPathAnchor() bool {
	if len(s.tokens) == 0 {
		return false
	}

	return isPathAnchorToken(s.src, s.tokens[len(s.tokens)-1], s.pos)
}

func (s *refScanner) scanSQLQuoted(prefixLen int, isBytes bool) {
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

func (s *refScanner) scanSQLBacktick() {
	end, unclosed := scanSingleLineQuoted(s.src, s.pos+1, '`')
	s.emit(TokenBacktickIdent, ModeSQL, s.pos, end, unclosed)
}

func (s *refScanner) scanSQLSigil() {
	if s.pos+1 < len(s.src) && s.src[s.pos+1] == '@' {
		if s.pos+2 < len(s.src) && refIsASCIIIdentStart(s.src[s.pos+2]) {
			end := s.pos + 3
			for end < len(s.src) && refIsASCIIIdentCont(s.src[end]) {
				end++
			}
			s.emit(TokenSysVar, ModeSQL, s.pos, end, false)

			return
		}
		s.emit(TokenSysVar, ModeSQL, s.pos, s.pos+2, true)

		return
	}

	if s.pos+1 < len(s.src) && refIsASCIIIdentStart(s.src[s.pos+1]) {
		end := s.pos + 2
		for end < len(s.src) && refIsASCIIIdentCont(s.src[end]) {
			end++
		}
		s.emit(TokenParam, ModeSQL, s.pos, end, false)

		return
	}

	s.emit(TokenPunct, ModeSQL, s.pos, s.pos+1, false)
}

func (s *refScanner) scanSQLNumber() {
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

func (s *refScanner) scanSQLSymbol() {
	if s.pos+2 <= len(s.src) {
		if _, ok := refSQLTwoCharOps[s.src[s.pos:s.pos+2]]; ok {
			s.emit(TokenOperator, ModeSQL, s.pos, s.pos+2, false)

			return
		}
	}

	b := s.src[s.pos]
	if _, ok := refSQLOneCharOps[b]; ok {
		s.emit(TokenOperator, ModeSQL, s.pos, s.pos+1, false)

		return
	}
	if _, ok := refSQLPunctChars[b]; ok {
		s.emit(TokenPunct, ModeSQL, s.pos, s.pos+1, false)

		return
	}

	_, size := utf8.DecodeRuneInString(s.src[s.pos:])
	if size < 1 {
		size = 1
	}
	s.emit(TokenInvalid, ModeSQL, s.pos, s.pos+size, false)
}

func (s *refScanner) scanJinjaInner(isExpr bool) {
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

func (s *refScanner) tryScanJinjaClose(isExpr bool) bool {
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

func (s *refScanner) scanJinjaNumber() {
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

func (s *refScanner) tryScanJinjaIdent() bool {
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

func (s *refScanner) scanJinjaSymbol() {
	if s.pos+2 <= len(s.src) {
		if _, ok := refJinjaTwoCharOps[s.src[s.pos:s.pos+2]]; ok {
			s.emit(TokenJinjaOperator, s.mode, s.pos, s.pos+2, false)

			return
		}
	}

	b := s.src[s.pos]
	if _, ok := refJinjaOneCharOps[b]; ok {
		s.emit(TokenJinjaOperator, s.mode, s.pos, s.pos+1, false)

		return
	}
	if _, ok := refJinjaPunctChars[b]; ok {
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

func (s *refScanner) popJinjaBracketsTo(idx int) {
	for _, popped := range s.jinjaBrackets[idx:] {
		if slot := bracketSlot(popped); slot >= 0 {
			s.jinjaBracketCounts[slot]--
		}
	}
	s.jinjaBrackets = s.jinjaBrackets[:idx]
}

func (s *refScanner) updateJinjaBrackets(b byte) {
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

func (s *refScanner) scanJinjaRaw() {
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

func refIsASCIIIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func refIsASCIIIdentCont(b byte) bool {
	return refIsASCIIIdentStart(b) || isDigit(b)
}

func refContainsFoldASCII(haystack, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 || len(haystack) < n {
		return false
	}

	first := lowerNeedle[0]
	limit := len(haystack) - n
	for i := 0; i <= limit; i++ {
		if toLowerASCII(haystack[i]) == first && equalFoldASCII(haystack[i:i+n], lowerNeedle) {
			return true
		}
	}

	return false
}

func refContainsNoqaMarker(text string) bool {
	return refContainsFoldASCII(text, "noqa") || refContainsFoldASCII(text, "bqlint:")
}

func refCommentMarkerFlags(text string) TokenTriggerMask {
	var m TokenTriggerMask
	if refContainsNoqaMarker(text) {
		m |= MaskHasNoqa
	}

	if refContainsFoldASCII(text, "bqlang:") {
		m |= MaskHasDirective
	}

	return m
}
