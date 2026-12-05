package rules

import (
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// m3cScriptSpans maps statement-local spans reported by ScriptContext rules to
// original-source spans, reusing pre-scanned tokens and OffsetMap from
// ScriptContext and falling back to lazy projection only when unset.
type m3cScriptSpans struct {
	src     string
	tokens  []syntax.Token
	mask    syntax.TokenTriggerMask
	once    bool
	jinja   bool
	offsets *syntax.OffsetMap
}

func newM3CScriptSpans(ctx *ScriptContext) *m3cScriptSpans {
	if ctx == nil {
		return &m3cScriptSpans{}
	}

	if ctx.OffsetMap != nil {
		return &m3cScriptSpans{
			src:     ctx.Source,
			tokens:  ctx.Tokens,
			mask:    ctx.TriggerMask,
			once:    true,
			jinja:   true,
			offsets: ctx.OffsetMap,
		}
	}

	return &m3cScriptSpans{
		src:    ctx.Source,
		tokens: ctx.Tokens,
		mask:   ctx.TriggerMask,
	}
}

func (m *m3cScriptSpans) init() {
	if m.once {
		return
	}

	m.once = true
	tokens := m.tokens
	mask := m.mask
	if len(tokens) == 0 && m.src != "" {
		tokens, mask = syntax.ScanWithFlags(m.src)
	} else if mask == 0 && len(tokens) > 0 {
		mask = syntax.ComputeTriggerMask(m.src, tokens)
	}

	if !mask.Has(syntax.MaskHasJinja) {
		return
	}

	m.jinja = true
	proj := syntax.ProjectSQL(m.src, tokens)
	m.offsets = proj.OffsetMap
}

// orig maps a statement-local span of st to the original source. contiguous is
// false when the span crosses a Jinja placeholder (fixes must then be withheld).
func (m *m3cScriptSpans) orig(st ScriptStmt, local syntax.ByteSpan) (syntax.ByteSpan, bool) {
	m.init()

	if !m.jinja || m.offsets == nil {
		start := st.ShadowSpan.Start + local.Start
		end := st.ShadowSpan.Start + local.End
		if start < 0 || end > len(m.src) || start > end {
			return st.OrigSpan, false
		}

		return syntax.ByteSpan{Start: start, End: end}, true
	}

	os, oe, contiguous := m.offsets.ShadowRangeToOrig(st.ShadowSpan.Start+local.Start, st.ShadowSpan.Start+local.End)
	if oe < os || os < 0 || oe > len(m.src) {
		return st.OrigSpan, false
	}

	return syntax.ByteSpan{Start: os, End: oe}, contiguous
}

// --- BQC005: Prohibited statement inside a multi-statement transaction ---

var (
	bqc005KindsOnce     sync.Once
	bqc005DDLKinds      map[googlesql.ASTNodeKind]string
	bqc005RelevantKinds [8]uint64
)

// bqc005ProhibitedKinds returns every persistent DDL / export statement kind
// mapped to its human-readable SQL verb (e.g. CREATE MATERIALIZED VIEW).
func bqc005ProhibitedKinds() map[googlesql.ASTNodeKind]string {
	bqc005KindsOnce.Do(func() {
		bqc005DDLKinds = make(map[googlesql.ASTNodeKind]string, 96)
		sqlir.SetKindMask(
			&bqc005RelevantKinds,
			googlesql.ASTNodeKindAstBeginStatement,
			googlesql.ASTNodeKindAstCommitStatement,
			googlesql.ASTNodeKindAstRollbackStatement,
			googlesql.ASTNodeKindAstIfStatement,
			googlesql.ASTNodeKindAstCaseStatement,
			googlesql.ASTNodeKindAstWhileStatement,
			googlesql.ASTNodeKindAstForInStatement,
			googlesql.ASTNodeKindAstExceptionHandler,
			googlesql.ASTNodeKindAstCreateProcedureStatement,
		)
		for k := range googlesql.ASTNodeKindKNumAstNodeKinds {
			name := strings.TrimPrefix(k.String(), "ASTNodeKind")
			name = strings.TrimPrefix(name, "Ast")
			if !strings.HasSuffix(name, "Statement") {
				continue
			}

			base := strings.TrimSuffix(name, "Statement")
			switch {
			case strings.HasPrefix(base, "Create"),
				strings.HasPrefix(base, "Alter"),
				strings.HasPrefix(base, "Drop"),
				base == "Rename",
				base == "Undrop",
				base == "ExportData":
				bqc005DDLKinds[k] = camelToSQLWords(base)
				sqlir.SetKindMask(&bqc005RelevantKinds, k)
			default:
			}
		}
	})

	return bqc005DDLKinds
}

func bqc005StatementRelevant(a *sqlir.FlatAST) bool {
	return ((a.KindPresent[0] & bqc005RelevantKinds[0]) |
		(a.KindPresent[1] & bqc005RelevantKinds[1]) |
		(a.KindPresent[2] & bqc005RelevantKinds[2]) |
		(a.KindPresent[3] & bqc005RelevantKinds[3]) |
		(a.KindPresent[4] & bqc005RelevantKinds[4]) |
		(a.KindPresent[5] & bqc005RelevantKinds[5]) |
		(a.KindPresent[6] & bqc005RelevantKinds[6]) |
		(a.KindPresent[7] & bqc005RelevantKinds[7])) != 0
}

func camelToSQLWords(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && unicode.IsUpper(r) {
			b.WriteByte(' ')
		}

		b.WriteRune(unicode.ToUpper(r))
	}

	return b.String()
}

