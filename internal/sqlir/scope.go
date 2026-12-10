package sqlir

import (
	"cmp"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"
)

// CTEEntry describes a Common Table Expression defined in a WITH clause.
type CTEEntry struct {
	Name           string
	LowerName      string
	WithClauseNode uint32
	EntryNode      uint32
	NameNode       uint32
	QueryNode      uint32
	ScopeNode      uint32
	IsRecursive    bool
}

// FromTableEntry describes a table source or alias bound inside a FROM/pipe scope.
type FromTableEntry struct {
	Node             uint32
	PathNode         uint32
	AliasNode        uint32
	ScopeNode        uint32
	Parts            []string
	Alias            string
	LowerAlias       string
	HasExplicitAlias bool
	IsSubquery       bool
	IsUnnest         bool
	IsWithOffset     bool
}

// TableRefEntry describes an ASTTablePathExpression reference in source order.
type TableRefEntry struct {
	Node      uint32
	PathNode  uint32
	ScopeNode uint32
	Parts     []string
	Start     uint32
	End       uint32
}

// SelectAliasEntry describes a SELECT list item and its optional AS alias.
type SelectAliasEntry struct {
	SelectNode uint32
	ColumnNode uint32
	ExprNode   uint32
	AliasNode  uint32
	Alias      string
	LowerAlias string
}

// WindowDefEntry describes a named WINDOW specification in a SELECT/query scope.
type WindowDefEntry struct {
	ScopeNode uint32
	DefNode   uint32
	NameNode  uint32
	SpecNode  uint32
	Name      string
	LowerName string
}

// ColRefEntry describes a column or qualified path reference inside an expression.
type ColRefEntry struct {
	Node        uint32
	ScopeNode   uint32
	Parts       []string
	Qualifier   string
	IsQualified bool
}

// VarDeclEntry describes a procedural DECLARE variable binding.
type VarDeclEntry struct {
	DeclNode  uint32
	NameNode  uint32
	BlockNode uint32
	Name      string
	LowerName string
}

// TempTableEntry describes a CREATE TEMP TABLE target.
type TempTableEntry struct {
	CreateNode uint32
	PathNode   uint32
	Parts      []string
	LowerPath  string
}

// ScopeIndex provides lazy, lock-free lexical scope and reference lookups over
// a FlatAST. Build it via (*FlatAST).Scope().
type ScopeIndex struct {
	ast               *FlatAST
	ctes              []CTEEntry
	cteOrder          []int
	ctesByName        map[string]cteRange
	fromByScope       map[uint32][]FromTableEntry
	tableRefs         []TableRefEntry
	selectByNode      map[uint32][]SelectAliasEntry
	windowsByScope    map[uint32][]WindowDefEntry
	colRefs           []ColRefEntry
	colRefsByScope    map[uint32][]ColRefEntry
	declaredVars      []VarDeclEntry
	varsByBlock       map[uint32][]int
	tempTables        []TempTableEntry
	tempTablePathFold map[string]struct{}
	// partArena backs the Parts slices of the entries, so indexing a
	// statement allocates O(log n) times for its paths instead of once per
	// path. Each Parts slice is capped at its own length.
	partArena []string
}

// Scope lazily builds and caches the ScopeIndex for a. It is safe for
// concurrent readers.
func (a *FlatAST) Scope() *ScopeIndex {
	if a == nil {
		return &ScopeIndex{}
	}

	a.scopeOnce.Do(func() {
		a.scopeIndex = buildScopeIndex(a)
		a.scopeBuilt.Store(true)
	})

	return a.scopeIndex
}

// EstimatedBytes returns an approximate Go heap byte footprint of s.
func (s *ScopeIndex) EstimatedBytes() int {
	if s == nil {
		return 0
	}

	total := 160 +
		cap(s.ctes)*80 +
		cap(s.cteOrder)*8 +
		len(s.ctesByName)*48 +
		cap(s.tableRefs)*48 +
		cap(s.colRefs)*64 +
		cap(s.declaredVars)*64 +
		cap(s.tempTables)*56 +
		cap(s.partArena)*16

	for _, entries := range s.fromByScope {
		total += 32 + cap(entries)*112
	}
	for _, entries := range s.selectByNode {
		total += 32 + cap(entries)*56
	}
	for _, entries := range s.windowsByScope {
		total += 32 + cap(entries)*56
	}
	if len(s.colRefsByScope) > 1 {
		// Single-scope statements alias s.colRefs directly (already counted above).
		for _, entries := range s.colRefsByScope {
			total += 32 + len(entries)*64
		}
	} else if len(s.colRefsByScope) == 1 {
		total += 64
	}
	for _, idxs := range s.varsByBlock {
		total += 32 + cap(idxs)*8
	}
	total += len(s.tempTablePathFold) * 32

	return total
}

// CTEs returns all CTE definitions indexed across the statement.
// The returned slice is a read-only view and must not be mutated.
func (s *ScopeIndex) CTEs() []CTEEntry {
	if s == nil {
		return nil
	}

	return s.ctes
}

