package sqlir

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// ReplayOverlay replays previously extracted top-level script variables,
// overlay tables, and routines into s (for example, on an incremental cache hit
// or ephemeral hover/completion analysis). Must be called under wasm.WithLock.
func (s *ScriptAnalyzer) ReplayOverlay(
	vars []DeclaredVarInfo,
	tables []TempTableInfo,
	routines []catalog.ScriptRoutine,
) {
	if s == nil || s.overlay == nil {
		return
	}

	var stackBuf [256]byte
	changedVar, varDigestChanged := s.replayDeclaredVars(vars, stackBuf[:0])
	tblDigestChanged := s.replayOverlayTables(tables, stackBuf[:0])
	routineDigestChanged := s.replayRoutines(routines, stackBuf[:0])

	if varDigestChanged || tblDigestChanged || routineDigestChanged {
		s.recomputeOverlayDigest()
	}

	if changedVar {
		s.catStale = true
	}
}

func (s *ScriptAnalyzer) replayDeclaredVars(vars []DeclaredVarInfo, scratch []byte) (changedVar, digestChanged bool) {
	for _, dv := range vars {
		if dv.BlockScoped {
			if s.trackDecls {
				s.allDeclVars = append(s.allDeclVars, dv)
			}

			continue
		}

		typNode, err := catalog.AnalyzeType(dv.TypeSQL, s.analyzerOpts, s.tf)
		if err != nil || isNilResolvedNode(typNode) {
			continue
		}

		if s.overlay.AddVariable(dv.Name, typNode) == nil {
			changedVar = true
			if s.trackDecls {
				s.declaredVars[strings.ToLower(dv.Name)] = dv
				s.allDeclVars = append(s.allDeclVars, dv)
				s.recordVarDigest(dv.Name, dv.TypeSQL, scratch)
				digestChanged = true
			}
		}
	}

	return changedVar, digestChanged
}

func (s *ScriptAnalyzer) replayOverlayTables(tables []TempTableInfo, scratch []byte) bool {
	digestChanged := false
	for _, tt := range tables {
		if tt.Dropped {
			if s.replayDroppedOverlayTable(tt, scratch) {
				digestChanged = true
			}

			continue
		}

		if tt.Meta == nil {
			continue
		}

		_ = s.overlay.AddTableMeta(tt.Meta)
		s.putOverlayTable(overlayTableKey(tt.Meta), tt.Meta)
		if s.trackDecls {
			s.allTempTbls = append(s.allTempTbls, tt)
			s.recordTableDigest(&tt, scratch)
			digestChanged = true
		}
	}

	return digestChanged
}

func (s *ScriptAnalyzer) replayDroppedOverlayTable(tt TempTableInfo, scratch []byte) bool {
	defProj, defDS := s.defaultProjectDataset()
	if !tt.IsTemp {
		if prev := s.overlayTables[tt.Ref.IdentityKey()]; prev == nil || prev.IsTemp {
			if !s.trackDecls {
				return false
			}

			s.allTempTbls = append(s.allTempTbls, tt)
			s.recordTableDigest(&tt, scratch)

			return true
		}
	}

	if s.overlay.RemoveTable(tempTableDropParts(tt), defProj, defDS) {
		s.catStale = true
	}
	s.deleteOverlayTableRefs(tt.Ref, defProj, defDS, tt.IsTemp)
	if !s.trackDecls {
		return false
	}

	s.allTempTbls = append(s.allTempTbls, tt)
	s.recordTableDigest(&tt, scratch)

	return true
}

func tempTableDropParts(tt TempTableInfo) []string {
	if tt.IsTemp {
		return []string{"_SESSION", tt.Ref.Table}
	}

	var parts []string
	if tt.Ref.Project != "" {
		parts = append(parts, tt.Ref.Project)
	}
	if tt.Ref.Dataset != "" {
		parts = append(parts, tt.Ref.Dataset)
	}
	if tt.Ref.Table != "" {
		parts = append(parts, tt.Ref.Table)
	}

	return parts
}

// ReplayRoutineDecls appends cached routine declaration spans onto s when
// replaying a cached statement hit.
func (s *ScriptAnalyzer) ReplayRoutineDecls(decls []RoutineDeclInfo) {
	if s == nil || !s.trackDecls || len(decls) == 0 {
		return
	}

	s.allRoutineDecls = append(s.allRoutineDecls, decls...)
}

func (s *ScriptAnalyzer) replayRoutines(routines []catalog.ScriptRoutine, scratch []byte) bool {
	digestChanged := false
	for _, r := range routines {
		s.overlay.AddRoutine(r)
		if s.trackDecls {
			s.allRoutines = append(s.allRoutines, r)
			s.recordRoutineDigest(&r, scratch)
			digestChanged = true
		}
	}

	return digestChanged
}

func overlayTableKey(meta *catalog.TableMeta) string {
	if meta.IsTemp {
		return meta.Ref.NormalizedKey()
	}
	return meta.Ref.IdentityKey()
}

func (s *ScriptAnalyzer) putOverlayTable(key string, meta *catalog.TableMeta) {
	if s.overlayTables == nil {
		s.overlayTables = make(map[string]*catalog.TableMeta)
	}

	s.overlayTables[key] = meta
}

func (s *ScriptAnalyzer) registerDeclaredVarsLocked(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	decl *googlesql.ASTVariableDeclaration,
	res *ScriptStatementResult,
) {
	varList, err := decl.VariableList()
	if err != nil || isNilASTNode(varList) {
		return
	}

	typeSQL, typeName, resolvedType := s.resolveDeclaredVarTypeLocked(stmtSQL, decl)
	if !s.trackDecls && isNilResolvedNode(resolvedType) {
		return
	}

	added := false
	digestChanged := false
	var stackBuf [256]byte

	walkASTChildrenLocked(varList, func(child googlesql.ASTNode) {
		id, ok := child.(*googlesql.ASTIdentifier)
		if !ok || isNilASTNode(id) {
			return
		}

		varAdded, topLevel := s.registerSingleDeclaredVarLocked(
			om, shadowStart, id, typeSQL, typeName, resolvedType, stackBuf[:0], res,
		)
		if varAdded {
			added = true
		}
		if topLevel {
			digestChanged = true
		}
	})

	if digestChanged {
		s.recomputeOverlayDigest()
	}

	if added {
		s.catStale = true
	}
}