type bqc005State struct {
	inTx       bool
	tempTables map[string]struct{}
	tempFuncs  map[string]struct{}
}

func checkBQC005(ctx *ScriptContext) {
	if ctx == nil || len(ctx.Statements) == 0 || scriptHasTruncatedAST(ctx.Statements) {
		return
	}

	prohibited := bqc005ProhibitedKinds()
	var (
		spans *m3cScriptSpans
		state bqc005State
	)

	for i := range ctx.Statements {
		st := ctx.Statements[i]
		if st.FlatAST == nil || len(st.FlatAST.Nodes) == 0 || !bqc005StatementRelevant(st.FlatAST) {
			continue
		}

		if spans == nil {
			spans = newM3CScriptSpans(ctx)
		}

		bqc005Walk(ctx, spans, st, prohibited, 0, st.FlatAST.Nodes[0].SubtreeEnd, &state)
	}
}

// bqc005Walk scans statement nodes in [from, to) in source order, tracking the
// open-transaction state across BEGIN TRANSACTION / COMMIT / ROLLBACK.
func bqc005Walk(
	ctx *ScriptContext,
	spans *m3cScriptSpans,
	st ScriptStmt,
	prohibited map[googlesql.ASTNodeKind]string,
	from, to uint32,
	state *bqc005State,
) {
	a := st.FlatAST
	for i := from; i < to; i++ {
		kind := a.Kind(i)
		switch kind {
		case googlesql.ASTNodeKindAstBeginStatement:
			state.inTx = true

			continue
		case googlesql.ASTNodeKindAstCommitStatement, googlesql.ASTNodeKindAstRollbackStatement:
			state.inTx = false

			continue
		case googlesql.ASTNodeKindAstIfStatement:
			bqc005WalkIf(ctx, spans, st, prohibited, i, state)
			i = a.Nodes[i].SubtreeEnd - 1

			continue
		case googlesql.ASTNodeKindAstCaseStatement:
			bqc005WalkCase(ctx, spans, st, prohibited, i, state)
			i = a.Nodes[i].SubtreeEnd - 1

			continue
		case googlesql.ASTNodeKindAstWhileStatement, googlesql.ASTNodeKindAstForInStatement:
			entryInTx := state.inTx
			bqc005Walk(ctx, spans, st, prohibited, i+1, a.Nodes[i].SubtreeEnd, state)
			state.inTx = entryInTx || state.inTx
			i = a.Nodes[i].SubtreeEnd - 1

			continue
		case googlesql.ASTNodeKindAstExceptionHandler:
			entryInTx := state.inTx
			bqc005Walk(ctx, spans, st, prohibited, i+1, a.Nodes[i].SubtreeEnd, state)
			state.inTx = entryInTx
			i = a.Nodes[i].SubtreeEnd - 1

			continue
		default:
		}

		verb, isDDL := prohibited[kind]
		if !isDDL {
			continue
		}

		if !bqc005Allowed(a, i, kind, state) && state.inTx {
			sp, _ := spans.orig(st, nodeSpan(a, i))
			ctx.Report(Finding{
				Code:       "BQC005",
				Span:       sp,
				IsOrigSpan: true,
				Message: bqc005Verb(a, i, kind, verb) +
					" is not supported inside a multi-statement transaction; BigQuery transactions only allow queries, DML, and temporary table or function DDL — move it before BEGIN TRANSACTION or after COMMIT",
			})
		}

		// DDL bodies never run as part of the enclosing transaction; a stored
		// procedure body runs on CALL with its own transaction state.
		if kind == googlesql.ASTNodeKindAstCreateProcedureStatement {
			savedInTx := state.inTx
			state.inTx = false
			bqc005Walk(ctx, spans, st, prohibited, i+1, a.Nodes[i].SubtreeEnd, state)
			state.inTx = savedInTx
		}

		i = a.Nodes[i].SubtreeEnd - 1
	}
}

