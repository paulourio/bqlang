package catalog

import (
	"strings"

	"github.com/goccy/go-googlesql"
)

// A script table function whose first argument is ANY TABLE returns what
// its body selects from that argument, which the catalog cannot know until
// a call supplies the argument. Forwarding the whole input schema accepts
// columns the body does not select, so for each statement the analyzer
// computes the schema each call yields and hands it to the catalog.

// ScriptTableFunctionOutput returns the output columns of the script table
// function at path for a call whose first argument, an ANY TABLE, has the
// columns input: the function's body analyzed with that argument bound to a
// table of those columns and its other arguments to variables of their
// declared types. It reports false when the function's output does not
// depend on its arguments, when an argument has no declared type or is a
// second table, or when the body does not analyze on its own, as when it
// reads a temp table or calls another script routine.
func (c *Catalog) ScriptTableFunctionOutput(path []string, input []ColumnMeta, opts *googlesql.AnalyzerOptions) ([]ColumnMeta, bool) {
	if c == nil || c.state == nil || len(input) == 0 {
		return nil, false
	}

	st := c.state

	r, ok := st.overlay.lookupRoutine(RoutineTableFunction, path, st.store.DefaultProject(), st.store.DefaultDataset())
	if !ok || len(r.Columns) > 0 || r.Body == "" || len(r.Args) == 0 || !r.Args[0].IsTable || r.Args[0].Name == "" {
		return nil, false
	}

	overlay, err := NewScriptOverlay(st.tf)
	if err != nil {
		return nil, false
	}

	param := &TableMeta{Ref: TableRef{Table: r.Args[0].Name}, Type: TableTypeTable, Schema: input}
	if overlay.AddTableMeta(param) != nil {
		return nil, false
	}

	for _, arg := range r.Args[1:] {
		if arg.IsTable || arg.Type == nil || arg.Name == "" {
			return nil, false
		}

		t, typeErr := st.columnTypeToGoogleSQL(*arg.Type)
		if typeErr != nil || overlay.AddVariable(arg.Name, t) != nil {
			return nil, false
		}
	}

	body, err := NewCatalogForAnalysis(st.store, nil, overlay)
	if err != nil {
		return nil, false
	}

	return body.QueryColumns(r.Body, opts, st.tf)
}

// SetScriptTVFOutputs records, for the statement about to be analyzed, the
// output schema of script table functions that ScriptTableFunctionOutput
// computed, keyed by upper-case name. Set a function only when every call
// of it in the statement yields the same schema. Pass nil once the
// statement is analyzed.
func (c *Catalog) SetScriptTVFOutputs(outputs map[string][]ColumnMeta) {
	if c == nil || c.state == nil {
		return
	}

	c.state.mu.Lock()
	c.state.scriptTVFOutputs = outputs
	c.state.mu.Unlock()
}

// ScriptTVFOutputKey is the key of a function path in SetScriptTVFOutputs.
func ScriptTVFOutputKey(path []string) string {
	return strings.ToUpper(strings.Join(path, "."))
}

// SetCallArguments records the argument count of the CALL statement about
// to be analyzed, so a stored procedure the catalog cannot look up gets a
// stub that takes them; pass -1 for any other statement and once the CALL
// is analyzed.
func (c *Catalog) SetCallArguments(n int) {
	if c == nil || c.state == nil {
		return
	}

	c.state.mu.Lock()
	c.state.callArgs = n
	c.state.mu.Unlock()
}