func (s *ScriptAnalyzer) resolveDeclaredVarTypeLocked(
	stmtSQL string,
	decl *googlesql.ASTVariableDeclaration,
) (typeSQL, typeName string, resolvedType googlesql.Googlesql_TypeNode) {
	typeNode, err := decl.Type()
	if err == nil && !isNilASTNode(typeNode) {
		if ts, te, ok := astNodeByteRangeLocked(typeNode); ok && te <= len(stmtSQL) {
			typeSQL = strings.TrimSpace(stmtSQL[ts:te])
		}
	}

	if typeSQL != "" {
		rt, rtErr := catalog.AnalyzeType(typeSQL, s.analyzerOpts, s.tf)
		if rtErr == nil && !isNilResolvedNode(rt) {
			resolvedType = rt
			if s.trackDecls {
				typeName = formatGoogleSQLTypeLocked(rt)
			}
		}
	} else if rt := s.inferDeclaredVarTypeFromDefaultLocked(stmtSQL, decl); !isNilResolvedNode(rt) {
		resolvedType = rt
		typeSQL = formatGoogleSQLTypeLocked(rt)
		if s.trackDecls {
			typeName = typeSQL
		}
	}

	if s.trackDecls && typeName == "" {
		typeName = typeSQL
	}

	return typeSQL, typeName, resolvedType
}

// inferDeclaredVarTypeFromDefaultLocked resolves the type of a DECLARE without
// an explicit type (e.g. DECLARE x DEFAULT 1; or DECLARE n DEFAULT (SELECT COUNT(*) FROM t);)
// by analyzing its default expression against the current script catalog.
func (s *ScriptAnalyzer) inferDeclaredVarTypeFromDefaultLocked(
	stmtSQL string,
	decl *googlesql.ASTVariableDeclaration,
) googlesql.Googlesql_TypeNode {
	dv, err := decl.DefaultValue()
	if err != nil || isNilASTNode(dv) {
		return nil
	}

	ds, de, ok := astNodeByteRangeLocked(dv)
	if !ok || de > len(stmtSQL) {
		return nil
	}

	exprSQL := strings.TrimSpace(stmtSQL[ds:de])
	if exprSQL == "" || strings.Contains(exprSQL, "__bqpls_expr_") {
		return nil
	}

	out, aErr := googlesql.AnalyzeStatement("SELECT "+exprSQL, s.analyzerOpts, s.Catalog().GoogleSQLCatalog(), s.tf)
	if aErr != nil || out == nil {
		return nil
	}

	rs, rsErr := out.ResolvedStatement()
	if rsErr != nil || isNilResolvedNode(rs) {
		return nil
	}

	qStmt, ok := rs.(*googlesql.ResolvedQueryStmt)
	if !ok || isNilResolvedNode(qStmt) {
		return nil
	}

	cols, colErr := qStmt.OutputColumnList()
	if colErr != nil || len(cols) == 0 || isNilResolvedNode(cols[0]) {
		return nil
	}

	rc, rcErr := cols[0].Column()
	if rcErr != nil || isNilResolvedNode(rc) {
		return nil
	}

	tp, tpErr := rc.Type()
	if tpErr != nil || isNilResolvedNode(tp) {
		return nil
	}

	return tp
}

func (s *ScriptAnalyzer) registerSingleDeclaredVarLocked(
	om *syntax.OffsetMap,
	shadowStart int,
	id *googlesql.ASTIdentifier,
	typeSQL, typeName string,
	resolvedType googlesql.Googlesql_TypeNode,
	scratch []byte,
	res *ScriptStatementResult,
) (added, topLevelDigestChanged bool) {
	name, err := id.GetAsString()
	if err != nil || name == "" {
		return false, false
	}

	inBlock := len(s.blockScopes) > 0
	if !s.trackDecls {
		return s.bindOverlayVarOnly(name, resolvedType, inBlock), false
	}

	ls, le, _ := astNodeByteRangeLocked(id)
	os, oe := shadowSpanToBestOrig(om, shadowStart+ls, shadowStart+le)
	info := DeclaredVarInfo{
		Name:       name,
		TypeSQL:    typeSQL,
		TypeName:   typeName,
		LocalStart: ls,
		LocalEnd:   le,
		OrigSpan:   syntax.ByteSpan{Start: os, End: oe},
	}

	if inBlock {
		frame := &s.blockScopes[len(s.blockScopes)-1]
		info.BlockScoped = true
		info.LocalScopeEnd = frame.localEnd
		info.ScopeSpan = syntax.ByteSpan{Start: os, End: frame.origEnd}

		if !isNilResolvedNode(resolvedType) {
			if unbind, bindErr := s.overlay.BindVariable(name, resolvedType); bindErr == nil {
				frame.unbinds = append(frame.unbinds, unbind)
				added = true
			}
		}

		lower := strings.ToLower(name)
		prev, hadPrev := s.declaredVars[lower]
		frame.restores = append(frame.restores, blockVarRestore{
			lower:   lower,
			prev:    prev,
			hadPrev: hadPrev,
		})
		s.declaredVars[lower] = info
	} else {
		if !isNilResolvedNode(resolvedType) {
			if s.overlay.AddVariable(name, resolvedType) == nil {
				added = true
				s.recordVarDigest(name, typeSQL, scratch)
				topLevelDigestChanged = true
			}
		}

		s.declaredVars[strings.ToLower(name)] = info
	}

	s.allDeclVars = append(s.allDeclVars, info)
	res.DeclaredVars = append(res.DeclaredVars, info)

	return added, topLevelDigestChanged
}

func (s *ScriptAnalyzer) bindOverlayVarOnly(
	name string,
	resolvedType googlesql.Googlesql_TypeNode,
	inBlock bool,
) bool {
	if isNilResolvedNode(resolvedType) {
		return false
	}

	if inBlock {
		unbind, bindErr := s.overlay.BindVariable(name, resolvedType)
		if bindErr != nil {
			return false
		}

		top := len(s.blockScopes) - 1
		s.blockScopes[top].unbinds = append(s.blockScopes[top].unbinds, unbind)

		return true
	}

	return s.overlay.AddVariable(name, resolvedType) == nil
}

// registerRoutineFromResolvedLocked makes a function, table function, or
// procedure that rs defines visible to the statements after it.
func (s *ScriptAnalyzer) registerRoutineFromResolvedLocked(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	rs googlesql.ResolvedStatementNode,
	res *ScriptStatementResult,
) {
	if s.overlay == nil {
		return
	}

	r, ok := catalog.RoutineFromResolved(rs)
	if !ok {
		return
	}

	s.addScriptRoutine(r, routineDeclFromAST(om, shadowStart, astStmt, r), res)
}

