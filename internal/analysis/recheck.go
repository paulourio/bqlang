package analysis

import (
	"slices"
	"strings"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// StatementSemanticFailure describes one parsed statement in a snapshot that
// produced one or more unsuppressed semantic diagnostics, along with the
// deduplicated catalog tables read by that statement.
type StatementSemanticFailure struct {
	OrigSpan   syntax.ByteSpan
	Messages   []string
	ReadTables []catalog.TableRef
}

// SemanticFailures returns each parsed statement in s that carries at least one
// unsuppressed semantic error, together with the non-temporary catalog tables
// read by that statement.
//
// When diagnostics are disabled or the snapshot contains no semantic
// diagnostic, SemanticFailures returns nil with zero allocations.
func (s *Snapshot) SemanticFailures() []StatementSemanticFailure {
	if !s.valid() {
		return nil
	}

	snap := s.snap
	if snap.Options != nil && !snap.Options.DiagnosticsEnabled {
		return nil
	}

	if !hasSemanticDiagnostic(snap.Diagnostics) {
		return nil
	}

	defProj, defDS := snapshotDefaults(snap)
	temps := make(map[string]struct{})
	overlayKeys := make(map[string]struct{})

	var out []StatementSemanticFailure

	for _, st := range snap.Statements {
		if st == nil {
			continue
		}

		addPriorSnapOverlays(snap.TempTables, st.OrigSpan.Start, overlayKeys, temps)

		if st.ParseErr != nil {
			if st.SQL != "" {
				addUnparsedTempTables(st.SQL, temps)
			}
			addOverlayTables(st.TempTables, overlayKeys, temps)

			continue
		}

		if st.FlatAST == nil {
			addOverlayTables(st.TempTables, overlayKeys, temps)

			continue
		}

		msgs := statementSemanticErrorMessages(snap, st)
		if len(msgs) > 0 {
			readTables := extractStatementReadTables(st, defProj, defDS, temps, overlayKeys)
			out = append(out, StatementSemanticFailure{
				OrigSpan:   st.OrigSpan,
				Messages:   msgs,
				ReadTables: readTables,
			})
		}

		addFlatASTTempTables(st.FlatAST, temps)
		addOverlayTables(st.TempTables, overlayKeys, temps)
	}

	return out
}

func hasSemanticDiagnostic(diags []Diagnostic) bool {
	for i := range diags {
		if diags[i].Code == DiagCodeSemantic {
			return true
		}
	}

	return false
}

func statementSemanticErrorMessages(snap *DocumentSnapshot, st *AnalyzedStatement) []string {
	if st == nil || st.ParseErr != nil {
		return nil
	}

	var msgs []string
	add := func(
		line, col int,
		err error,
		msg string,
		hasPlaceholder bool,
		pending, unresolved []catalog.TableRef,
	) {
		if err == nil && msg == "" {
			return
		}

		if msg == "" && err != nil {
			msg = err.Error()
		}

		if shouldSuppressRefs(hasPlaceholder, msg, pending, unresolved) {
			return
		}

		if d, ok := buildSyntaxOrSemanticDiag(snap, st, line, col, msg, DiagCodeSemantic); ok {
			if !slices.Contains(msgs, d.Message) {
				msgs = append(msgs, d.Message)
			}
		}
	}

	if len(st.InnerResults) == 0 {
		add(
			st.AnalyzeErrLine,
			st.AnalyzeErrCol,
			st.AnalyzeErr,
			st.AnalyzeErrMsg,
			st.HasExprPlaceholder,
			st.PendingRefs,
			st.UnresolvedRefs,
		)

		return msgs
	}

	for _, ir := range st.InnerResults {
		add(
			ir.Line,
			ir.Col,
			ir.Err,
			ir.Message,
			ir.HasExprPlaceholder,
			ir.PendingRefs,
			ir.UnresolvedRefs,
		)
	}

	return msgs
}

func extractStatementReadTables(
	st *AnalyzedStatement,
	defProj, defDS string,
	temps map[string]struct{},
	overlayKeys map[string]struct{},
) []catalog.TableRef {
	tables := statementTables(st.FlatAST, temps)
	if len(tables) == 0 {
		return nil
	}

	var innerOverlays map[string]struct{}
	if len(st.InnerResults) > 0 && len(st.TempTables) > 0 {
		innerOverlays = make(map[string]struct{}, len(st.TempTables))
		for _, tt := range st.TempTables {
			if k := tt.Ref.NormalizedKey(); k != "" {
				innerOverlays[k] = struct{}{}
			}
		}
	}

	seen := make(map[string]struct{}, len(tables))
	var out []catalog.TableRef

	for _, t := range tables {
		if t.role != TableRoleRead {
			continue
		}

		ref := tableRefFromPath(t.parts, defProj, defDS)
		if ref.Table == "" {
			continue
		}

		key := ref.NormalizedKey()
		if _, isOverlay := overlayKeys[key]; isOverlay {
			continue
		}

		if _, isInnerOverlay := innerOverlays[key]; isInnerOverlay {
			continue
		}

		if _, dup := seen[key]; dup {
			continue
		}

		seen[key] = struct{}{}
		out = append(out, ref)
	}

	return out
}

func addPriorSnapOverlays(
	snapTemps []TempTableInfo,
	stmtStart int,
	overlayKeys map[string]struct{},
	temps map[string]struct{},
) {
	for _, tt := range snapTemps {
		if tt.OrigSpan.End > 0 && tt.OrigSpan.End <= stmtStart {
			recordOverlayTable(tt, overlayKeys, temps)
		}
	}
}

func addOverlayTables(
	stmtTemps []TempTableInfo,
	overlayKeys map[string]struct{},
	temps map[string]struct{},
) {
	for _, tt := range stmtTemps {
		recordOverlayTable(tt, overlayKeys, temps)
	}
}

func recordOverlayTable(
	tt TempTableInfo,
	overlayKeys map[string]struct{},
	temps map[string]struct{},
) {
	if k := tt.Ref.NormalizedKey(); k != "" {
		overlayKeys[k] = struct{}{}
	}

	if tt.Meta != nil && tt.Meta.IsTemp && tt.Ref.Table != "" {
		temps[strings.ToLower(tt.Ref.Table)] = struct{}{}
	}
}