// LookupCTE resolves a CTE name visible from fromNode, walking enclosing query
// scopes outward and honoring non-recursive CTE self-exclusion.
//
// Candidates come from a per-name index ordered nearest scope first (an
// enclosing scope node has a smaller preorder index than the scopes it
// contains), later definitions first within a scope. That order equals
// walking fromNode's ancestors and scanning each scope's CTEs backwards, but
// costs O(CTEs with that name) instead of O(depth x CTEs per scope): a
// statement with n CTEs referencing each other made the walk quadratic.
func (s *ScopeIndex) LookupCTE(name string, fromNode uint32) (CTEEntry, bool) {
	if s == nil || s.ast == nil || name == "" || int(fromNode) >= len(s.ast.Nodes) {
		return CTEEntry{}, false
	}

	r := s.ctesByName[strings.ToLower(name)]
	for _, idx := range s.cteOrder[r.start:r.end] {
		entry := s.ctes[idx]
		inScope := entry.ScopeNode == fromNode || s.ast.Contains(entry.ScopeNode, fromNode)
		if inScope && s.isCTEVisibleFrom(entry, fromNode) {
			return entry, true
		}
	}

	return CTEEntry{}, false
}

func (s *ScopeIndex) isCTEVisibleFrom(entry CTEEntry, fromNode uint32) bool {
	// A WITH clause (including pipe `|> WITH`) never binds references that
	// precede it in pre-order AST numbering (e.g. `FROM t |> WITH t AS (...)`).
	if fromNode < entry.WithClauseNode {
		return false
	}

	if entry.QueryNode != InvalidNode && (fromNode == entry.QueryNode || s.ast.Contains(entry.QueryNode, fromNode)) {
		return entry.IsRecursive
	}

	if entry.IsRecursive {
		return true
	}

	return fromNode >= entry.EntryNode || !s.ast.Contains(entry.WithClauseNode, fromNode)
}

// FromTables returns the table sources and aliases bound directly in scopeNode.
// The returned slice is a read-only view and must not be mutated.
func (s *ScopeIndex) FromTables(scopeNode uint32) []FromTableEntry {
	if s == nil {
		return nil
	}

	return s.fromByScope[scopeNode]
}

// LookupTableAlias finds a table source or alias in scopeNode (case-insensitive).
func (s *ScopeIndex) LookupTableAlias(alias string, scopeNode uint32) (FromTableEntry, bool) {
	if s == nil || alias == "" {
		return FromTableEntry{}, false
	}

	target := strings.ToLower(alias)
	for _, entry := range s.fromByScope[scopeNode] {
		if entry.LowerAlias == target {
			return entry, true
		}
	}

	return FromTableEntry{}, false
}

// TableRefs returns all ASTTablePathExpression references in source order.
// The returned slice is a read-only view and must not be mutated.
func (s *ScopeIndex) TableRefs() []TableRefEntry {
	if s == nil {
		return nil
	}

	return s.tableRefs
}

// SelectAliases returns the SELECT item aliases belonging to selectNode.
// The returned slice is a read-only view and must not be mutated.
func (s *ScopeIndex) SelectAliases(selectNode uint32) []SelectAliasEntry {
	if s == nil {
		return nil
	}

	return s.selectByNode[selectNode]
}

// WindowDefs returns named WINDOW definitions in scopeNode.
// The returned slice is a read-only view and must not be mutated.
func (s *ScopeIndex) WindowDefs(scopeNode uint32) []WindowDefEntry {
	if s == nil {
		return nil
	}

	return s.windowsByScope[scopeNode]
}

// ColumnRefs returns column references belonging to scopeNode, or all column
// references when scopeNode == InvalidNode.
// The returned slice is a read-only view and must not be mutated.
func (s *ScopeIndex) ColumnRefs(scopeNode uint32) []ColRefEntry {
	if s == nil {
		return nil
	}

	if scopeNode == InvalidNode {
		return s.colRefs
	}

	return s.colRefsByScope[scopeNode]
}

// DeclaredVars returns all DECLARE variable bindings indexed in the statement.
// The returned slice is a read-only view and must not be mutated.
func (s *ScopeIndex) DeclaredVars() []VarDeclEntry {
	if s == nil {
		return nil
	}

	return s.declaredVars
}

// LookupDeclaredVar resolves a DECLARE variable visible from fromNode by
// walking enclosing BEGIN...END blocks outward (case-insensitive).
func (s *ScopeIndex) LookupDeclaredVar(name string, fromNode uint32) (VarDeclEntry, bool) {
	if s == nil || s.ast == nil || name == "" || int(fromNode) >= len(s.ast.Nodes) {
		return VarDeclEntry{}, false
	}

	target := strings.ToLower(name)
	for cur := fromNode; cur != InvalidNode; cur = s.ast.Nodes[cur].Parent {
		if matched, ok := s.lookupVarInBlock(cur, target, fromNode); ok {
			return matched, true
		}
	}

	return VarDeclEntry{}, false
}

func (s *ScopeIndex) lookupVarInBlock(blockNode uint32, target string, fromNode uint32) (VarDeclEntry, bool) {
	indices, ok := s.varsByBlock[blockNode]
	if !ok {
		return VarDeclEntry{}, false
	}

	for _, idx := range slices.Backward(indices) {
		v := s.declaredVars[idx]
		if v.LowerName == target && v.DeclNode < fromNode && !s.ast.Contains(v.DeclNode, fromNode) {
			return v, true
		}
	}

	return VarDeclEntry{}, false
}

// TempTables returns all CREATE TEMP TABLE declarations indexed in the statement.
// The returned slice is a read-only view and must not be mutated.
func (s *ScopeIndex) TempTables() []TempTableEntry {
	if s == nil {
		return nil
	}

	return s.tempTables
}