// registerRoutineFromDeclarationLocked makes a routine whose CREATE statement
// failed to analyze visible to later statements, with the signature the
// statement declares, so its calls are checked against that signature instead
// of failing with "function not found".
func (s *ScriptAnalyzer) registerRoutineFromDeclarationLocked(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	flatAST *FlatAST,
	res *ScriptStatementResult,
) {
	if s.overlay == nil {
		return
	}

	r, ok := RoutineFromDeclaration(flatAST, func(name, typeSQL string) (catalog.ColumnMeta, bool) {
		return catalog.DeclaredColumn(name, typeSQL, s.analyzerOpts, s.tf)
	})
	if !ok {
		return
	}

	s.addScriptRoutine(r, routineDeclFromAST(om, shadowStart, astStmt, r), res)
}

func (s *ScriptAnalyzer) addScriptRoutine(r catalog.ScriptRoutine, decl *RoutineDeclInfo, res *ScriptStatementResult) {
	if s.trackDecls {
		r = r.WithFingerprint()
	}

	s.overlay.AddRoutine(r)
	if !s.trackDecls {
		return
	}

	s.allRoutines = append(s.allRoutines, r)
	res.Routines = append(res.Routines, r)
	if decl != nil {
		s.allRoutineDecls = append(s.allRoutineDecls, *decl)
		res.RoutineDecls = append(res.RoutineDecls, *decl)
	}
	var stackBuf [256]byte
	s.recordRoutineDigest(&r, stackBuf[:0])
	s.recomputeOverlayDigest()
}

func routineDeclFromAST(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	r catalog.ScriptRoutine,
) *RoutineDeclInfo {
	nameNode := routineDeclNameNode(astStmt)
	if isNilASTNode(nameNode) {
		return nil
	}

	ls, le, ok := astNodeByteRangeLocked(nameNode)
	if !ok {
		return nil
	}

	os, oe := shadowSpanToBestOrig(om, shadowStart+ls, shadowStart+le)
	stmtLocalSpan := syntax.ByteSpan{Start: ls, End: le}
	stmtOrigSpan := syntax.ByteSpan{Start: os, End: oe}
	if ss, se, hasStmt := astNodeByteRangeLocked(astStmt); hasStmt {
		stmtLocalSpan = syntax.ByteSpan{Start: ss, End: se}
		sos, soe := shadowSpanToBestOrig(om, shadowStart+ss, shadowStart+se)
		stmtOrigSpan = syntax.ByteSpan{Start: sos, End: soe}
	}

	return &RoutineDeclInfo{
		Kind:          r.Kind,
		Name:          slices.Clone(r.Name),
		LocalSpan:     syntax.ByteSpan{Start: ls, End: le},
		OrigSpan:      syntax.ByteSpan{Start: os, End: oe},
		StmtLocalSpan: stmtLocalSpan,
		StmtOrigSpan:  stmtOrigSpan,
	}
}

func routineDeclNameNode(astStmt googlesql.ASTStatementNode) googlesql.ASTNode {
	switch st := astStmt.(type) {
	case *googlesql.ASTCreateFunctionStatement:
		if !isNilASTNode(st) {
			if fd, err := st.FunctionDeclaration(); err == nil && !isNilASTNode(fd) {
				n, _ := fd.Name()

				return n
			}
		}
	case *googlesql.ASTCreateTableFunctionStatement:
		if !isNilASTNode(st) {
			if fd, err := st.FunctionDeclaration(); err == nil && !isNilASTNode(fd) {
				n, _ := fd.Name()

				return n
			}
		}
	case *googlesql.ASTCreateProcedureStatement:
		if !isNilASTNode(st) {
			n, _ := st.Name()

			return n
		}
	case *googlesql.ASTCreateModelStatement:
		if !isNilASTNode(st) {
			n, _ := st.Name()

			return n
		}
	}

	return nil
}

func (s *ScriptAnalyzer) registerTempTableFromResolvedLocked(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	rs googlesql.ResolvedStatementNode,
	res *ScriptStatementResult,
) {
	if s.overlay == nil {
		return
	}

	if dropStmt, ok := rs.(*googlesql.ResolvedDropStmt); ok && !isNilResolvedNode(dropStmt) {
		objType, _ := dropStmt.ObjectType()
		if strings.EqualFold(objType, "TABLE") || strings.EqualFold(objType, "SNAPSHOT TABLE") {
			namePath, _ := dropStmt.NamePath()
			s.dropOverlayTableLocked(om, shadowStart, astStmt, namePath, res)
		}

		return
	}

	if alterStmt, ok := rs.(*googlesql.ResolvedAlterTableStmt); ok && !isNilResolvedNode(alterStmt) {
		s.applyAlterTableToOverlayLocked(om, shadowStart, astStmt, alterStmt, res)

		return
	}

	if setOptsStmt, ok := rs.(*googlesql.ResolvedAlterTableSetOptionsStmt); ok && !isNilResolvedNode(setOptsStmt) {
		s.applyAlterTableSetOptionsToOverlayLocked(om, shadowStart, astStmt, setOptsStmt, res)

		return
	}

	spec, ok := s.extractResolvedCreateTableLocked(rs)
	if !ok {
		return
	}

	defProj, defDS := s.defaultProjectDataset()
	ref := catalog.TableRefFromPath(spec.namePath, defProj, defDS)
	if ref.Table == "" {
		return
	}

	if !spec.isTemp && !spec.isReplace && s.store != nil {
		if _, exists := s.store.BorrowTable(ref); exists {
			return
		}
	}

	meta := buildOverlayTableMetaLocked(ref, spec)
	if err := s.overlay.AddTableMeta(meta); err != nil {
		return
	}

	s.putOverlayTable(overlayTableKey(meta), meta)
	if !s.trackDecls {
		return
	}

	localSpan, origSpan, stmtLocalSpan, stmtOrigSpan := extractDDLTableSpans(om, shadowStart, astStmt)

	info := TempTableInfo{
		Ref:           ref,
		Meta:          meta,
		LocalSpan:     localSpan,
		OrigSpan:      origSpan,
		StmtLocalSpan: stmtLocalSpan,
		StmtOrigSpan:  stmtOrigSpan,
		IsTemp:        spec.isTemp,
	}
	s.allTempTbls = append(s.allTempTbls, info)
	res.TempTables = append(res.TempTables, info)
	var stackBuf [256]byte
	s.recordTableDigest(&info, stackBuf[:0])
	s.recomputeOverlayDigest()
}

