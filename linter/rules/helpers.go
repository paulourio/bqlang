package rules

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func nodeSpan(a *sqlir.FlatAST, id uint32) syntax.ByteSpan {
	if a == nil || int(id) >= len(a.Nodes) {
		return syntax.ByteSpan{}
	}

	n := a.Nodes[id]

	return syntax.ByteSpan{Start: int(n.Start), End: int(n.End)}
}

func identValue(a *sqlir.FlatAST, id uint32) string {
	if a == nil || id == sqlir.InvalidNode || int(id) >= len(a.Nodes) {
		return ""
	}

	if p := a.Payload(id); p != "" {
		return p
	}

	txt := a.Text(id)
	if len(txt) >= 2 && txt[0] == '`' && txt[len(txt)-1] == '`' {
		if unquoted, ok := syntax.UnquoteBacktick(txt); ok {
			return unquoted
		}

		return txt[1 : len(txt)-1]
	}

	return txt
}

func pathTail(parts []string) string {
	if len(parts) == 0 {
		return ""
	}

	return parts[len(parts)-1]
}

// normalizeTablePathParts splits backticked BigQuery dotted table paths
// (e.g. `proj.ds.users` -> ["proj", "ds", "users"]) while preserving
// domain-scoped project prefixes (e.g. `example.com:proj.ds.tbl` or
// `example.com:proj`.ds.tbl -> ["example.com:proj", "ds", "tbl"]).
func normalizeTablePathParts(parts []string) []string {
	if len(parts) == 0 {
		return parts
	}

	if len(parts) == 1 {
		if !tablePathSegmentNeedsSplit(parts[0]) {
			return parts
		}

		return splitTablePathSegment(parts[0])
	}

	if !slices.ContainsFunc(parts, tablePathSegmentNeedsSplit) {
		return parts
	}

	out := make([]string, 0, len(parts)+2)
	for _, p := range parts {
		out = append(out, splitTablePathSegment(p)...)
	}

	return out
}

func tablePathSegmentNeedsSplit(s string) bool {
	if s == "" {
		return false
	}

	_, after, hasColon := strings.Cut(s, ":")
	if !hasColon {
		return strings.Contains(s, ".")
	}

	return strings.ContainsAny(after, ".:")
}

// splitTablePathSegment splits one BigQuery table path segment into its
// constituent identifiers while keeping domain-scoped project IDs
// (`example.com:proj`) intact.
func splitTablePathSegment(s string) []string {
	if !tablePathSegmentNeedsSplit(s) {
		if s == "" {
			return nil
		}

		return []string{s}
	}

	colon := strings.IndexByte(s, ':')
	if colon >= 0 {
		before := s[:colon]
		after := s[colon+1:]
		if colon2 := strings.IndexByte(after, ':'); colon2 >= 0 {
			proj := s[:colon+1+colon2]
			rest := after[colon2+1:]
			out := make([]string, 0, 3)
			if proj != "" {
				out = append(out, proj)
			}

			return appendDotSegments(out, rest)
		}

		if strings.Contains(before, ".") {
			// Domain-scoped project: example.com:proj.ds.tbl ->
			// ["example.com:proj", "ds", "tbl"].
			restSegs := appendDotSegments(nil, after)
			if len(restSegs) == 0 {
				return []string{s}
			}

			out := make([]string, 0, len(restSegs))
			out = append(out, before+":"+restSegs[0])

			return append(out, restSegs[1:]...)
		}

		// Legacy colon separator: proj:ds.tbl -> ["proj", "ds", "tbl"].
		if strings.Contains(after, ".") {
			out := make([]string, 0, 3)
			if before != "" {
				out = append(out, before)
			}

			return appendDotSegments(out, after)
		}

		return []string{s}
	}

	out := appendDotSegments(nil, s)
	if len(out) == 0 {
		return []string{s}
	}

	return out
}

func appendDotSegments(dst []string, s string) []string {
	for rest := s; ; {
		idx := strings.IndexByte(rest, '.')
		if idx < 0 {
			if rest != "" {
				dst = append(dst, rest)
			}

			return dst
		}

		if idx > 0 {
			dst = append(dst, rest[:idx])
		}

		rest = rest[idx+1:]
	}
}

