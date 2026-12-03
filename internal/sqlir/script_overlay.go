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
		if tt.Meta == nil {
			continue
		}

		_ = s.overlay.AddTableMeta(tt.Meta)
		s.putOverlayTable(tt.Ref.NormalizedKey(), tt.Meta)
		if s.trackDecls {
			s.allTempTbls = append(s.allTempTbls, tt)
			s.recordTableDigest(&tt, scratch)
			digestChanged = true
		}
	}

	return digestChanged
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
	}

	if s.trackDecls && typeName == "" {
		typeName = typeSQL
	}

	return typeSQL, typeName, resolvedType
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

	s.addScriptRoutine(r, res)
}

// registerRoutineFromDeclarationLocked makes a routine whose CREATE statement
// failed to analyze visible to later statements, with the signature the
// statement declares, so its calls are checked against that signature instead
// of failing with "function not found".
func (s *ScriptAnalyzer) registerRoutineFromDeclarationLocked(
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

	s.addScriptRoutine(r, res)
}

func (s *ScriptAnalyzer) addScriptRoutine(r catalog.ScriptRoutine, res *ScriptStatementResult) {
	if s.trackDecls {
		r = r.WithFingerprint()
	}

	s.overlay.AddRoutine(r)
	if !s.trackDecls {
		return
	}

	s.allRoutines = append(s.allRoutines, r)
	res.Routines = append(res.Routines, r)
	var stackBuf [256]byte
	s.recordRoutineDigest(&r, stackBuf[:0])
	s.recomputeOverlayDigest()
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

	if alterStmt, ok := rs.(*googlesql.ResolvedAlterTableStmt); ok && !isNilResolvedNode(alterStmt) {
		s.applyAlterTableToOverlayLocked(alterStmt, res)

		return
	}

	namePath, cols, isTemp, isReplace, ok := extractResolvedCreateTableLocked(rs)
	if !ok {
		return
	}

	defProj, defDS := s.defaultProjectDataset()
	ref := catalog.TableRefFromPath(namePath, defProj, defDS)
	if ref.Table == "" {
		return
	}

	if !isTemp && !isReplace && s.store != nil {
		if _, exists := s.store.GetTable(ref); exists {
			return
		}
	}

	meta := catalog.NewOverlayTableMeta(ref, cols, isTemp)
	if err := s.overlay.AddTableMeta(meta); err != nil {
		return
	}

	s.putOverlayTable(ref.NormalizedKey(), meta)
	if !s.trackDecls {
		return
	}

	var localSpan, origSpan syntax.ByteSpan
	if nameNode := ddlTargetNameNode(astStmt); !isNilASTNode(nameNode) {
		if ls, le, hasRange := astNodeByteRangeLocked(nameNode); hasRange {
			os, oe := shadowSpanToBestOrig(om, shadowStart+ls, shadowStart+le)
			localSpan = syntax.ByteSpan{Start: ls, End: le}
			origSpan = syntax.ByteSpan{Start: os, End: oe}
		}
	}

	info := TempTableInfo{Ref: ref, Meta: meta, LocalSpan: localSpan, OrigSpan: origSpan}
	s.allTempTbls = append(s.allTempTbls, info)
	res.TempTables = append(res.TempTables, info)
	var stackBuf [256]byte
	s.recordTableDigest(&info, stackBuf[:0])
	s.recomputeOverlayDigest()
}

func (s *ScriptAnalyzer) applyAlterTableToOverlayLocked(
	stmt *googlesql.ResolvedAlterTableStmt,
	res *ScriptStatementResult,
) {
	namePath, _ := stmt.NamePath()
	defProj, defDS := s.defaultProjectDataset()
	ref := catalog.TableRefFromPath(namePath, defProj, defDS)
	if ref.Table == "" {
		return
	}

	key := ref.NormalizedKey()
	base := s.overlayTables[key]
	if base == nil && s.store != nil {
		if tm, ok := s.store.GetTable(ref); ok {
			base = tm
		}
	}

	if base == nil {
		return
	}

	actions, err := stmt.AlterActionList()
	if err != nil || len(actions) == 0 {
		return
	}

	cols := slices.Clone(base.Schema)
	changed := false
	for _, act := range actions {
		var ok bool
		cols, ok = applyAlterColumnActionLocked(ref, cols, act)
		if ok {
			changed = true
		}
	}

	if !changed {
		return
	}

	updated := base.Clone()
	updated.Schema = cols
	updated.IsOverlay = true
	s.putOverlayTable(key, updated)
	if err := s.overlay.AddTableMeta(updated); err != nil {
		return
	}

	if !s.trackDecls {
		return
	}

	info := TempTableInfo{Ref: ref, Meta: updated}
	s.allTempTbls = append(s.allTempTbls, info)
	res.TempTables = append(res.TempTables, info)
	var stackBuf [256]byte
	s.recordTableDigest(&info, stackBuf[:0])
	s.recomputeOverlayDigest()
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

func extractResolvedCreateTableLocked(
	rs googlesql.ResolvedStatementNode,
) (namePath []string, cols []catalog.OverlayColumn, isTemp, isReplace, ok bool) {
	switch stmt := rs.(type) {
	case *googlesql.ResolvedCreateTableAsSelectStmt:
		scope, scopeErr := stmt.CreateScope()
		isTemp = scopeErr == nil && scope == googlesql.ResolvedCreateStatementEnums_CreateScopeCreateTemp
		mode, modeErr := stmt.CreateMode()
		isReplace = modeErr == nil && mode == googlesql.ResolvedCreateStatementEnums_CreateModeCreateOrReplace
		namePath, _ = stmt.NamePath()
		outCols, _ := stmt.OutputColumnList()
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

		return namePath, cols, isTemp, isReplace, true
	case *googlesql.ResolvedCreateTableStmt:
		scope, scopeErr := stmt.CreateScope()
		isTemp = scopeErr == nil && scope == googlesql.ResolvedCreateStatementEnums_CreateScopeCreateTemp
		mode, modeErr := stmt.CreateMode()
		isReplace = modeErr == nil && mode == googlesql.ResolvedCreateStatementEnums_CreateModeCreateOrReplace
		namePath, _ = stmt.NamePath()
		colDefs, _ := stmt.ColumnDefinitionList()
		for _, cd := range colDefs {
			if isNilResolvedNode(cd) {
				continue
			}

			nm, _ := cd.Name()
			tp, _ := cd.Type()
			cols = append(cols, catalog.OverlayColumn{Name: nm, Type: tp})
		}

		return namePath, cols, isTemp, isReplace, true
	default:
		return nil, nil, false, false, false
	}
}

func ddlTargetNameNode(astStmt googlesql.ASTStatementNode) googlesql.ASTNode {
	if ct, ok := astStmt.(*googlesql.ASTCreateTableStatement); ok && !isNilASTNode(ct) {
		n, _ := ct.Name()

		return n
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
	scratch = appendLowerASCIIOrUnicode(scratch, tt.Ref.Dataset)
	scratch = append(scratch, '.')
	scratch = appendLowerASCIIOrUnicode(scratch, tt.Ref.Table)
	scratch = appendTableMetaDigest(scratch, tt.Meta)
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