func (s *ScriptAnalyzer) dropOverlayTableLocked(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	namePath []string,
	res *ScriptStatementResult,
) {
	if s.overlay == nil || len(namePath) == 0 {
		return
	}

	defProj, defDS := s.defaultProjectDataset()
	ref := catalog.TableRefFromPath(namePath, defProj, defDS)
	if ref.Table == "" {
		return
	}

	norm := compactPathParts(namePath)
	isTempDrop := isOverlayTempDropPath(norm, defProj)
	hadTemp := s.hasTempOverlayTable(ref, defProj, defDS, isTempDrop)

	var removed bool
	if isTempDrop {
		removed = s.overlay.RemoveTable(norm, defProj, defDS)
	} else if prev := s.overlayTables[ref.IdentityKey()]; prev != nil && !prev.IsTemp {
		// Qualified permanent DROP TABLE must never evict a live temp table
		// that shares the default dataset key in s.overlay / s.overlayTables.
		removed = s.overlay.RemoveTable(norm, defProj, defDS)
	}
	s.deleteOverlayTableRefs(ref, defProj, defDS, isTempDrop)
	if removed {
		s.catStale = true
	}

	if !s.trackDecls || (!removed && !isTempDrop) {
		return
	}

	localSpan, origSpan, stmtLocalSpan, stmtOrigSpan := extractDDLTableSpans(om, shadowStart, astStmt)
	info := TempTableInfo{
		Ref:           ref,
		LocalSpan:     localSpan,
		OrigSpan:      origSpan,
		StmtLocalSpan: stmtLocalSpan,
		StmtOrigSpan:  stmtOrigSpan,
		Dropped:       true,
		IsTemp:        isTempDrop || hadTemp,
	}
	s.allTempTbls = append(s.allTempTbls, info)
	res.TempTables = append(res.TempTables, info)
	var stackBuf [256]byte
	s.recordTableDigest(&info, stackBuf[:0])
	s.recomputeOverlayDigest()
}

func compactPathParts(namePath []string) []string {
	norm := make([]string, 0, len(namePath))
	for _, p := range namePath {
		if p != "" {
			norm = append(norm, p)
		}
	}

	return norm
}

func isOverlayTempDropPath(norm []string, defProj string) bool {
	if len(norm) == 0 {
		return false
	}

	rawRef := catalog.TableRefFromPath(norm, "", "")
	if rawRef.Table == "" {
		return false
	}
	if rawRef.Project == "" && rawRef.Dataset == "" {
		return true
	}
	if strings.EqualFold(rawRef.Dataset, "_SESSION") &&
		(rawRef.Project == "" || defProj == "" || strings.EqualFold(rawRef.Project, defProj)) {
		return true
	}

	return false
}

func (s *ScriptAnalyzer) hasTempOverlayTable(ref catalog.TableRef, defProj, defDS string, isTempDrop bool) bool {
	if !isTempDrop {
		return false
	}
	if prev := s.overlayTables[ref.NormalizedKey()]; prev != nil && prev.IsTemp {
		return true
	}

	for _, ds := range []string{"_SESSION", defDS} {
		cand := catalog.TableRef{Project: defProj, Dataset: ds, Table: ref.Table}
		if prev := s.overlayTables[cand.NormalizedKey()]; prev != nil && prev.IsTemp {
			return true
		}
	}

	return false
}

func (s *ScriptAnalyzer) deleteOverlayTableRefs(ref catalog.TableRef, defProj, defDS string, isTempDrop bool) {
	if s.overlayTables == nil {
		return
	}

	if !isTempDrop {
		if prev := s.overlayTables[ref.IdentityKey()]; prev != nil && !prev.IsTemp {
			delete(s.overlayTables, ref.IdentityKey())
		}

		return
	}

	if s.hasTempOverlayTable(ref, defProj, defDS, true) {
		if prev := s.overlayTables[ref.NormalizedKey()]; prev != nil && prev.IsTemp {
			delete(s.overlayTables, ref.NormalizedKey())
		}
	} else {
		delete(s.overlayTables, ref.IdentityKey())
	}

	sessionRef := catalog.TableRef{Project: defProj, Dataset: "_SESSION", Table: ref.Table}
	delete(s.overlayTables, sessionRef.NormalizedKey())
	defaultRef := catalog.TableRef{Project: defProj, Dataset: defDS, Table: ref.Table}
	if prev := s.overlayTables[defaultRef.NormalizedKey()]; prev != nil && prev.IsTemp {
		delete(s.overlayTables, defaultRef.NormalizedKey())
	}
}

func (s *ScriptAnalyzer) applyAlterTableToOverlayLocked(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	stmt *googlesql.ResolvedAlterTableStmt,
	res *ScriptStatementResult,
) {
	namePath, _ := stmt.NamePath()
	defProj, defDS := s.defaultProjectDataset()
	ref := catalog.TableRefFromPath(namePath, defProj, defDS)
	if ref.Table == "" {
		return
	}

	base, key := s.resolveAlterBaseTableLocked(namePath, ref, defProj, defDS)
	if base == nil {
		return
	}

	actions, err := stmt.AlterActionList()
	if err != nil || len(actions) == 0 {
		return
	}

	cols := slices.Clone(base.Schema)
	updated := base.Clone()
	changed := false
	for _, act := range actions {
		if setOpt, isSetOpt := act.(*googlesql.ResolvedSetOptionsAction); isSetOpt && !isNilResolvedNode(setOpt) {
			if opts, oErr := setOpt.OptionList(); oErr == nil && applyResolvedTableOptionsLocked(updated, opts) {
				changed = true
			}

			continue
		}

		var ok bool
		cols, ok = applyAlterColumnActionLocked(ref, cols, act)
		if ok {
			changed = true
		}
	}

	if !changed {
		return
	}

	updated.Schema = cols
	updated.IsOverlay = true
	updated.Normalize(updated.Ref)
	s.putOverlayTable(key, updated)
	if err := s.overlay.AddTableMeta(updated); err != nil {
		return
	}

	if !s.trackDecls {
		return
	}

	localSpan, origSpan, stmtLocalSpan, stmtOrigSpan := extractDDLTableSpans(om, shadowStart, astStmt)
	info := TempTableInfo{
		Ref:           updated.Ref,
		Meta:          updated,
		LocalSpan:     localSpan,
		OrigSpan:      origSpan,
		StmtLocalSpan: stmtLocalSpan,
		StmtOrigSpan:  stmtOrigSpan,
		IsAlter:       true,
		IsTemp:        updated.IsTemp,
	}
	s.allTempTbls = append(s.allTempTbls, info)
	res.TempTables = append(res.TempTables, info)
	var stackBuf [256]byte
	s.recordTableDigest(&info, stackBuf[:0])
	s.recomputeOverlayDigest()
}

