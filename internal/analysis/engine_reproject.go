package analysis

import (
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// reprojectDeclarations returns copies of a cached statement's declared
// variables and temp tables with OrigSpan recomputed for where the statement
// now sits in the document. The statement cache is keyed by statement text,
// so a hit may come from the same statement at another offset; the cached
// absolute spans would then point at stale positions. The cached slices are
// not modified, because earlier snapshots share them.
func reprojectDeclarations(
	om *syntax.OffsetMap,
	shadowStart int,
	vars []DeclaredVarInfo,
	tables []TempTableInfo,
) ([]DeclaredVarInfo, []TempTableInfo) {
	var outVars []DeclaredVarInfo
	if len(vars) > 0 {
		outVars = make([]DeclaredVarInfo, len(vars))
		for i, dv := range vars {
			os, oe := shadowSpanToBestOrig(om, shadowStart+dv.LocalStart, shadowStart+dv.LocalEnd)
			dv.OrigSpan = syntax.ByteSpan{Start: os, End: oe}
			if dv.BlockScoped && dv.LocalScopeEnd > dv.LocalStart {
				scopeStartLocal := max(dv.LocalStart, dv.LocalScopeStart)
				scopeStart, scopeEnd := shadowSpanToBestOrig(om, shadowStart+scopeStartLocal, shadowStart+dv.LocalScopeEnd)
				dv.ScopeSpan = syntax.ByteSpan{Start: scopeStart, End: scopeEnd}
			}
			outVars[i] = dv
		}
	}

	var outTables []TempTableInfo
	if len(tables) > 0 {
		outTables = make([]TempTableInfo, len(tables))
		for i, tt := range tables {
			if tt.LocalSpan.End > tt.LocalSpan.Start {
				os, oe := shadowSpanToBestOrig(om, shadowStart+tt.LocalSpan.Start, shadowStart+tt.LocalSpan.End)
				tt.OrigSpan = syntax.ByteSpan{Start: os, End: oe}
			}
			if tt.StmtLocalSpan.End > tt.StmtLocalSpan.Start {
				sos, soe := shadowSpanToBestOrig(om, shadowStart+tt.StmtLocalSpan.Start, shadowStart+tt.StmtLocalSpan.End)
				tt.StmtOrigSpan = syntax.ByteSpan{Start: sos, End: soe}
			}

			outTables[i] = tt
		}
	}

	return outVars, outTables
}

func reprojectRoutineDecls(
	om *syntax.OffsetMap,
	shadowStart int,
	decls []sqlir.RoutineDeclInfo,
) []sqlir.RoutineDeclInfo {
	if len(decls) == 0 {
		return nil
	}

	out := make([]sqlir.RoutineDeclInfo, len(decls))
	for i, rd := range decls {
		if rd.LocalSpan.End > rd.LocalSpan.Start {
			os, oe := shadowSpanToBestOrig(om, shadowStart+rd.LocalSpan.Start, shadowStart+rd.LocalSpan.End)
			rd.OrigSpan = syntax.ByteSpan{Start: os, End: oe}
		}
		if rd.StmtLocalSpan.End > rd.StmtLocalSpan.Start {
			sos, soe := shadowSpanToBestOrig(om, shadowStart+rd.StmtLocalSpan.Start, shadowStart+rd.StmtLocalSpan.End)
			rd.StmtOrigSpan = syntax.ByteSpan{Start: sos, End: soe}
		}
		out[i] = rd
	}

	return out
}