func bqc005WalkBranch(
	ctx *ScriptContext,
	spans *m3cScriptSpans,
	st ScriptStmt,
	prohibited map[googlesql.ASTNodeKind]string,
	listID uint32,
	entryInTx bool,
	state *bqc005State,
) bool {
	state.inTx = entryInTx
	bqc005Walk(ctx, spans, st, prohibited, listID+1, st.FlatAST.Nodes[listID].SubtreeEnd, state)

	return state.inTx
}

func bqc005WalkIf(
	ctx *ScriptContext,
	spans *m3cScriptSpans,
	st ScriptStmt,
	prohibited map[googlesql.ASTNodeKind]string,
	ifID uint32,
	state *bqc005State,
) {
	a := st.FlatAST
	entryInTx := state.inTx
	anyInTx := false
	directLists := 0

	for c := a.Nodes[ifID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstStatementList:
			directLists++
			anyInTx = bqc005WalkBranch(ctx, spans, st, prohibited, c, entryInTx, state) || anyInTx
		case googlesql.ASTNodeKindAstElseifClauseList:
			for ec := a.Nodes[c].FirstChild; ec != sqlir.InvalidNode; ec = a.Nodes[ec].NextSibling {
				if a.Kind(ec) != googlesql.ASTNodeKindAstElseifClause {
					continue
				}

				if listID := a.ChildByKind(ec, googlesql.ASTNodeKindAstStatementList); listID != sqlir.InvalidNode {
					anyInTx = bqc005WalkBranch(ctx, spans, st, prohibited, listID, entryInTx, state) || anyInTx
				}
			}
		default:
		}
	}

	hasElse := directLists >= 2
	if !hasElse {
		anyInTx = anyInTx || entryInTx
	}

	state.inTx = anyInTx
}

func bqc005WalkCase(
	ctx *ScriptContext,
	spans *m3cScriptSpans,
	st ScriptStmt,
	prohibited map[googlesql.ASTNodeKind]string,
	caseID uint32,
	state *bqc005State,
) {
	a := st.FlatAST
	entryInTx := state.inTx
	anyInTx := false
	hasElse := false

	for c := a.Nodes[caseID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstWhenThenClauseList:
			for wc := a.Nodes[c].FirstChild; wc != sqlir.InvalidNode; wc = a.Nodes[wc].NextSibling {
				if a.Kind(wc) != googlesql.ASTNodeKindAstWhenThenClause {
					continue
				}

				if listID := a.ChildByKind(wc, googlesql.ASTNodeKindAstStatementList); listID != sqlir.InvalidNode {
					anyInTx = bqc005WalkBranch(ctx, spans, st, prohibited, listID, entryInTx, state) || anyInTx
				}
			}
		case googlesql.ASTNodeKindAstStatementList:
			hasElse = true
			anyInTx = bqc005WalkBranch(ctx, spans, st, prohibited, c, entryInTx, state) || anyInTx
		default:
		}
	}

	if !hasElse {
		anyInTx = anyInTx || entryInTx
	}

	state.inTx = anyInTx
}

func bqc005Verb(a *sqlir.FlatAST, id uint32, kind googlesql.ASTNodeKind, verb string) string {
	if kind == googlesql.ASTNodeKindAstDropStatement {
		if obj := strings.TrimSpace(a.Payload(id)); obj != "" {
			return "DROP " + strings.ToUpper(obj)
		}
	}

	return verb
}