// IsTempTable reports whether parts matches a CREATE TEMP TABLE declared in
// this statement (case-insensitive).
func (s *ScopeIndex) IsTempTable(parts []string) bool {
	if s == nil || len(parts) == 0 {
		return false
	}

	_, ok := s.tempTablePathFold[strings.ToLower(strings.Join(parts, "."))]

	return ok
}

func buildScopeIndex(a *FlatAST) *ScopeIndex {
	idx := &ScopeIndex{
		ast: a,
	}

	for i := range a.Nodes {
		id := uint32(i)
		idx.indexNode(id, googlesql.ASTNodeKind(a.Nodes[i].Kind))
	}

	idx.indexCTENames()
	idx.compact()

	return idx
}

func (s *ScopeIndex) compact() {
	s.ctes = compactSlice(s.ctes)
	s.tableRefs = compactSlice(s.tableRefs)
	s.colRefs = compactSlice(s.colRefs)
	s.declaredVars = compactSlice(s.declaredVars)
	s.tempTables = compactSlice(s.tempTables)

	for k, v := range s.fromByScope {
		s.fromByScope[k] = compactSlice(v)
	}
	for k, v := range s.selectByNode {
		s.selectByNode[k] = compactSlice(v)
	}
	for k, v := range s.windowsByScope {
		s.windowsByScope[k] = compactSlice(v)
	}
	for k, v := range s.varsByBlock {
		s.varsByBlock[k] = compactSlice(v)
	}

	s.buildColRefsByScope()
}

// buildColRefsByScope populates s.colRefsByScope from s.colRefs. Single-scope
// statements share s.colRefs directly without duplicating backing memory;
// multi-scope statements pack all buckets into one exact-sized backing slice.
func (s *ScopeIndex) buildColRefsByScope() {
	if len(s.colRefs) == 0 {
		return
	}

	firstScope := s.colRefs[0].ScopeNode
	singleScope := true
	for i := 1; i < len(s.colRefs); i++ {
		if s.colRefs[i].ScopeNode != firstScope {
			singleScope = false
			break
		}
	}

	if singleScope {
		s.colRefsByScope = map[uint32][]ColRefEntry{
			firstScope: slices.Clip(s.colRefs),
		}

		return
	}

	counts := make(map[uint32]int, 4)
	for i := range s.colRefs {
		counts[s.colRefs[i].ScopeNode]++
	}

	backing := make([]ColRefEntry, len(s.colRefs))
	s.colRefsByScope = make(map[uint32][]ColRefEntry, len(counts))
	offsets := make(map[uint32]int, len(counts))
	pos := 0
	for scope, n := range counts {
		offsets[scope] = pos
		s.colRefsByScope[scope] = backing[pos : pos+n : pos+n]
		pos += n
	}

	for i := range s.colRefs {
		ref := s.colRefs[i]
		p := offsets[ref.ScopeNode]
		backing[p] = ref
		offsets[ref.ScopeNode] = p + 1
	}
}

func (s *ScopeIndex) appendFromByScope(scopeNode uint32, entry FromTableEntry) {
	if s.fromByScope == nil {
		s.fromByScope = make(map[uint32][]FromTableEntry, 2)
	}
	s.fromByScope[scopeNode] = append(s.fromByScope[scopeNode], entry)
}

func (s *ScopeIndex) appendSelectByNode(selectNode uint32, entry SelectAliasEntry) {
	if s.selectByNode == nil {
		s.selectByNode = make(map[uint32][]SelectAliasEntry, 2)
	}
	s.selectByNode[selectNode] = append(s.selectByNode[selectNode], entry)
}

func (s *ScopeIndex) appendWindowByScope(scopeNode uint32, entry WindowDefEntry) {
	if s.windowsByScope == nil {
		s.windowsByScope = make(map[uint32][]WindowDefEntry, 1)
	}
	s.windowsByScope[scopeNode] = append(s.windowsByScope[scopeNode], entry)
}

func (s *ScopeIndex) appendVarByBlock(blockNode uint32, idx int) {
	if s.varsByBlock == nil {
		s.varsByBlock = make(map[uint32][]int, 1)
	}
	s.varsByBlock[blockNode] = append(s.varsByBlock[blockNode], idx)
}

func (s *ScopeIndex) addTempTablePathFold(path string) {
	if s.tempTablePathFold == nil {
		s.tempTablePathFold = make(map[string]struct{}, 2)
	}
	s.tempTablePathFold[path] = struct{}{}
}

// cteRange is a half-open range of ScopeIndex.cteOrder.
type cteRange struct{ start, end int }

// indexCTENames orders CTE indices by name, then nearest scope first (larger
// scope node index), then latest definition first, in the lookup order of
// LookupCTE.
func (s *ScopeIndex) indexCTENames() {
	if len(s.ctes) == 0 {
		return
	}

	s.cteOrder = make([]int, len(s.ctes))
	for i := range s.cteOrder {
		s.cteOrder[i] = i
	}

	slices.SortFunc(s.cteOrder, func(x, y int) int {
		ex, ey := &s.ctes[x], &s.ctes[y]

		return cmp.Or(
			strings.Compare(ex.LowerName, ey.LowerName),
			cmp.Compare(ey.ScopeNode, ex.ScopeNode),
			cmp.Compare(y, x),
		)
	})

	s.ctesByName = make(map[string]cteRange)
	for start := 0; start < len(s.cteOrder); {
		name := s.ctes[s.cteOrder[start]].LowerName
		end := start + 1
		for end < len(s.cteOrder) && s.ctes[s.cteOrder[end]].LowerName == name {
			end++
		}

		s.ctesByName[name] = cteRange{start: start, end: end}
		start = end
	}
}