func (s *ScriptAnalyzer) applyAlterTableSetOptionsToOverlayLocked(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	stmt *googlesql.ResolvedAlterTableSetOptionsStmt,
	res *ScriptStatementResult,
) {
	namePath, err := stmt.NamePath()
	if err != nil || len(namePath) == 0 {
		return
	}

	opts, err := stmt.OptionList()
	if err != nil || len(opts) == 0 {
		return
	}

	defProj, defDS := s.defaultProjectDataset()
	ref := catalog.TableRefFromPath(namePath, defProj, defDS)
	if ref.Table == "" {
		return
	}

	base, key := s.resolveAlterBaseTableLocked(namePath, ref, defProj, defDS)
	if base == nil {
		return
	}

	updated := base.Clone()
	if !applyResolvedTableOptionsLocked(updated, opts) {
		return
	}

	updated.IsOverlay = true
	updated.Normalize(updated.Ref)
	s.putOverlayTable(key, updated)
	if err := s.overlay.AddTableMeta(updated); err != nil {
		return
	}

	if !s.trackDecls {
		return
	}

	localSpan, origSpan, stmtLocalSpan, stmtOrigSpan := extractDDLTableSpans(om, shadowStart, astStmt)
	info := TempTableInfo{
		Ref:           updated.Ref,
		Meta:          updated,
		LocalSpan:     localSpan,
		OrigSpan:      origSpan,
		StmtLocalSpan: stmtLocalSpan,
		StmtOrigSpan:  stmtOrigSpan,
		IsAlter:       true,
		IsTemp:        updated.IsTemp,
	}
	s.allTempTbls = append(s.allTempTbls, info)
	res.TempTables = append(res.TempTables, info)
	var stackBuf [256]byte
	s.recordTableDigest(&info, stackBuf[:0])
	s.recomputeOverlayDigest()
}

func extractDDLTableSpans(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
) (localSpan, origSpan, stmtLocalSpan, stmtOrigSpan syntax.ByteSpan) {
	if nameNode := ddlTargetNameNode(astStmt); !isNilASTNode(nameNode) {
		if ls, le, hasRange := astNodeByteRangeLocked(nameNode); hasRange {
			os, oe := shadowSpanToBestOrig(om, shadowStart+ls, shadowStart+le)
			localSpan = syntax.ByteSpan{Start: ls, End: le}
			origSpan = syntax.ByteSpan{Start: os, End: oe}
		}
	}

	if !isNilASTNode(astStmt) {
		if ss, se, hasStmt := astNodeByteRangeLocked(astStmt); hasStmt {
			sos, soe := shadowSpanToBestOrig(om, shadowStart+ss, shadowStart+se)
			stmtLocalSpan = syntax.ByteSpan{Start: ss, End: se}
			stmtOrigSpan = syntax.ByteSpan{Start: sos, End: soe}
		}
	}

	return localSpan, origSpan, stmtLocalSpan, stmtOrigSpan
}

func (s *ScriptAnalyzer) resolveAlterBaseTableLocked(
	namePath []string,
	ref catalog.TableRef,
	defProj, defDS string,
) (*catalog.TableMeta, string) {
	key := ref.IdentityKey()
	base := s.overlayTables[key]
	if tmp := s.overlayTables[ref.NormalizedKey()]; tmp != nil && tmp.IsTemp {
		key, base = ref.NormalizedKey(), tmp
	}
	if base == nil && (len(namePath) == 1 || (len(namePath) == 2 && strings.EqualFold(namePath[0], "_SESSION"))) {
		altRef := catalog.TableRef{Project: defProj, Dataset: "_SESSION", Table: ref.Table}
		if len(namePath) == 2 && strings.EqualFold(namePath[0], "_SESSION") {
			altRef = catalog.TableRef{Project: defProj, Dataset: defDS, Table: ref.Table}
		}
		if alt := s.overlayTables[altRef.NormalizedKey()]; alt != nil && alt.IsTemp {
			base = alt
			key = altRef.NormalizedKey()
		}
	}
	if base == nil && s.store != nil {
		if tm, ok := s.store.BorrowTable(ref); ok {
			base = tm
		}
	}

	return base, key
}

func applyAlterColumnActionLocked(
	ref catalog.TableRef,
	cols []catalog.ColumnMeta,
	act googlesql.ResolvedAlterActionNode,
) ([]catalog.ColumnMeta, bool) {
	switch a := act.(type) {
	case *googlesql.ResolvedAddColumnAction:
		return applyAddColumnActionLocked(ref, cols, a)
	case *googlesql.ResolvedDropColumnAction:
		nm, _ := a.Name()
		if nm == "" {
			return cols, false
		}

		prevLen := len(cols)
		cols = slices.DeleteFunc(cols, func(c catalog.ColumnMeta) bool {
			return strings.EqualFold(c.Name, nm)
		})

		return cols, len(cols) != prevLen
	default:
		return cols, false
	}
}

func applyAddColumnActionLocked(
	ref catalog.TableRef,
	cols []catalog.ColumnMeta,
	a *googlesql.ResolvedAddColumnAction,
) ([]catalog.ColumnMeta, bool) {
	cd, err := a.ColumnDefinition()
	if err != nil || isNilResolvedNode(cd) {
		return cols, false
	}

	nm, _ := cd.Name()
	tp, _ := cd.Type()
	if nm == "" || slices.ContainsFunc(cols, func(c catalog.ColumnMeta) bool {
		return strings.EqualFold(c.Name, nm)
	}) {
		return cols, false
	}

	addedMeta := catalog.NewOverlayTableMeta(ref, []catalog.OverlayColumn{{Name: nm, Type: tp}}, false)
	if len(addedMeta.Schema) == 0 {
		return cols, false
	}

	return append(cols, addedMeta.Schema[0]), true
}

type resolvedCreateTableSpec struct {
	namePath     []string
	cols         []catalog.OverlayColumn
	srcMeta      *catalog.TableMeta
	tableType    catalog.TableType
	partExprs    []googlesql.ResolvedExprNode
	clusterExprs []googlesql.ResolvedExprNode
	options      []*googlesql.ResolvedOption
	isTemp       bool
	isReplace    bool
}