// bqc005Allowed records temporary objects and reports whether the DDL
// statement at id is permitted inside a transaction (temporary entities only).
func bqc005Allowed(a *sqlir.FlatAST, id uint32, kind googlesql.ASTNodeKind, state *bqc005State) bool {
	isTemp := a.Nodes[id].Flags&sqlir.FlagTemp != 0
	pathID := a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)

	switch kind {
	case googlesql.ASTNodeKindAstCreateTableStatement:
		parts := a.PathParts(pathID)
		if isTemp || bqc005IsSessionPath(parts) {
			state.tempTables = bqc005RecordName(state.tempTables, parts)

			return true
		}

		return false

	case googlesql.ASTNodeKindAstCreateFunctionStatement:
		if !isTemp {
			return false
		}

		if declID := a.ChildByKind(id, googlesql.ASTNodeKindAstFunctionDeclaration); declID != sqlir.InvalidNode {
			state.tempFuncs = bqc005RecordName(state.tempFuncs, a.PathParts(a.ChildByKind(declID, googlesql.ASTNodeKindAstPathExpression)))
		}

		return true

	case googlesql.ASTNodeKindAstDropStatement:
		obj := strings.ToUpper(strings.TrimSpace(a.Payload(id)))
		parts := a.PathParts(pathID)
		switch obj {
		case "TABLE":
			return bqc005IsSessionPath(parts) || bqc005HasName(state.tempTables, parts)
		case "FUNCTION":
			return bqc005HasName(state.tempFuncs, parts)
		default:
			return false
		}

	case googlesql.ASTNodeKindAstDropFunctionStatement:
		return bqc005HasName(state.tempFuncs, a.PathParts(pathID))

	default:
		return false
	}
}

func bqc005IsSessionPath(parts []string) bool {
	parts = splitQualifiedParts(parts)

	return len(parts) == 2 && strings.EqualFold(parts[0], "_session")
}

func bqc005RecordName(dst map[string]struct{}, parts []string) map[string]struct{} {
	parts = splitQualifiedParts(parts)
	if len(parts) == 0 {
		return dst
	}

	if dst == nil {
		dst = make(map[string]struct{}, 4)
	}

	dst[strings.ToLower(parts[len(parts)-1])] = struct{}{}

	return dst
}

func bqc005HasName(names map[string]struct{}, parts []string) bool {
	parts = splitQualifiedParts(parts)
	if len(parts) == 0 || len(parts) > 2 {
		return false
	}

	if len(parts) == 2 && !strings.EqualFold(parts[0], "_session") {
		return false
	}

	_, ok := names[strings.ToLower(parts[len(parts)-1])]

	return ok
}

// --- BQG004 (script part): unreferenced DECLARE variables ---

type bqg004Decl struct {
	stmt      int
	declNode  uint32
	identNode uint32
	lower     string
	name      string
	multi     bool
}

// bqg004Usage aggregates DECLARE bindings and write-only identifier
// occurrences (declarations, SET targets, EXECUTE ... INTO targets) per
// lower-cased variable name across the whole script.
type bqg004Usage struct {
	decls      []bqg004Decl
	nonUse     map[string]int
	declCount  map[string]int
	hasExecute bool
}

var bqg004RelevantKinds = func() [8]uint64 {
	var mask [8]uint64
	sqlir.SetKindMask(
		&mask,
		googlesql.ASTNodeKindAstVariableDeclaration,
		googlesql.ASTNodeKindAstSingleAssignment,
		googlesql.ASTNodeKindAstAssignmentFromStruct,
		googlesql.ASTNodeKindAstExecuteIntoClause,
		googlesql.ASTNodeKindAstExecuteImmediateStatement,
	)

	return mask
}()

func bqg004StatementRelevant(a *sqlir.FlatAST) bool {
	return ((a.KindPresent[0] & bqg004RelevantKinds[0]) |
		(a.KindPresent[1] & bqg004RelevantKinds[1]) |
		(a.KindPresent[2] & bqg004RelevantKinds[2]) |
		(a.KindPresent[3] & bqg004RelevantKinds[3]) |
		(a.KindPresent[4] & bqg004RelevantKinds[4]) |
		(a.KindPresent[5] & bqg004RelevantKinds[5]) |
		(a.KindPresent[6] & bqg004RelevantKinds[6]) |
		(a.KindPresent[7] & bqg004RelevantKinds[7])) != 0
}