func (s *ScopeIndex) indexNode(id uint32, kind googlesql.ASTNodeKind) {
	switch kind {
	case googlesql.ASTNodeKindAstWithClause:
		s.indexWithClause(id)
	case googlesql.ASTNodeKindAstTablePathExpression:
		s.indexTablePathExpr(id)
	case googlesql.ASTNodeKindAstTableSubquery:
		s.indexTableSubquery(id)
	case googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset:
		s.indexUnnestOptAlias(id)
	case googlesql.ASTNodeKindAstPivotClause, googlesql.ASTNodeKindAstUnpivotClause:
		s.indexPivotOrUnpivotAlias(id)
	case googlesql.ASTNodeKindAstSelectColumn:
		s.indexSelectColumn(id)
	case googlesql.ASTNodeKindAstWindowDefinition:
		s.indexWindowDef(id)
	case googlesql.ASTNodeKindAstPathExpression:
		s.indexPathColRef(id)
	case googlesql.ASTNodeKindAstIdentifier:
		s.indexStandaloneIdentColRef(id)
	case googlesql.ASTNodeKindAstVariableDeclaration:
		s.indexVarDecl(id)
	case googlesql.ASTNodeKindAstCreateTableStatement:
		s.indexTempTable(id)
		s.indexSecondTablePathChild(id) // LIKE source table
	case googlesql.ASTNodeKindAstCreateExternalTableStatement:
		s.indexSecondTablePathChild(id) // LIKE source table
	case googlesql.ASTNodeKindAstCreateIndexStatement,
		googlesql.ASTNodeKindAstAlterIndexStatement:
		s.indexSecondTablePathChild(id) // First path is index name; second is target table.
	case googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstMergeStatement,
		googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstTruncateStatement:
		s.indexDMLTarget(id)
	case googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstPipeInsert,
		googlesql.ASTNodeKindAstAlterTableStatement,
		googlesql.ASTNodeKindAstCloneDataSource,
		googlesql.ASTNodeKindAstCopyDataSource,
		googlesql.ASTNodeKindAstGraphElementTable,
		googlesql.ASTNodeKindAstCreateRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstAlterRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstDropRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstDropAllRowAccessPoliciesStatement,
		googlesql.ASTNodeKindAstAuxLoadDataStatement,
		googlesql.ASTNodeKindAstForeignKeyReference,
		googlesql.ASTNodeKindAstCloneDataStatement:
		s.indexTablePathChild(id)
	default:
	}
}

func (s *ScopeIndex) indexWithClause(withID uint32) {
	scopeNode := enclosingCTEScope(s.ast, withID)
	isRec := (s.ast.Nodes[withID].Flags & FlagRecursive) != 0

	s.ast.ForEachChild(withID, func(entryID uint32) bool {
		if s.ast.Kind(entryID) != googlesql.ASTNodeKindAstWithClauseEntry {
			return true
		}

		aqID := s.ast.ChildByKind(entryID, googlesql.ASTNodeKindAstAliasedQuery)
		if aqID == InvalidNode {
			return true
		}

		nameID := s.ast.ChildByKind(aqID, googlesql.ASTNodeKindAstIdentifier)
		if nameID == InvalidNode {
			return true
		}

		name := s.identName(nameID)
		queryID := s.ast.ChildByKind(aqID, googlesql.ASTNodeKindAstQuery)
		s.ctes = append(s.ctes, CTEEntry{
			Name:           name,
			LowerName:      strings.ToLower(name),
			WithClauseNode: withID,
			EntryNode:      entryID,
			NameNode:       nameID,
			QueryNode:      queryID,
			ScopeNode:      scopeNode,
			IsRecursive:    isRec,
		})

		return true
	})
}

func (s *ScopeIndex) indexTablePathExpr(id uint32) {
	scopeNode := enclosingTableScope(s.ast, id)
	pathID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
	unnestID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstUnnestExpression)
	aliasID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstAlias)
	withOffID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstWithOffset)

	var parts []string
	if pathID != InvalidNode {
		parts = s.pathParts(pathID)
		n := s.ast.Nodes[pathID]
		s.tableRefs = append(s.tableRefs, TableRefEntry{
			Node:      id,
			PathNode:  pathID,
			ScopeNode: scopeNode,
			Parts:     parts,
			Start:     n.Start,
			End:       n.End,
		})
	}

	alias, hasExplicit := s.aliasName(aliasID)
	if !hasExplicit && len(parts) > 0 && unnestID == InvalidNode {
		alias = parts[len(parts)-1]
	}

	s.appendFromByScope(scopeNode, FromTableEntry{
		Node:             id,
		PathNode:         pathID,
		AliasNode:        aliasID,
		ScopeNode:        scopeNode,
		Parts:            parts,
		Alias:            alias,
		LowerAlias:       strings.ToLower(alias),
		HasExplicitAlias: hasExplicit,
		IsUnnest:         unnestID != InvalidNode,
	})

	s.indexWithOffsetAlias(scopeNode, id, withOffID)
}