func (s *ScriptAnalyzer) extractResolvedCreateTableLocked(
	rs googlesql.ResolvedStatementNode,
) (resolvedCreateTableSpec, bool) {
	switch stmt := rs.(type) {
	case *googlesql.ResolvedCreateTableAsSelectStmt:
		return s.extractResolvedCTASLocked(stmt), true
	case *googlesql.ResolvedCreateTableStmt:
		return s.extractResolvedCreateTableStmtLocked(stmt), true
	case *googlesql.ResolvedCreateSnapshotTableStmt:
		return s.extractResolvedSnapshotTableLocked(stmt), true
	default:
		return resolvedCreateTableSpec{}, false
	}
}

func (s *ScriptAnalyzer) extractResolvedCTASLocked(
	stmt *googlesql.ResolvedCreateTableAsSelectStmt,
) resolvedCreateTableSpec {
	scope, scopeErr := stmt.CreateScope()
	mode, modeErr := stmt.CreateMode()
	namePath, _ := stmt.NamePath()
	outCols, _ := stmt.OutputColumnList()
	cols := make([]catalog.OverlayColumn, 0, len(outCols))
	for _, oc := range outCols {
		if isNilResolvedNode(oc) {
			continue
		}

		nm, _ := oc.Name()
		rc, _ := oc.Column()
		if !isNilResolvedNode(rc) {
			tp, _ := rc.Type()
			cols = append(cols, catalog.OverlayColumn{Name: nm, Type: tp})
		}
	}

	var srcMeta *catalog.TableMeta
	if likeTbl, err := stmt.LikeTable(); err == nil && !isNilResolvedNode(likeTbl) && s.cat != nil {
		srcMeta, _ = s.cat.LookupTable(likeTbl)
	}

	partExprs, _ := stmt.PartitionByList()
	clusterExprs, _ := stmt.ClusterByList()
	opts, _ := stmt.OptionList()

	return resolvedCreateTableSpec{
		namePath:     namePath,
		cols:         cols,
		srcMeta:      srcMeta,
		tableType:    catalog.TableTypeTable,
		partExprs:    partExprs,
		clusterExprs: clusterExprs,
		options:      opts,
		isTemp:       scopeErr == nil && scope == googlesql.ResolvedCreateStatementEnums_CreateScopeCreateTemp,
		isReplace:    modeErr == nil && mode == googlesql.ResolvedCreateStatementEnums_CreateModeCreateOrReplace,
	}
}

func (s *ScriptAnalyzer) extractResolvedCreateTableStmtLocked(
	stmt *googlesql.ResolvedCreateTableStmt,
) resolvedCreateTableSpec {
	scope, scopeErr := stmt.CreateScope()
	mode, modeErr := stmt.CreateMode()
	namePath, _ := stmt.NamePath()
	colDefs, _ := stmt.ColumnDefinitionList()
	cols := make([]catalog.OverlayColumn, 0, len(colDefs))
	for _, cd := range colDefs {
		if isNilResolvedNode(cd) {
			continue
		}

		nm, _ := cd.Name()
		tp, _ := cd.Type()
		cols = append(cols, catalog.OverlayColumn{Name: nm, Type: tp})
	}

	srcMeta, scanCols := s.extractCreateTableSourceLocked(stmt)
	if len(cols) == 0 && len(scanCols) > 0 {
		cols = scanCols
	}

	partExprs, _ := stmt.PartitionByList()
	clusterExprs, _ := stmt.ClusterByList()
	opts, _ := stmt.OptionList()

	return resolvedCreateTableSpec{
		namePath:     namePath,
		cols:         cols,
		srcMeta:      srcMeta,
		tableType:    catalog.TableTypeTable,
		partExprs:    partExprs,
		clusterExprs: clusterExprs,
		options:      opts,
		isTemp:       scopeErr == nil && scope == googlesql.ResolvedCreateStatementEnums_CreateScopeCreateTemp,
		isReplace:    modeErr == nil && mode == googlesql.ResolvedCreateStatementEnums_CreateModeCreateOrReplace,
	}
}

func (s *ScriptAnalyzer) extractResolvedSnapshotTableLocked(
	stmt *googlesql.ResolvedCreateSnapshotTableStmt,
) resolvedCreateTableSpec {
	mode, modeErr := stmt.CreateMode()
	namePath, _ := stmt.NamePath()
	opts, _ := stmt.OptionList()

	var (
		srcMeta  *catalog.TableMeta
		scanCols []catalog.OverlayColumn
	)
	if cf, err := stmt.CloneFrom(); err == nil && !isNilResolvedNode(cf) {
		srcMeta, scanCols = s.extractScanSourceTableLocked(cf)
	}

	return resolvedCreateTableSpec{
		namePath:  namePath,
		cols:      scanCols,
		srcMeta:   srcMeta,
		tableType: catalog.TableTypeSnapshot,
		options:   opts,
		isTemp:    false,
		isReplace: modeErr == nil && mode == googlesql.ResolvedCreateStatementEnums_CreateModeCreateOrReplace,
	}
}

func (s *ScriptAnalyzer) extractCreateTableSourceLocked(
	stmt *googlesql.ResolvedCreateTableStmt,
) (*catalog.TableMeta, []catalog.OverlayColumn) {
	if cf, err := stmt.CloneFrom(); err == nil && !isNilResolvedNode(cf) {
		return s.extractScanSourceTableLocked(cf)
	}

	if cf, err := stmt.CopyFrom(); err == nil && !isNilResolvedNode(cf) {
		return s.extractScanSourceTableLocked(cf)
	}

	if likeTbl, err := stmt.LikeTable(); err == nil && !isNilResolvedNode(likeTbl) && s.cat != nil {
		if meta, ok := s.cat.LookupTable(likeTbl); ok {
			return meta, nil
		}
	}

	return nil, nil
}

func (s *ScriptAnalyzer) extractScanSourceTableLocked(
	scan googlesql.ResolvedScanNode,
) (*catalog.TableMeta, []catalog.OverlayColumn) {
	ts := findResolvedTableScanLocked(scan, 0)
	if ts == nil {
		return nil, nil
	}

	var srcMeta *catalog.TableMeta
	if tbl, err := ts.Table(); err == nil && !isNilResolvedNode(tbl) && s.cat != nil {
		srcMeta, _ = s.cat.LookupTable(tbl)
	}

	if srcMeta != nil && len(srcMeta.Schema) > 0 {
		return srcMeta, nil
	}

	colList, err := ts.ColumnList()
	if err != nil || len(colList) == 0 {
		return srcMeta, nil
	}

	cols := make([]catalog.OverlayColumn, 0, len(colList))
	for _, rc := range colList {
		if isNilResolvedNode(rc) {
			continue
		}
		nm, _ := rc.Name()
		tp, _ := rc.Type()
		if nm == "" || strings.EqualFold(nm, "_PARTITIONTIME") || strings.EqualFold(nm, "_PARTITIONDATE") || strings.EqualFold(nm, "_TABLE_SUFFIX") {
			continue
		}
		cols = append(cols, catalog.OverlayColumn{Name: nm, Type: tp})
	}

	return srcMeta, cols
}

