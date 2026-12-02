package analysis

import "github.com/paulourio/bqlang/internal/syntax"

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
				_, scopeEnd := shadowSpanToBestOrig(om, shadowStart+dv.LocalStart, shadowStart+dv.LocalScopeEnd)
				dv.ScopeSpan = syntax.ByteSpan{Start: os, End: scopeEnd}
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

			outTables[i] = tt
		}
	}

	return outVars, outTables
}