func (s *ScopeIndex) indexTableSubquery(id uint32) {
	scopeNode := enclosingTableScope(s.ast, id)
	aliasID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstAlias)
	alias, hasExplicit := s.aliasName(aliasID)

	s.appendFromByScope(scopeNode, FromTableEntry{
		Node:             id,
		PathNode:         InvalidNode,
		AliasNode:        aliasID,
		ScopeNode:        scopeNode,
		Alias:            alias,
		LowerAlias:       strings.ToLower(alias),
		HasExplicitAlias: hasExplicit,
		IsSubquery:       true,
	})
}

func (s *ScopeIndex) indexUnnestOptAlias(id uint32) {
	scopeNode := enclosingTableScope(s.ast, id)
	aliasID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstAlias)
	withOffID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstWithOffset)
	alias, hasExplicit := s.aliasName(aliasID)

	s.appendFromByScope(scopeNode, FromTableEntry{
		Node:             id,
		PathNode:         InvalidNode,
		AliasNode:        aliasID,
		ScopeNode:        scopeNode,
		Alias:            alias,
		LowerAlias:       strings.ToLower(alias),
		HasExplicitAlias: hasExplicit,
		IsUnnest:         true,
	})

	s.indexWithOffsetAlias(scopeNode, id, withOffID)
}

func (s *ScopeIndex) indexTablePathChild(id uint32) {
	pathID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
	s.appendTablePathRef(id, pathID)
}

func (s *ScopeIndex) indexSecondTablePathChild(id uint32) {
	first := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
	if first == InvalidNode {
		return
	}

	for c := s.ast.Nodes[first].NextSibling; c != InvalidNode; c = s.ast.Nodes[c].NextSibling {
		if s.ast.Kind(c) == googlesql.ASTNodeKindAstPathExpression {
			s.appendTablePathRef(id, c)

			return
		}
	}
}

func (s *ScopeIndex) appendTablePathRef(nodeID, pathID uint32) {
	if pathID == InvalidNode {
		return
	}

	parts := s.pathParts(pathID)
	if len(parts) == 0 {
		return
	}

	n := s.ast.Nodes[pathID]
	s.tableRefs = append(s.tableRefs, TableRefEntry{
		Node:      nodeID,
		PathNode:  pathID,
		ScopeNode: enclosingTableScope(s.ast, nodeID),
		Parts:     parts,
		Start:     n.Start,
		End:       n.End,
	})
}

func (s *ScopeIndex) indexDMLTarget(id uint32) {
	pathID := s.ast.Nodes[id].FirstChild
	if pathID != InvalidNode && s.ast.Kind(pathID) != googlesql.ASTNodeKindAstPathExpression {
		pathID = InvalidNode
	}

	aliasID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstAlias)
	if pathID == InvalidNode && aliasID == InvalidNode {
		return
	}

	var parts []string
	if pathID != InvalidNode {
		parts = s.pathParts(pathID)
		n := s.ast.Nodes[pathID]
		s.tableRefs = append(s.tableRefs, TableRefEntry{
			Node:      id,
			PathNode:  pathID,
			ScopeNode: id,
			Parts:     parts,
			Start:     n.Start,
			End:       n.End,
		})
	}

	alias, hasExplicit := s.aliasName(aliasID)
	if !hasExplicit && len(parts) > 0 {
		alias = parts[len(parts)-1]
	}

	s.appendFromByScope(id, FromTableEntry{
		Node:             id,
		PathNode:         pathID,
		AliasNode:        aliasID,
		ScopeNode:        id,
		Parts:            parts,
		Alias:            alias,
		LowerAlias:       strings.ToLower(alias),
		HasExplicitAlias: hasExplicit,
	})
}

func (s *ScopeIndex) indexWithOffsetAlias(scopeNode, parentNode, withOffID uint32) {
	if withOffID == InvalidNode {
		return
	}

	offAliasID := s.ast.ChildByKind(withOffID, googlesql.ASTNodeKindAstAlias)
	offAlias, hasExplicit := s.aliasName(offAliasID)
	if !hasExplicit {
		offAlias = "offset"
	}

	s.appendFromByScope(scopeNode, FromTableEntry{
		Node:             parentNode,
		PathNode:         InvalidNode,
		AliasNode:        offAliasID,
		ScopeNode:        scopeNode,
		Alias:            offAlias,
		LowerAlias:       strings.ToLower(offAlias),
		HasExplicitAlias: hasExplicit,
		IsUnnest:         true,
		IsWithOffset:     true,
	})
}

func (s *ScopeIndex) indexPivotOrUnpivotAlias(id uint32) {
	aliasID := s.ast.ChildByKind(id, googlesql.ASTNodeKindAstAlias)
	alias, hasExplicit := s.aliasName(aliasID)
	if !hasExplicit {
		return
	}

	scopeNode := enclosingTableScope(s.ast, id)
	s.appendFromByScope(scopeNode, FromTableEntry{
		Node:             id,
		PathNode:         InvalidNode,
		AliasNode:        aliasID,
		ScopeNode:        scopeNode,
		Alias:            alias,
		LowerAlias:       strings.ToLower(alias),
		HasExplicitAlias: true,
	})
}