func collectBQG004Usage(ctx *ScriptContext) bqg004Usage {
	u := bqg004Usage{nonUse: make(map[string]int), declCount: make(map[string]int)}
	for si, st := range ctx.Statements {
		if st.FlatAST != nil && bqg004StatementRelevant(st.FlatAST) {
			u.collectStatement(si, st.FlatAST)
		}
	}

	return u
}

func (u *bqg004Usage) countWriteOne(a *sqlir.FlatAST, identID uint32) {
	u.nonUse[strings.ToLower(identValue(a, identID))]++
}

func (u *bqg004Usage) countWrites(a *sqlir.FlatAST, idents []uint32) {
	for _, identID := range idents {
		u.countWriteOne(a, identID)
	}
}

func (u *bqg004Usage) collectStatement(si int, a *sqlir.FlatAST) {
	for i := range a.Nodes {
		id := uint32(i)
		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstVariableDeclaration:
			idents := bqg004ListIdents(a, a.ChildByKind(id, googlesql.ASTNodeKindAstIdentifierList))
			for _, identID := range idents {
				name := identValue(a, identID)
				lower := strings.ToLower(name)
				u.decls = append(u.decls, bqg004Decl{
					stmt: si, declNode: id, identNode: identID, lower: lower, name: name, multi: len(idents) > 1,
				})
				u.declCount[lower]++
				u.nonUse[lower]++
			}

		case googlesql.ASTNodeKindAstSingleAssignment:
			if first := a.Nodes[id].FirstChild; a.Kind(first) == googlesql.ASTNodeKindAstIdentifier {
				u.countWriteOne(a, first)
			}

		case googlesql.ASTNodeKindAstAssignmentFromStruct, googlesql.ASTNodeKindAstExecuteIntoClause:
			u.countWrites(a, bqg004ListIdents(a, a.ChildByKind(id, googlesql.ASTNodeKindAstIdentifierList)))

		case googlesql.ASTNodeKindAstExecuteImmediateStatement:
			u.hasExecute = true

		default:
		}
	}
}

func bqg004HasVariableDecl(stmts []ScriptStmt) bool {
	for i := range stmts {
		if a := stmts[i].FlatAST; a != nil && a.HasKind(googlesql.ASTNodeKindAstVariableDeclaration) {
			return true
		}
	}

	return false
}

func scriptHasTruncatedAST(stmts []ScriptStmt) bool {
	for i := range stmts {
		if stmts[i].FlatAST != nil && stmts[i].FlatAST.Truncated {
			return true
		}
	}

	return false
}

func checkBQG004Script(ctx *ScriptContext) {
	if ctx == nil || len(ctx.Statements) == 0 || scriptHasTruncatedAST(ctx.Statements) || !bqg004HasVariableDecl(ctx.Statements) {
		return
	}

	u := collectBQG004Usage(ctx)
	if len(u.decls) == 0 {
		return
	}

	rawCounts, slotByLower, stringLits := bqg004ScanSource(ctx.Source, ctx.Tokens, u.declCount, u.hasExecute)
	var spans *m3cScriptSpans

	for _, d := range u.decls {
		if rawCounts[slotByLower[d.lower]] > u.nonUse[d.lower] || (u.hasExecute && bqg004MentionedInStrings(stringLits, d.lower)) {
			continue
		}

		if spans == nil {
			spans = newM3CScriptSpans(ctx)
		}

		reportBQG004Declare(ctx, spans, u, d)
	}
}

func reportBQG004Declare(ctx *ScriptContext, spans *m3cScriptSpans, u bqg004Usage, d bqg004Decl) {
	st := ctx.Statements[d.stmt]
	a := st.FlatAST
	sp, _ := spans.orig(st, nodeSpan(a, d.identNode))

	var fixes []FixSpec
	msg := fmt.Sprintf("variable %q is declared but never referenced", d.name)
	if u.nonUse[d.lower] > u.declCount[d.lower] {
		msg = fmt.Sprintf("variable %q is assigned but its value is never read", d.name)
	} else if !d.multi && u.declCount[d.lower] == 1 {
		if fx, ok := bqg004DeclareRemovalFix(ctx.Source, spans, st, a, d.declNode); ok {
			fixes = []FixSpec{fx}
		}
	}

	ctx.Report(Finding{
		Code:       "BQG004",
		Span:       sp,
		IsOrigSpan: true,
		Message:    msg,
		Tags:       []DiagnosticTag{TagUnnecessary},
		Fixes:      fixes,
	})
}