func findResolvedTableScanLocked(n googlesql.ResolvedNode, depth int) *googlesql.ResolvedTableScan {
	if isNilResolvedNode(n) || depth > 8 {
		return nil
	}

	if ts, ok := n.(*googlesql.ResolvedTableScan); ok {
		return ts
	}

	children, err := n.GetChildNodes()
	if err != nil {
		return nil
	}

	for _, child := range children {
		if ts := findResolvedTableScanLocked(child, depth+1); ts != nil {
			return ts
		}
	}

	return nil
}

func buildOverlayTableMetaLocked(ref catalog.TableRef, spec resolvedCreateTableSpec) *catalog.TableMeta {
	meta := catalog.NewOverlayTableMeta(ref, spec.cols, spec.isTemp)
	if spec.tableType != "" {
		meta.Type = spec.tableType
	}

	if len(meta.Schema) == 0 && spec.srcMeta != nil && len(spec.srcMeta.Schema) > 0 {
		meta.Schema = slices.Clone(spec.srcMeta.Schema)
	}

	if !spec.isTemp {
		if spec.srcMeta != nil {
			inheritTablePartitioningAndClustering(meta, spec.srcMeta)
		}

		applyResolvedPartitionByLocked(meta, spec.partExprs)
		applyResolvedClusterByLocked(meta, spec.clusterExprs)
		applyResolvedTableOptionsLocked(meta, spec.options)
		meta.Normalize(ref)
	}

	return meta
}

func inheritTablePartitioningAndClustering(dst, src *catalog.TableMeta) {
	if dst == nil || src == nil {
		return
	}

	if src.TimePartitioning != nil {
		tp := *src.TimePartitioning
		dst.TimePartitioning = &tp
	}

	if src.RangePartitioning != nil {
		rp := *src.RangePartitioning
		if src.RangePartitioning.Range != nil {
			r := *src.RangePartitioning.Range
			rp.Range = &r
		}
		dst.RangePartitioning = &rp
	}

	if src.Clustering != nil && len(src.Clustering.Fields) > 0 {
		dst.Clustering = &catalog.ClusteringInfo{
			Fields: slices.Clone(src.Clustering.Fields),
		}
	}

	dst.RequirePartitionFilter = src.EffectiveRequirePartitionFilter()
}

func applyResolvedPartitionByLocked(meta *catalog.TableMeta, partExprs []googlesql.ResolvedExprNode) {
	if meta == nil || len(partExprs) == 0 {
		return
	}

	colName, isRangeBucket := extractPartitionExprInfoLocked(partExprs[0], 0)
	if isRangeBucket && colName != "" {
		meta.RangePartitioning = &catalog.RangePartitioning{Field: colName}
		meta.TimePartitioning = nil
		meta.Partitioning = nil

		return
	}

	if strings.EqualFold(colName, "_PARTITIONDATE") || strings.EqualFold(colName, "_PARTITIONTIME") {
		meta.TimePartitioning = &catalog.TimePartitioning{Type: "DAY"}
		meta.RangePartitioning = nil
		meta.Partitioning = nil

		return
	}

	if colName != "" {
		meta.TimePartitioning = &catalog.TimePartitioning{Type: "DAY", Field: colName}
		meta.RangePartitioning = nil
		meta.Partitioning = nil
	}
}

func extractPartitionExprInfoLocked(n googlesql.ResolvedNode, depth int) (colName string, isRangeBucket bool) {
	if isNilResolvedNode(n) || depth > 8 {
		return "", false
	}

	switch node := n.(type) {
	case *googlesql.ResolvedColumnRef:
		if col, err := node.Column(); err == nil && !isNilResolvedNode(col) {
			nm, _ := col.Name()

			return nm, false
		}
	case *googlesql.ResolvedFunctionCall:
		if fn, err := node.Function(); err == nil && !isNilResolvedNode(fn) {
			if fnName, nErr := fn.Name(); nErr == nil && strings.EqualFold(fnName, "RANGE_BUCKET") {
				isRangeBucket = true
			}
		}
	}

	children, err := n.GetChildNodes()
	if err != nil {
		return "", isRangeBucket
	}

	for _, child := range children {
		if nm, childRange := extractPartitionExprInfoLocked(child, depth+1); nm != "" {
			return nm, isRangeBucket || childRange
		}
	}

	return "", isRangeBucket
}

func applyResolvedClusterByLocked(meta *catalog.TableMeta, clusterExprs []googlesql.ResolvedExprNode) {
	if meta == nil || len(clusterExprs) == 0 {
		return
	}

	fields := make([]string, 0, len(clusterExprs))
	for _, expr := range clusterExprs {
		if nm, _ := extractPartitionExprInfoLocked(expr, 0); nm != "" {
			fields = append(fields, nm)
		}
	}

	if len(fields) > 0 {
		meta.Clustering = &catalog.ClusteringInfo{Fields: fields}
	}
}

func applyResolvedTableOptionsLocked(meta *catalog.TableMeta, opts []*googlesql.ResolvedOption) bool {
	if meta == nil || len(opts) == 0 {
		return false
	}

	changed := false
	for _, opt := range opts {
		val, ok := resolvedBoolOptionValueLocked(opt, "require_partition_filter")
		if !ok {
			continue
		}

		meta.RequirePartitionFilter = val
		if meta.TimePartitioning != nil {
			meta.TimePartitioning.RequirePartitionFilter = val
		}
		meta.Partitioning = nil
		changed = true
	}

	return changed
}