func (s *ScopeIndex) indexSelectColumn(colID uint32) {
	selectNode := enclosingSelectOrPipe(s.ast, colID)
	if selectNode == InvalidNode {
		return
	}

	aliasID := s.ast.ChildByKind(colID, googlesql.ASTNodeKindAstAlias)
	alias, _ := s.aliasName(aliasID)

	exprID := InvalidNode
	s.ast.ForEachChild(colID, func(cid uint32) bool {
		ck := s.ast.Kind(cid)
		if ck != googlesql.ASTNodeKindAstAlias && ck != googlesql.ASTNodeKindAstGroupingItemOrder {
			exprID = cid
			return false
		}

		return true
	})

	s.appendSelectByNode(selectNode, SelectAliasEntry{
		SelectNode: selectNode,
		ColumnNode: colID,
		ExprNode:   exprID,
		AliasNode:  aliasID,
		Alias:      alias,
		LowerAlias: strings.ToLower(alias),
	})
}

func (s *ScopeIndex) indexWindowDef(defID uint32) {
	nameID := s.ast.ChildByKind(defID, googlesql.ASTNodeKindAstIdentifier)
	if nameID == InvalidNode {
		return
	}

	scopeNode := enclosingTableScope(s.ast, defID)
	specID := s.ast.ChildByKind(defID, googlesql.ASTNodeKindAstWindowSpecification)
	name := s.identName(nameID)

	s.appendWindowByScope(scopeNode, WindowDefEntry{
		ScopeNode: scopeNode,
		DefNode:   defID,
		NameNode:  nameID,
		SpecNode:  specID,
		Name:      name,
		LowerName: strings.ToLower(name),
	})
}

func (s *ScopeIndex) indexPathColRef(id uint32) {
	parent := s.ast.Nodes[id].Parent
	if parent == InvalidNode || isNonColumnPathParent(s.ast, parent, id) {
		return
	}

	parts := s.pathParts(id)
	if len(parts) == 0 {
		return
	}

	scopeNode := enclosingTableScope(s.ast, id)
	var qualifier string
	if len(parts) >= 2 {
		qualifier = parts[0]
	}

	entry := ColRefEntry{
		Node:        id,
		ScopeNode:   scopeNode,
		Parts:       parts,
		Qualifier:   qualifier,
		IsQualified: len(parts) >= 2,
	}
	s.colRefs = append(s.colRefs, entry)
}

func (s *ScopeIndex) indexStandaloneIdentColRef(id uint32) {
	parent := s.ast.Nodes[id].Parent
	if parent == InvalidNode || isNonColumnIdentParent(s.ast, parent, id) {
		return
	}

	name := s.identName(id)
	if name == "" {
		return
	}

	scopeNode := enclosingTableScope(s.ast, id)
	entry := ColRefEntry{
		Node:      id,
		ScopeNode: scopeNode,
		Parts:     s.storeParts(name),
	}
	s.colRefs = append(s.colRefs, entry)
}

func (s *ScopeIndex) indexVarDecl(declID uint32) {
	blockNode := enclosingBeginEndBlock(s.ast, declID)
	listID := s.ast.ChildByKind(declID, googlesql.ASTNodeKindAstIdentifierList)
	if listID == InvalidNode {
		return
	}

	s.ast.ForEachChild(listID, func(cid uint32) bool {
		if s.ast.Kind(cid) != googlesql.ASTNodeKindAstIdentifier {
			return true
		}

		name := s.identName(cid)
		idx := len(s.declaredVars)
		s.declaredVars = append(s.declaredVars, VarDeclEntry{
			DeclNode:  declID,
			NameNode:  cid,
			BlockNode: blockNode,
			Name:      name,
			LowerName: strings.ToLower(name),
		})
		s.appendVarByBlock(blockNode, idx)

		return true
	})
}

func (s *ScopeIndex) indexTempTable(createID uint32) {
	if (s.ast.Nodes[createID].Flags & FlagTemp) == 0 {
		return
	}

	pathID := s.ast.ChildByKind(createID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == InvalidNode {
		return
	}

	parts := s.pathParts(pathID)
	if len(parts) == 0 {
		return
	}

	lowerPath := strings.ToLower(strings.Join(parts, "."))
	s.tempTables = append(s.tempTables, TempTableEntry{
		CreateNode: createID,
		PathNode:   pathID,
		Parts:      parts,
		LowerPath:  lowerPath,
	})
	s.addTempTablePathFold(lowerPath)
	if len(parts) == 1 {
		if after, ok := strings.CutPrefix(lowerPath, "_session."); ok {
			s.addTempTablePathFold(after)
		} else {
			s.addTempTablePathFold("_session." + lowerPath)
		}
	} else if len(parts) == 2 && strings.EqualFold(parts[0], "_session") {
		s.addTempTablePathFold(strings.ToLower(parts[1]))
	}
}

// pathParts returns s.ast.PathParts(pathID), stored in the part arena.
func (s *ScopeIndex) pathParts(pathID uint32) []string {
	a := s.ast
	if a.Kind(pathID) != googlesql.ASTNodeKindAstPathExpression {
		return nil
	}

	start := len(s.partArena)
	for c := a.Nodes[pathID].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == googlesql.ASTNodeKindAstIdentifier {
			s.partArena = append(s.partArena, a.pathPart(c))
		}
	}

	return s.arenaSlice(start)
}

// storeParts returns parts as a slice of the part arena.
func (s *ScopeIndex) storeParts(parts ...string) []string {
	start := len(s.partArena)
	s.partArena = append(s.partArena, parts...)

	return s.arenaSlice(start)
}

func (s *ScopeIndex) arenaSlice(start int) []string {
	end := len(s.partArena)
	if end == start {
		return nil
	}

	return s.partArena[start:end:end]
}