func bqg004ListIdents(a *sqlir.FlatAST, listID uint32) []uint32 {
	if listID == sqlir.InvalidNode {
		return nil
	}

	var out []uint32
	a.ForEachChild(listID, func(c uint32) bool {
		if a.Kind(c) == googlesql.ASTNodeKindAstIdentifier {
			out = append(out, c)
		}

		return true
	})

	return out
}

// bqg004ScanSource counts identifier tokens matching declared variable names
// across the original source (SQL and Jinja modes, excluding comments) without
// re-lexing or heap-allocating folded strings per token, and collects
// lower-cased string literal bodies when dynamic SQL is present.
func bqg004ScanSource(
	src string,
	tokens []syntax.Token,
	declCount map[string]int,
	collectStrings bool,
) ([]int, map[string]int, []string) {
	slotByLower, minLen, maxLen := bqg004BuildSlots(declCount)
	counts := make([]int, len(slotByLower))
	if len(slotByLower) == 0 {
		return counts, slotByLower, nil
	}

	if len(tokens) == 0 && src != "" {
		tokens = syntax.Scan(src)
	}

	var lits []string
	srcLen := len(src)
	for i := range tokens {
		tok := tokens[i]
		if int(tok.Start) < 0 || int(tok.End) > srcLen {
			continue
		}

		switch tok.Kind {
		case syntax.TokenIdent:
			bqg004CountIdent(src[tok.Start:tok.End], slotByLower, minLen, maxLen, counts)
		case syntax.TokenBacktickIdent:
			bqg004CountBacktickIdent(src[tok.Start:tok.End], slotByLower, minLen, maxLen, counts)
		case syntax.TokenString:
			if collectStrings {
				lits = append(lits, strings.ToLower(src[tok.Start:tok.End]))
			}
		default:
		}
	}

	return counts, slotByLower, lits
}

func bqg004BuildSlots(declCount map[string]int) (slots map[string]int, minLen, maxLen int) {
	slots = make(map[string]int, len(declCount))
	minLen = int(^uint(0) >> 1)
	for lower := range declCount {
		slots[lower] = len(slots)
		minLen = min(minLen, len(lower))
		maxLen = max(maxLen, len(lower))
	}

	return slots, minLen, maxLen
}

func bqg004CountIdent(raw string, slots map[string]int, minLen, maxLen int, counts []int) {
	if len(raw) < minLen || len(raw) > maxLen {
		return
	}

	if slot, ok := foldkey.Lower(slots, raw); ok {
		counts[slot]++
	}
}

func bqg004CountBacktickIdent(raw string, slots map[string]int, minLen, maxLen int, counts []int) {
	if len(raw) < 2 {
		return
	}

	if strings.IndexByte(raw, '\\') >= 0 {
		if unq, ok := syntax.UnquoteBacktick(raw); ok && unq != "" {
			bqg004CountIdent(unq, slots, minLen, maxLen, counts)
		}

		return
	}

	bqg004CountIdent(raw[1:len(raw)-1], slots, minLen, maxLen, counts)
}

func bqg004MentionedInStrings(lits []string, lower string) bool {
	for _, s := range lits {
		for off := 0; off <= len(s)-len(lower); {
			idx := strings.Index(s[off:], lower)
			if idx < 0 {
				break
			}

			pos := off + idx
			before := pos == 0 || !isIdentByte(s[pos-1])
			afterPos := pos + len(lower)
			after := afterPos >= len(s) || !isIdentByte(s[afterPos])
			if before && after {
				return true
			}

			off = pos + 1
		}
	}

	return false
}

func isIdentByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func bqg004DeclareRemovalFix(src string, spans *m3cScriptSpans, st ScriptStmt, a *sqlir.FlatAST, declNode uint32) (FixSpec, bool) {
	sp, contiguous := spans.orig(st, nodeSpan(a, declNode))
	if !contiguous || sp.End > len(src) {
		return FixSpec{}, false
	}

	end := sp.End
	for end < len(src) && (src[end] == ' ' || src[end] == '\t') {
		end++
	}

	if end >= len(src) || src[end] != ';' {
		return FixSpec{}, false
	}

	del := resolveDeleteLineOrSpan(src, syntax.ByteSpan{Start: sp.Start, End: end + 1})

	return FixSpec{
		Description:   "Remove unused DECLARE statement",
		Applicability: ApplicabilityUnsafe,
		Edits:         []EditSpec{{Start: del.Start, End: del.End, NewText: ""}},
	}, true
}