// collectEnclosingRoutineAndLoopVars returns lower-cased parameter names of
// enclosing CREATE [TABLE] FUNCTION / CREATE PROCEDURE statements and loop
// variables of enclosing FOR ... IN / GQL FOR statements visible at nodeID.
func collectEnclosingRoutineAndLoopVars(a *sqlir.FlatAST, nodeID uint32) map[string]struct{} {
	if !a.HasKind(googlesql.ASTNodeKindAstCreateFunctionStatement) &&
		!a.HasKind(googlesql.ASTNodeKindAstCreateTableFunctionStatement) &&
		!a.HasKind(googlesql.ASTNodeKindAstCreateProcedureStatement) &&
		!a.HasKind(googlesql.ASTNodeKindAstForInStatement) &&
		!a.HasKind(googlesql.ASTNodeKindAstGqlFor) {
		return nil
	}

	var out map[string]struct{}
	for cur := a.Nodes[nodeID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstCreateFunctionStatement,
			googlesql.ASTNodeKindAstCreateTableFunctionStatement:
			if decl := a.ChildByKind(cur, googlesql.ASTNodeKindAstFunctionDeclaration); decl != sqlir.InvalidNode {
				out = addFunctionParamNames(a, a.ChildByKind(decl, googlesql.ASTNodeKindAstFunctionParameters), out)
			}
		case googlesql.ASTNodeKindAstCreateProcedureStatement:
			out = addFunctionParamNames(a, a.ChildByKind(cur, googlesql.ASTNodeKindAstFunctionParameters), out)
		case googlesql.ASTNodeKindAstForInStatement, googlesql.ASTNodeKindAstGqlFor:
			out = addEnclosingForLoopVar(a, cur, nodeID, out)
		default:
		}
	}

	return out
}

func addLowerNameToSet(dst map[string]struct{}, name string) map[string]struct{} {
	if name == "" {
		return dst
	}

	if dst == nil {
		dst = make(map[string]struct{})
	}

	dst[strings.ToLower(name)] = struct{}{}

	return dst
}

func addFunctionParamNames(a *sqlir.FlatAST, paramsID uint32, dst map[string]struct{}) map[string]struct{} {
	if paramsID == sqlir.InvalidNode || a.Kind(paramsID) != googlesql.ASTNodeKindAstFunctionParameters {
		return dst
	}

	for p := a.Nodes[paramsID].FirstChild; p != sqlir.InvalidNode; p = a.Nodes[p].NextSibling {
		if a.Kind(p) != googlesql.ASTNodeKindAstFunctionParameter {
			continue
		}

		if ident := a.ChildByKind(p, googlesql.ASTNodeKindAstIdentifier); ident != sqlir.InvalidNode {
			dst = addLowerNameToSet(dst, identValue(a, ident))
		}
	}

	return dst
}

func addEnclosingForLoopVar(a *sqlir.FlatAST, loopID, nodeID uint32, dst map[string]struct{}) map[string]struct{} {
	if a.Kind(loopID) == googlesql.ASTNodeKindAstForInStatement {
		bodyID := a.ChildByKind(loopID, googlesql.ASTNodeKindAstStatementList)
		if bodyID == sqlir.InvalidNode || (nodeID != bodyID && !a.Contains(bodyID, nodeID)) {
			return dst
		}

		if varID := a.ChildByKind(loopID, googlesql.ASTNodeKindAstIdentifier); varID != sqlir.InvalidNode {
			return addLowerNameToSet(dst, identValue(a, varID))
		}

		return dst
	}

	varID := a.Nodes[loopID].FirstChild
	if varID == sqlir.InvalidNode {
		return dst
	}

	exprID := a.Nodes[varID].NextSibling
	if exprID != sqlir.InvalidNode && (nodeID == exprID || a.Contains(exprID, nodeID)) {
		return dst
	}

	return addLowerNameToSet(dst, identValue(a, varID))
}

// findAncestorKind returns the nearest proper ancestor of id whose kind is
// one of kinds. Rules call it once per node, so on a statement that has no
// node of those kinds it answers from FlatAST.KindPresent instead of
// walking to the root: the walk would make deeply nested statements
// quadratic.
func findAncestorKind(a *sqlir.FlatAST, id uint32, kinds ...googlesql.ASTNodeKind) uint32 {
	if a == nil || int(id) >= len(a.Nodes) {
		return sqlir.InvalidNode
	}

	var mask [8]uint64
	sqlir.SetKindMask(&mask, kinds...)
	if !a.HasAnyKind(&mask) {
		return sqlir.InvalidNode
	}

	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		k := uint32(a.Nodes[cur].Kind)
		if int(k>>6) < len(mask) && mask[k>>6]&(uint64(1)<<(k&63)) != 0 {
			return cur
		}
	}

	return sqlir.InvalidNode
}

func hasAncestorKind(a *sqlir.FlatAST, id uint32, kinds ...googlesql.ASTNodeKind) bool {
	return findAncestorKind(a, id, kinds...) != sqlir.InvalidNode
}