func (s *ScopeIndex) identName(id uint32) string {
	if id == InvalidNode {
		return ""
	}
	if p := s.ast.Payload(id); p != "" {
		return p
	}

	return s.ast.Text(id)
}

func (s *ScopeIndex) aliasName(aliasID uint32) (string, bool) {
	if aliasID == InvalidNode {
		return "", false
	}

	identID := s.ast.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier)
	if identID == InvalidNode {
		return "", false
	}

	return s.identName(identID), true
}

func enclosingCTEScope(a *FlatAST, id uint32) uint32 {
	for cur := a.Nodes[id].Parent; cur != InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstSubpipeline,
			googlesql.ASTNodeKindAstFromQuery:
			return cur
		default:
		}
	}

	return 0
}

func enclosingTableScope(a *FlatAST, id uint32) uint32 {
	for cur := a.Nodes[id].Parent; cur != InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstSelect,
			googlesql.ASTNodeKindAstFromQuery,
			googlesql.ASTNodeKindAstSubpipeline,
			googlesql.ASTNodeKindAstDeleteStatement,
			googlesql.ASTNodeKindAstUpdateStatement,
			googlesql.ASTNodeKindAstMergeStatement,
			googlesql.ASTNodeKindAstQuery:
			return cur
		default:
		}
	}

	return 0
}

func enclosingSelectOrPipe(a *FlatAST, id uint32) uint32 {
	for cur := a.Nodes[id].Parent; cur != InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstPipeSelect:
			return cur
		default:
		}
	}

	return InvalidNode
}

func enclosingBeginEndBlock(a *FlatAST, id uint32) uint32 {
	for cur := a.Nodes[id].Parent; cur != InvalidNode; cur = a.Nodes[cur].Parent {
		if a.Kind(cur) == googlesql.ASTNodeKindAstBeginEndBlock {
			return cur
		}
	}

	return 0
}

func isNonColumnPathParent(a *FlatAST, parent, id uint32) bool {
	pk := a.Kind(parent)
	switch pk {
	case googlesql.ASTNodeKindAstTablePathExpression,
		googlesql.ASTNodeKindAstSimpleType,
		googlesql.ASTNodeKindAstSimpleColumnSchema,
		googlesql.ASTNodeKindAstArrayColumnSchema,
		googlesql.ASTNodeKindAstStructColumnSchema,
		googlesql.ASTNodeKindAstMapColumnSchema,
		googlesql.ASTNodeKindAstRangeColumnSchema,
		googlesql.ASTNodeKindAstSystemVariableExpr,
		googlesql.ASTNodeKindAstCallStatement,
		googlesql.ASTNodeKindAstCloneDataSource,
		googlesql.ASTNodeKindAstCopyDataSource,
		googlesql.ASTNodeKindAstGraphElementTable,
		googlesql.ASTNodeKindAstGraphNodeTableReference,
		googlesql.ASTNodeKindAstGraphTableQuery,
		googlesql.ASTNodeKindAstGqlGraphPatternQuery,
		googlesql.ASTNodeKindAstGqlLinearOpsQuery,
		googlesql.ASTNodeKindAstModelClause,
		googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstPipeCreateTable,
		googlesql.ASTNodeKindAstPipeInsert,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstWithConnectionClause,
		googlesql.ASTNodeKindAstConnectionClause,
		googlesql.ASTNodeKindAstFunctionDeclaration,
		googlesql.ASTNodeKindAstUnpivotClause,
		googlesql.ASTNodeKindAstSelectAs,
		googlesql.ASTNodeKindAstForeignKeyReference,
		googlesql.ASTNodeKindAstSequenceArg,
		googlesql.ASTNodeKindAstRenameToClause,
		googlesql.ASTNodeKindAstTableAndColumnInfo,
		googlesql.ASTNodeKindAstSpannerInterleaveClause,
		googlesql.ASTNodeKindAstBracedConstructorLhs,
		googlesql.ASTNodeKindAstHintEntry,
		googlesql.ASTNodeKindAstOptionsEntry:
		return true

	case googlesql.ASTNodeKindAstPathExpressionList:
		return a.Kind(a.Nodes[parent].Parent) == googlesql.ASTNodeKindAstUnpivotClause

	case googlesql.ASTNodeKindAstFunctionCall,
		googlesql.ASTNodeKindAstTvf,
		googlesql.ASTNodeKindAstExtractExpression,
		googlesql.ASTNodeKindAstLambda:
		return a.Nodes[parent].FirstChild == id

	case googlesql.ASTNodeKindAstStructConstructorWithParens:
		gp := a.Nodes[parent].Parent
		return gp != InvalidNode &&
			a.Kind(gp) == googlesql.ASTNodeKindAstLambda &&
			a.Nodes[gp].FirstChild == parent

	case googlesql.ASTNodeKindAstNewConstructorArg,
		googlesql.ASTNodeKindAstDotGeneralizedField:
		return a.Nodes[parent].FirstChild != id

	case googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstMergeStatement,
		googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstTruncateStatement:
		return a.Nodes[parent].FirstChild == id

	default:
		return isDDLOrScriptStatementKind(pk)
	}
}