// --- BQG004 (AST part): unreferenced GQL LET variables ---

func checkBQG004LetNode(ctx *ASTContext, defID uint32) {
	if ctx == nil || ctx.FlatAST == nil || ctx.FlatAST.Truncated {
		return
	}

	a := ctx.FlatAST
	nameID := a.Nodes[defID].FirstChild
	if a.Kind(nameID) != googlesql.ASTNodeKindAstIdentifier {
		return
	}

	name := identValue(a, nameID)
	lower := strings.ToLower(name)
	root := bqg004GraphQueryRoot(a, defID)
	if root == sqlir.InvalidNode {
		return
	}

	rootEnd := a.Nodes[root].SubtreeEnd
	for i := a.Nodes[defID].SubtreeEnd; i < rootEnd; i++ {
		if a.Kind(i) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, i), lower) {
			return
		}
	}

	var fixes []FixSpec
	listID := a.Nodes[defID].Parent
	letID := sqlir.InvalidNode
	if listID != sqlir.InvalidNode {
		letID = a.Nodes[listID].Parent
	}

	if a.Kind(letID) == googlesql.ASTNodeKindAstGqlLet && a.Nodes[defID].NextSibling == sqlir.InvalidNode && a.Nodes[listID].FirstChild == defID {
		del := resolveDeleteLineOrSpan(ctx.StmtSQL, nodeSpan(a, letID))
		fixes = []FixSpec{{
			Description:   "Remove unused LET variable",
			Applicability: ApplicabilityUnsafe,
			Edits:         []EditSpec{{Start: del.Start, End: del.End, NewText: ""}},
		}}
	}

	ctx.Report(Finding{
		Code:    "BQG004",
		Span:    nodeSpan(a, nameID),
		Message: fmt.Sprintf("GQL LET variable %q is never referenced", name),
		Tags:    []DiagnosticTag{TagUnnecessary},
		Fixes:   fixes,
	})
}

// bqg004GraphQueryRoot returns the outermost GQL operator list enclosing id.
func bqg004GraphQueryRoot(a *sqlir.FlatAST, id uint32) uint32 {
	root := sqlir.InvalidNode
	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstGqlOperatorList:
			root = cur
		case googlesql.ASTNodeKindAstGraphTableQuery:
			return root
		default:
		}
	}

	return root
}

// --- BQM004: manual feature scaling outside CREATE MODEL TRANSFORM ---

var bqm004PreprocessFuncs = map[string]struct{}{
	"ML.STANDARD_SCALER":    {},
	"ML.MIN_MAX_SCALER":     {},
	"ML.MAX_ABS_SCALER":     {},
	"ML.ROBUST_SCALER":      {},
	"ML.NORMALIZER":         {},
	"ML.BUCKETIZE":          {},
	"ML.QUANTILE_BUCKETIZE": {},
	"ML.ONE_HOT_ENCODER":    {},
	"ML.MULTI_HOT_ENCODER":  {},
	"ML.LABEL_ENCODER":      {},
	"ML.IMPUTER":            {},
	"ML.POLYNOMIAL_EXPAND":  {},
	"ML.FEATURE_CROSS":      {},
	"ML.HASH_BUCKETIZE":     {},
	"ML.NGRAMS":             {},
	"ML.BAG_OF_WORDS":       {},
	"ML.TF_IDF":             {},
}

func checkBQM004(ctx *ScriptContext) {
	if ctx == nil || len(ctx.Statements) == 0 {
		return
	}

	spans := newM3CScriptSpans(ctx)
	scaledTables := make(map[string]struct{})

	for _, st := range ctx.Statements {
		a := st.FlatAST
		if a == nil || !a.HasKind(googlesql.ASTNodeKindAstCreateTableStatement) && !a.HasKind(googlesql.ASTNodeKindAstCreateModelStatement) {
			continue
		}

		for i := range a.Nodes {
			id := uint32(i)
			switch a.Kind(id) {
			case googlesql.ASTNodeKindAstCreateTableStatement:
				queryID := a.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
				if queryID == sqlir.InvalidNode {
					continue
				}

				if _, ok := bqm004FindScaling(a, queryID); ok {
					bqc005RecordName(scaledTables, a.PathParts(a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)))
				}

			case googlesql.ASTNodeKindAstCreateModelStatement:
				bqm004CheckModel(ctx, spans, st, a, id, scaledTables)

			default:
			}
		}
	}
}