func enclosingTempCreateTable(a *sqlir.FlatAST, id uint32) bool {
	if a == nil || int(id) >= len(a.Nodes) {
		return false
	}

	for cur := id; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		if a.Kind(cur) == googlesql.ASTNodeKindAstCreateTableStatement &&
			(a.Nodes[cur].Flags&sqlir.FlagTemp) != 0 {
			return true
		}
	}

	return false
}

func isTempTableRef(a *sqlir.FlatAST, scriptTemps map[string]struct{}, parts []string) bool {
	if len(parts) == 0 {
		return false
	}

	if a != nil && a.Scope().IsTempTable(parts) {
		return true
	}

	if len(scriptTemps) == 0 {
		return false
	}

	lower := strings.ToLower(strings.Join(parts, "."))
	if _, ok := scriptTemps[lower]; ok {
		return true
	}

	if len(parts) == 1 {
		if after, ok := strings.CutPrefix(lower, "_session."); ok {
			_, found := scriptTemps[after]

			return found
		}
	}

	if len(parts) == 2 && strings.EqualFold(parts[0], "_session") {
		_, ok := scriptTemps[strings.ToLower(parts[1])]

		return ok
	}

	if cleaned := splitQualifiedParts(parts); len(cleaned) == 3 && strings.EqualFold(cleaned[1], "_session") {
		_, ok := scriptTemps[strings.ToLower(cleaned[2])]

		return ok
	}

	return false
}

func splitQualifiedParts(parts []string) []string {
	var out []string
	for _, p := range parts {
		p = strings.Trim(strings.TrimSpace(p), "`")
		if p == "" {
			continue
		}

		for _, seg := range splitTablePathSegment(p) {
			seg = strings.Trim(strings.TrimSpace(seg), "`")
			if seg != "" {
				out = append(out, seg)
			}
		}
	}

	return out
}

func isInformationSchemaPath(parts []string) bool {
	for _, p := range splitQualifiedParts(parts) {
		if strings.EqualFold(p, "INFORMATION_SCHEMA") {
			return true
		}
	}

	return false
}

// nodeVisitedSet tracks active query/CTE node IDs during recursive AST walks
// using an inline stack buffer up to 16 active entries before falling back to
// a map, avoiding per-lookup heap allocations in the common case.
type nodeVisitedSet struct {
	inline   [16]uint32
	n        int
	overflow map[uint32]struct{}
}

func (v *nodeVisitedSet) enter(id uint32) bool {
	for i := range v.n {
		if v.inline[i] == id {
			return false
		}
	}

	if v.overflow != nil {
		if _, seen := v.overflow[id]; seen {
			return false
		}
	}

	if v.n < len(v.inline) {
		v.inline[v.n] = id
		v.n++

		return true
	}

	if v.overflow == nil {
		v.overflow = make(map[uint32]struct{})
	}

	v.overflow[id] = struct{}{}

	return true
}

func (v *nodeVisitedSet) leave(id uint32) {
	if v.overflow != nil {
		if _, ok := v.overflow[id]; ok {
			delete(v.overflow, id)

			return
		}
	}

	for i := v.n - 1; i >= 0; i-- {
		if v.inline[i] == id {
			v.n--
			v.inline[i] = v.inline[v.n]

			return
		}
	}
}

func resolveDeleteLineOrSpan(sql string, span syntax.ByteSpan) syntax.ByteSpan {
	start := span.Start
	end := span.End

	// Consume preceding horizontal spaces/tabs up to line start.
	lineStart := start
	for lineStart > 0 && (sql[lineStart-1] == ' ' || sql[lineStart-1] == '\t') {
		lineStart--
	}

	if lineStart > 0 && sql[lineStart-1] == '\n' {
		// Check if nothing non-whitespace follows on this line up to '\n'.
		after := end
		for after < len(sql) && (sql[after] == ' ' || sql[after] == '\t') {
			after++
		}

		if after == len(sql) || sql[after] == '\n' || sql[after] == '\r' || sql[after] == ';' {
			delStart := lineStart - 1
			if delStart > 0 && sql[delStart-1] == '\r' {
				delStart--
			}

			return syntax.ByteSpan{Start: delStart, End: after}
		}
	}

	if lineStart < start {
		return syntax.ByteSpan{Start: lineStart, End: end}
	}

	return syntax.ByteSpan{Start: start, End: end}
}

func lineIndentAt(sql string, offset int) string {
	if offset < 0 || offset > len(sql) {
		return ""
	}

	ls := offset
	for ls > 0 && sql[ls-1] != '\n' {
		ls--
	}

	indEnd := ls
	for indEnd < offset && (sql[indEnd] == ' ' || sql[indEnd] == '\t') {
		indEnd++
	}

	return sql[ls:indEnd]
}