func isNonColumnIdentParent(a *FlatAST, parent, id uint32) bool {
	pk := a.Kind(parent)
	switch pk {
	case googlesql.ASTNodeKindAstPathExpression,
		googlesql.ASTNodeKindAstAlias,
		googlesql.ASTNodeKindAstIntoAlias,
		googlesql.ASTNodeKindAstAliasedQuery,
		googlesql.ASTNodeKindAstAliasedGroupRows,
		googlesql.ASTNodeKindAstForInStatement,
		googlesql.ASTNodeKindAstIdentifierList,
		googlesql.ASTNodeKindAstColumnList,
		googlesql.ASTNodeKindAstColumnWithOptions,
		googlesql.ASTNodeKindAstWindowDefinition,
		googlesql.ASTNodeKindAstWindowSpecification,
		googlesql.ASTNodeKindAstStructField,
		googlesql.ASTNodeKindAstStructColumnField,
		googlesql.ASTNodeKindAstStructConstructorArg,
		googlesql.ASTNodeKindAstParameterExpr,
		googlesql.ASTNodeKindAstLabel,
		googlesql.ASTNodeKindAstGraphElementLabel,
		googlesql.ASTNodeKindAstGraphElementLabelAndProperties,
		googlesql.ASTNodeKindAstGraphElementPatternFiller,
		googlesql.ASTNodeKindAstGraphPathPattern,
		googlesql.ASTNodeKindAstGraphNodeTableReference,
		googlesql.ASTNodeKindAstFunctionDeclaration,
		googlesql.ASTNodeKindAstFunctionParameter,
		googlesql.ASTNodeKindAstTvfSchemaColumn,
		googlesql.ASTNodeKindAstColumnDefinition,
		googlesql.ASTNodeKindAstColumnPosition,
		googlesql.ASTNodeKindAstGqlNamedCall,
		googlesql.ASTNodeKindAstGqlLetVariableDefinition,
		googlesql.ASTNodeKindAstRowPatternVariable,
		googlesql.ASTNodeKindAstHintEntry,
		googlesql.ASTNodeKindAstOptionsEntry,
		googlesql.ASTNodeKindAstWithModifier,
		googlesql.ASTNodeKindAstPipeRenameItem,
		googlesql.ASTNodeKindAstCollate,
		googlesql.ASTNodeKindAstTransactionIsolationLevel,
		googlesql.ASTNodeKindAstPrivilege,
		googlesql.ASTNodeKindAstOnConflictClause,
		googlesql.ASTNodeKindAstForeignKeyColumnAttribute,
		googlesql.ASTNodeKindAstPrimaryKey,
		googlesql.ASTNodeKindAstPrimaryKeyElement,
		googlesql.ASTNodeKindAstForeignKey,
		googlesql.ASTNodeKindAstCheckConstraint:
		return true

	case googlesql.ASTNodeKindAstExtractExpression,
		googlesql.ASTNodeKindAstNamedArgument,
		googlesql.ASTNodeKindAstSampleClause,
		googlesql.ASTNodeKindAstGraphPropertyNameAndValue,
		googlesql.ASTNodeKindAstSingleAssignment,
		googlesql.ASTNodeKindAstGqlFor:
		return a.Nodes[parent].FirstChild == id

	case googlesql.ASTNodeKindAstDotIdentifier,
		googlesql.ASTNodeKindAstStarReplaceItem,
		googlesql.ASTNodeKindAstIntervalExpr,
		googlesql.ASTNodeKindAstNewConstructorArg:
		return a.Nodes[parent].FirstChild != id

	default:
		return isDDLOrScriptStatementKind(pk)
	}
}

func isDDLOrScriptStatementKind(pk googlesql.ASTNodeKind) bool {
	if isCreateStatementWithBaseModifiers(pk) || isIfExistsOrNotExistsNode(pk) {
		return true
	}

	switch pk {
	case googlesql.ASTNodeKindAstCreateIndexStatement,
		googlesql.ASTNodeKindAstCreateFunctionStatement,
		googlesql.ASTNodeKindAstCreateProcedureStatement,
		googlesql.ASTNodeKindAstCreateSequenceStatement,
		googlesql.ASTNodeKindAstCreateLocalityGroupStatement,
		googlesql.ASTNodeKindAstDropStatement,
		googlesql.ASTNodeKindAstDropAllRowAccessPoliciesStatement,
		googlesql.ASTNodeKindAstDropPrivilegeRestrictionStatement,
		googlesql.ASTNodeKindAstUndropStatement,
		googlesql.ASTNodeKindAstRenameStatement,
		googlesql.ASTNodeKindAstExportDataStatement,
		googlesql.ASTNodeKindAstExportModelStatement,
		googlesql.ASTNodeKindAstExportMetadataStatement,
		googlesql.ASTNodeKindAstAuxLoadDataStatement,
		googlesql.ASTNodeKindAstDefineTableStatement,
		googlesql.ASTNodeKindAstImportStatement,
		googlesql.ASTNodeKindAstModuleStatement,
		googlesql.ASTNodeKindAstDescribeStatement,
		googlesql.ASTNodeKindAstShowStatement,
		googlesql.ASTNodeKindAstGrantStatement,
		googlesql.ASTNodeKindAstRevokeStatement,
		googlesql.ASTNodeKindAstStartBatchStatement,
		googlesql.ASTNodeKindAstCloneDataStatement,
		googlesql.ASTNodeKindAstRunStatement,
		googlesql.ASTNodeKindAstAlterAllRowAccessPoliciesStatement,
		googlesql.ASTNodeKindAstDefineMacroStatement:
		return true
	default:
		return false
	}
}