func resolvedBoolOptionValueLocked(opt *googlesql.ResolvedOption, key string) (bool, bool) {
	if isNilResolvedNode(opt) {
		return false, false
	}

	name, err := opt.Name()
	if err != nil || !strings.EqualFold(name, key) {
		return false, false
	}

	valExpr, vErr := opt.Value()
	if vErr != nil || isNilResolvedNode(valExpr) {
		return false, false
	}

	lit, ok := valExpr.(*googlesql.ResolvedLiteral)
	if !ok || isNilResolvedNode(lit) {
		return false, false
	}

	val, valErr := lit.Value()
	if valErr != nil || isNilResolvedNode(val) {
		return false, false
	}

	sqlLit, litErr := val.GetSQLLiteral()
	if litErr != nil {
		return false, false
	}

	switch {
	case strings.EqualFold(sqlLit, "true"):
		return true, true
	case strings.EqualFold(sqlLit, "false"):
		return false, true
	default:
		return false, false
	}
}

func ddlTargetNameNode(astStmt googlesql.ASTStatementNode) googlesql.ASTNode {
	switch s := astStmt.(type) {
	case *googlesql.ASTCreateTableStatement:
		if !isNilASTNode(s) {
			n, _ := s.Name()

			return n
		}
	case *googlesql.ASTCreateSnapshotTableStatement:
		if !isNilASTNode(s) {
			n, _ := s.Name()

			return n
		}
	case *googlesql.ASTAlterTableStatement:
		if !isNilASTNode(s) {
			n, _ := s.Path()

			return n
		}
	case *googlesql.ASTDropStatement:
		if !isNilASTNode(s) {
			n, _ := s.Name()

			return n
		}
	}

	return astStmt
}

func (s *ScriptAnalyzer) recordVarDigest(name, typeSQL string, scratch []byte) {
	scratch = append(scratch[:0], s.varHash[:]...)
	scratch = append(scratch, 'V', ':')
	scratch = appendLowerASCIIOrUnicode(scratch, name)
	scratch = append(scratch, '=')
	scratch = append(scratch, typeSQL...)
	scratch = append(scratch, 0)
	s.varHash = sha256.Sum256(scratch)
	s.overlayCount++
}

func (s *ScriptAnalyzer) recordTableDigest(tt *TempTableInfo, scratch []byte) {
	scratch = append(scratch[:0], s.tblHash[:]...)
	scratch = append(scratch, 'T', ':')
	scratch = appendLowerASCIIOrUnicode(scratch, tt.Ref.Project)
	scratch = append(scratch, '.')
	if tt.IsTemp {
		scratch = appendLowerASCIIOrUnicode(scratch, tt.Ref.Dataset)
		scratch = append(scratch, '.')
		scratch = appendLowerASCIIOrUnicode(scratch, tt.Ref.Table)
	} else {
		scratch = append(scratch, tt.Ref.Dataset...)
		scratch = append(scratch, '.')
		scratch = append(scratch, tt.Ref.Table...)
	}
	if tt.Dropped {
		scratch = append(scratch, ':', 'D')
		if tt.IsTemp {
			scratch = append(scratch, 'T')
		}
	} else {
		scratch = appendTableMetaDigest(scratch, tt.Meta)
	}
	scratch = append(scratch, 0)
	s.tblHash = sha256.Sum256(scratch)
	s.overlayCount++
}

func (s *ScriptAnalyzer) recordRoutineDigest(r *catalog.ScriptRoutine, scratch []byte) {
	scratch = append(scratch[:0], s.routineHash[:]...)
	scratch = append(scratch, 'R', ':')
	scratch = append(scratch, r.Fingerprint()...)
	scratch = append(scratch, 0)
	s.routineHash = sha256.Sum256(scratch)
	s.overlayCount++
}

func (s *ScriptAnalyzer) recomputeOverlayDigest() {
	if s.overlayCount == 0 {
		s.overlayHash = [32]byte{}

		return
	}

	var combined [32*3 + 8]byte
	copy(combined[0:32], s.varHash[:])
	copy(combined[32:64], s.tblHash[:])
	copy(combined[64:96], s.routineHash[:])
	binary.LittleEndian.PutUint64(combined[96:104], s.overlayCount)
	s.overlayHash = sha256.Sum256(combined[:])
}

func appendTableMetaDigest(buf []byte, meta *catalog.TableMeta) []byte {
	if meta == nil {
		return buf
	}

	if meta.IsTemp {
		buf = append(buf, ':', '1')
	} else {
		buf = append(buf, ':', '0')
	}

	if meta.NumBytes != nil {
		buf = append(buf, ':', 'B')
		buf = strconv.AppendInt(buf, meta.NumBytes.Int64(), 10)
	}

	if p := meta.EffectivePartitioning(); p != nil {
		buf = append(buf, ':', 'P')
		buf = append(buf, string(p.Kind)...)
		buf = append(buf, ':')
		buf = appendLowerASCIIOrUnicode(buf, p.Field)
	}

	for j := range meta.Schema {
		buf = append(buf, ':')
		buf = appendColumnMetaDigest(buf, &meta.Schema[j])
	}

	return buf
}

func appendColumnMetaDigest(buf []byte, col *catalog.ColumnMeta) []byte {
	buf = appendLowerASCIIOrUnicode(buf, col.Name)
	buf = append(buf, '/')
	buf = appendLowerASCIIOrUnicode(buf, col.Type)
	buf = append(buf, '/')
	buf = appendLowerASCIIOrUnicode(buf, string(col.Mode))
	if col.MaxLength > 0 {
		buf = append(buf, 'L')
		buf = strconv.AppendInt(buf, col.MaxLength.Int64(), 10)
	}

	if col.Precision > 0 || col.Scale > 0 {
		buf = append(buf, 'P')
		buf = strconv.AppendInt(buf, col.Precision.Int64(), 10)
		buf = append(buf, ',')
		buf = strconv.AppendInt(buf, col.Scale.Int64(), 10)
	}

	if col.TimestampPrecision > 0 {
		buf = append(buf, 'T')
		buf = strconv.AppendInt(buf, col.TimestampPrecision.Int64(), 10)
	}

	if col.RangeElementType != nil && col.RangeElementType.Type != "" {
		buf = append(buf, 'R')
		buf = appendLowerASCIIOrUnicode(buf, col.RangeElementType.Type)
	}

	if len(col.Fields) > 0 {
		buf = append(buf, '<')
		for i := range col.Fields {
			if i > 0 {
				buf = append(buf, ',')
			}

			buf = appendColumnMetaDigest(buf, &col.Fields[i])
		}

		buf = append(buf, '>')
	}

	return buf
}

func appendLowerASCIIOrUnicode(dst []byte, s string) []byte {
	for i := range len(s) {
		c := s[i]
		if c >= 0x80 {
			return append(dst[:len(dst)-i], strings.ToLower(s)...)
		}

		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}

		dst = append(dst, c)
	}

	return dst
}