func bqm004CheckModel(ctx *ScriptContext, spans *m3cScriptSpans, st ScriptStmt, a *sqlir.FlatAST, modelID uint32, scaledTables map[string]struct{}) {
	if a.ChildByKind(modelID, googlesql.ASTNodeKindAstTransformClause) != sqlir.InvalidNode {
		return
	}

	queryID := a.ChildByKind(modelID, googlesql.ASTNodeKindAstQuery)
	if queryID == sqlir.InvalidNode {
		return
	}

	if exprID, ok := bqm004FindScaling(a, queryID); ok {
		sp, _ := spans.orig(st, nodeSpan(a, exprID))
		ctx.Report(Finding{
			Code:       "BQM004",
			Span:       sp,
			IsOrigSpan: true,
			Message:    "manual feature scaling in the CREATE MODEL training query is not replayed at ML.PREDICT time; move the preprocessing into a TRANSFORM (...) clause",
		})

		return
	}

	end := a.Nodes[queryID].SubtreeEnd
	for i := queryID; i < end; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}

		if !bqm004TableScaled(scaledTables, a.PathParts(a.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression))) {
			continue
		}

		sp, _ := spans.orig(st, nodeSpan(a, i))
		ctx.Report(Finding{
			Code:       "BQM004",
			Span:       sp,
			IsOrigSpan: true,
			Message:    "CREATE MODEL trains on a table whose features were scaled outside the model; the preprocessing is not replayed at ML.PREDICT time — move it into a TRANSFORM (...) clause",
		})

		return
	}
}

// bqm004TableScaled matches a FROM table path against tables created earlier
// in the script with scaled features, by unqualified table name.
func bqm004TableScaled(names map[string]struct{}, parts []string) bool {
	parts = splitQualifiedParts(parts)
	if len(parts) == 0 {
		return false
	}

	_, ok := names[strings.ToLower(parts[len(parts)-1])]

	return ok
}

// bqm004FindScaling returns the first manual feature-scaling expression in
// queryID: an ML.* preprocessing call or a (x - center) / scale expression
// whose center and scale are constants or window/aggregate statistics.
func bqm004FindScaling(a *sqlir.FlatAST, queryID uint32) (uint32, bool) {
	end := a.Nodes[queryID].SubtreeEnd
	for i := queryID; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstFunctionCall:
			if _, ok := bqm004PreprocessFuncs[m3cCallName(a, i)]; ok {
				return i, true
			}

		case googlesql.ASTNodeKindAstBinaryExpression:
			if a.Payload(i) == "/" && bqm004IsScalingDivision(a, i) {
				return i, true
			}

		default:
		}
	}

	return sqlir.InvalidNode, false
}

func bqm004IsScalingDivision(a *sqlir.FlatAST, divID uint32) bool {
	num := a.Nodes[divID].FirstChild
	if num == sqlir.InvalidNode {
		return false
	}

	den := a.Nodes[num].NextSibling
	if den == sqlir.InvalidNode || a.Kind(num) != googlesql.ASTNodeKindAstBinaryExpression || a.Payload(num) != "-" {
		return false
	}

	lhs := a.Nodes[num].FirstChild
	if lhs == sqlir.InvalidNode {
		return false
	}

	center := a.Nodes[lhs].NextSibling
	if center == sqlir.InvalidNode || a.Kind(lhs) != googlesql.ASTNodeKindAstPathExpression {
		return false
	}

	return bqm004IsStatistic(a, center) && bqm004IsStatistic(a, den)
}

func bqm004IsStatistic(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstAnalyticFunctionCall, googlesql.ASTNodeKindAstExpressionSubquery:
		return true
	case googlesql.ASTNodeKindAstBinaryExpression:
		op := a.Payload(id)
		if op != "-" && op != "+" && op != "*" {
			return false
		}

		l := a.Nodes[id].FirstChild
		if l == sqlir.InvalidNode || a.Nodes[l].NextSibling == sqlir.InvalidNode {
			return false
		}

		return bqm004IsStatistic(a, l) && bqm004IsStatistic(a, a.Nodes[l].NextSibling)
	default:
		return m3cIsNumericLiteral(a, id)
	}
}
