package catalog

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"
)

// RoutineKind tells which statement defined a ScriptRoutine.
type RoutineKind uint8

// Routine kinds, by defining statement.
const (
	// RoutineScalarFunction comes from CREATE [TEMP] FUNCTION.
	RoutineScalarFunction RoutineKind = iota + 1
	// RoutineAggregateFunction comes from CREATE [TEMP] AGGREGATE FUNCTION.
	RoutineAggregateFunction
	// RoutineTableFunction comes from CREATE [TEMP] TABLE FUNCTION.
	RoutineTableFunction
	// RoutineProcedure comes from CREATE [TEMP] PROCEDURE.
	RoutineProcedure
	// RoutineModel comes from CREATE MODEL; its Columns are the label
	// columns and ModelType the model_type option.
	RoutineModel
)

// RoutineArg is one declared argument of a ScriptRoutine.
type RoutineArg struct {
	Name string `json:"name,omitempty"`
	// Type is the declared type; nil for ANY TYPE and for table arguments.
	Type *ColumnMeta `json:"type,omitempty"`
	// IsTable marks an ANY TABLE or TABLE<...> argument of a table function.
	IsTable bool `json:"isTable,omitempty"`
}

// ScriptRoutine is a function, table function, or procedure that an earlier
// statement of a script defines. It holds plain data so that a cached
// analysis can replay the definition into a fresh ScriptOverlay.
type ScriptRoutine struct {
	Kind RoutineKind
	Name []string
	Args []RoutineArg
	// Returns is the result type of a scalar or aggregate function; nil when
	// the function has ANY TYPE arguments and no RETURNS clause, so that its
	// result type depends on each call.
	Returns *ColumnMeta
	// Columns is the output schema of a table function; nil when it depends
	// on the arguments.
	Columns []ColumnMeta
	// BodyColumns names, lower-case, the columns a table function's body
	// selects when Columns is nil and the body text shows them; nil when it
	// does not, as with SELECT *.
	BodyColumns []string
	// Body is the query of a table function whose Columns are nil, for
	// Catalog.ScriptTableFunctionOutput.
	Body string
	// ModelType is the upper-case model_type of a RoutineModel.
	ModelType string
	// Outputs is the num_principal_components of a PCA RoutineModel, whose
	// Columns are its feature columns; 0 when unknown.
	Outputs int

	// fingerprint caches Fingerprint() once the routine is finalized via
	// WithFingerprint, avoiding repeated string assembly during script overlay
	// replay on every keystroke.
	fingerprint string
}

// WithFingerprint returns a copy of r with its Fingerprint precomputed and
// cached so repeated overlay-digest updates do not rebuild the string.
func (r ScriptRoutine) WithFingerprint() ScriptRoutine {
	r.fingerprint = r.computeFingerprint()

	return r
}

// Fingerprint returns a string that changes whenever the routine's name,
// kind, or signature does.
func (r ScriptRoutine) Fingerprint() string {
	if r.fingerprint != "" {
		return r.fingerprint
	}

	return r.computeFingerprint()
}

func (r ScriptRoutine) computeFingerprint() string {
	var b strings.Builder

	fmt.Fprintf(&b, "%d:%s/%d:%s(", r.Kind, r.ModelType, r.Outputs, strings.ToLower(strings.Join(r.Name, ".")))
	for i, arg := range r.Args {
		if i > 0 {
			b.WriteByte(',')
		}

		if arg.Name != "" {
			b.WriteString(strings.ToLower(arg.Name))
			b.WriteByte(':')
		}

		switch {
		case arg.IsTable:
			b.WriteString("TABLE")
		case arg.Type == nil:
			b.WriteString("ANY")
		default:
			b.WriteString(arg.Type.SQLType())
		}
	}

	b.WriteString(")")
	if r.Returns != nil {
		b.WriteString(r.Returns.SQLType())
	}

	if r.Body != "" {
		b.WriteString("query(" + r.Body + ")")
	}

	if r.BodyColumns != nil {
		b.WriteString("body(" + strings.Join(r.BodyColumns, ",") + ")")
	}

	for _, col := range r.Columns {
		b.WriteString(";" + strings.ToLower(col.Name) + " " + col.SQLType())
	}

	return b.String()
}

// RoutineFromResolved extracts the routine that rs defines, when rs is a
// CREATE [TEMP] [AGGREGATE | TABLE] FUNCTION or CREATE PROCEDURE statement.
func RoutineFromResolved(rs googlesql.ResolvedStatementNode) (ScriptRoutine, bool) {
	switch stmt := rs.(type) {
	case *googlesql.ResolvedCreateFunctionStmt:
		return functionRoutine(stmt)
	case *googlesql.ResolvedCreateTableFunctionStmt:
		return tableFunctionRoutine(stmt)
	case *googlesql.ResolvedCreateProcedureStmt:
		name, err := stmt.NamePath()
		if err != nil || len(name) == 0 {
			return ScriptRoutine{}, false
		}

		names, _ := stmt.ArgumentNameList()
		sig, err := stmt.Signature()
		if err != nil || sig == nil {
			return ScriptRoutine{}, false
		}

		return ScriptRoutine{Kind: RoutineProcedure, Name: name, Args: routineArgs(sig, names)}, true
	case *googlesql.ResolvedCreateModelStmt:
		return modelRoutine(stmt)
	default:
		return ScriptRoutine{}, false
	}
}

func functionRoutine(stmt *googlesql.ResolvedCreateFunctionStmt) (ScriptRoutine, bool) {
	name, err := stmt.NamePath()
	if err != nil || len(name) == 0 {
		return ScriptRoutine{}, false
	}

	sig, err := stmt.Signature()
	if err != nil || sig == nil {
		return ScriptRoutine{}, false
	}

	names, _ := stmt.ArgumentNameList()
	r := ScriptRoutine{Kind: RoutineScalarFunction, Name: name, Args: routineArgs(sig, names)}
	if agg, aggErr := stmt.IsAggregate(); aggErr == nil && agg {
		r.Kind = RoutineAggregateFunction
	}

	if result, resErr := sig.ResultType(); resErr == nil && result != nil {
		if templated, tErr := result.IsTemplated(); tErr == nil && !templated {
			if t, typeErr := result.Type(); typeErr == nil && !isTypedNil(t) {
				col := googlesqlTypeToColumnMeta("", t)
				r.Returns = &col
			}
		}
	}

	return r, true
}

func tableFunctionRoutine(stmt *googlesql.ResolvedCreateTableFunctionStmt) (ScriptRoutine, bool) {
	name, err := stmt.NamePath()
	if err != nil || len(name) == 0 {
		return ScriptRoutine{}, false
	}

	sig, err := stmt.Signature()
	if err != nil || sig == nil {
		return ScriptRoutine{}, false
	}

	names, _ := stmt.ArgumentNameList()
	r := ScriptRoutine{Kind: RoutineTableFunction, Name: name, Args: routineArgs(sig, names)}

	outCols, _ := stmt.OutputColumnList()
	for _, oc := range outCols {
		if isTypedNil(oc) {
			continue
		}

		colName, _ := oc.Name()
		rc, colErr := oc.Column()
		if colErr != nil || isTypedNil(rc) {
			continue
		}

		t, typeErr := rc.Type()
		if typeErr != nil || isTypedNil(t) {
			continue
		}

		r.Columns = append(r.Columns, googlesqlTypeToColumnMeta(colName, t))
	}

	if len(r.Columns) == 0 {
		if code, codeErr := stmt.Code(); codeErr == nil {
			r.BodyColumns = bodySelectNames(code)
			r.Body = code
		}
	}

	return r, true
}

func routineArgs(sig *googlesql.FunctionSignature, names []string) []RoutineArg {
	args, err := sig.Arguments()
	if err != nil {
		return nil
	}

	out := make([]RoutineArg, 0, len(args))
	for i, arg := range args {
		ra := RoutineArg{}
		if i < len(names) {
			ra.Name = names[i]
		}

		if arg == nil {
			out = append(out, ra)

			continue
		}

		if rel, relErr := arg.IsRelation(); relErr == nil && rel {
			ra.IsTable = true
		} else if templated, tErr := arg.IsTemplated(); tErr == nil && !templated {
			if t, typeErr := arg.Type(); typeErr == nil && !isTypedNil(t) {
				col := googlesqlTypeToColumnMeta(ra.Name, t)
				ra.Type = &col
			}
		}

		out = append(out, ra)
	}

	return out
}

// AddRoutine registers a routine defined by an earlier script statement. A
// later definition of the same kind and name replaces an earlier one.
func (o *ScriptOverlay) AddRoutine(r ScriptRoutine) {
	if o == nil || len(r.Name) == 0 {
		return
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	for i := range o.routines {
		if routineClass(o.routines[i].Kind) == routineClass(r.Kind) &&
			strings.EqualFold(strings.Join(o.routines[i].Name, "."), strings.Join(r.Name, ".")) {
			o.routines[i] = r

			return
		}
	}

	o.routines = append(o.routines, r)
}

// routineClass groups kinds that callers look up through the same catalog
// entry point.
func routineClass(k RoutineKind) RoutineKind {
	if k == RoutineAggregateFunction {
		return RoutineScalarFunction
	}

	return k
}

// lookupRoutine finds a registered routine of the given class whose name
// matches path; see sameRoutineName.
func (o *ScriptOverlay) lookupRoutine(class RoutineKind, path []string, defaultProj, defaultDS string) (ScriptRoutine, bool) {
	if o == nil {
		return ScriptRoutine{}, false
	}

	parts := normalizePathParts(path)
	if len(parts) == 0 {
		return ScriptRoutine{}, false
	}

	o.mu.RLock()
	defer o.mu.RUnlock()

	for _, r := range o.routines {
		if routineClass(r.Kind) != class {
			continue
		}

		if sameRoutineName(r.Name, parts, defaultProj, defaultDS) {
			return r, true
		}
	}

	return ScriptRoutine{}, false
}

func sameRoutineName(defined, called []string, defaultProj, defaultDS string) bool {
	defined = normalizePathParts(defined)
	if strings.EqualFold(strings.Join(defined, "."), strings.Join(called, ".")) {
		return true
	}

	// A one-part definition is a temp routine, which no qualified name
	// reaches; a qualified definition is reached from any name that resolves
	// to it through the default project and dataset.
	if len(defined) < 2 || len(defined) > 3 || len(called) > 3 {
		return false
	}

	return strings.EqualFold(
		normalizeTableParts(defined, defaultProj, defaultDS).FullName(),
		normalizeTableParts(called, defaultProj, defaultDS).FullName(),
	)
}

func (c *catalogState) routineArgTypes(r ScriptRoutine) ([]*googlesql.FunctionArgumentType, error) {
	args := make([]*googlesql.FunctionArgumentType, 0, len(r.Args))
	for _, ra := range r.Args {
		var (
			arg *googlesql.FunctionArgumentType
			err error
		)

		switch {
		case ra.IsTable:
			arg, err = googlesql.NewFunctionArgumentTypeAnyRelation()
		case ra.Type == nil:
			arg, err = googlesql.NewFunctionArgumentType4(googlesql.SignatureArgumentKindArgTypeArbitrary, -1)
		default:
			var t googlesql.Googlesql_TypeNode
			t, err = c.columnTypeToGoogleSQL(*ra.Type)
			if err == nil {
				arg, err = googlesql.NewFunctionArgumentType3(t, -1)
			}
		}

		if err != nil {
			return nil, fmt.Errorf("routine %s argument %q: %w", strings.Join(r.Name, "."), ra.Name, err)
		}

		args = append(args, arg)
	}

	return args, nil
}

// scriptFunction builds the catalog Function for a script-defined scalar or
// aggregate function.
func (c *catalogState) scriptFunction(path []string, r ScriptRoutine) (*googlesql.Function, error) {
	args, err := c.routineArgTypes(r)
	if err != nil {
		return nil, err
	}

	var result *googlesql.FunctionArgumentType
	if r.Returns != nil {
		t, typeErr := c.columnTypeToGoogleSQL(*r.Returns)
		if typeErr != nil {
			return nil, typeErr
		}

		result, err = googlesql.NewFunctionArgumentType3(t, -1)
	} else {
		// GoogleSQL requires a concrete result type here; see
		// IsApproximationError for how callers treat the placeholder.
		strType, typeErr := c.tf.GetString()
		if typeErr != nil {
			return nil, typeErr
		}

		result, err = googlesql.NewFunctionArgumentType3(strType, -1)
		c.approx.addOpaque(path)
	}

	if err != nil {
		return nil, err
	}

	sig, err := googlesql.NewFunctionSignature3(result, args, 0)
	if err != nil {
		return nil, err
	}

	mode := googlesql.FunctionEnums_ModeScalar
	if r.Kind == RoutineAggregateFunction {
		mode = googlesql.FunctionEnums_ModeAggregate
	}

	fn, err := googlesql.NewFunction(path, "Script", mode, []*googlesql.FunctionSignature{sig}, &googlesql.FunctionOptions{})
	if err != nil {
		return nil, fmt.Errorf("NewFunction %q: %w", strings.Join(path, "."), err)
	}

	c.mu.Lock()
	c.keepFuncs = append(c.keepFuncs, fn)
	c.mu.Unlock()

	return fn, nil
}

// scriptTVF builds the catalog TVF for a script-defined table function. When
// the output schema depends on the arguments, it forwards the schema of a
// leading table argument or, failing that, uses the generic stub schema;
// either way the lookup counts as a stub TVF for IsApproximationError.
func (c *catalogState) scriptTVF(path []string, r ScriptRoutine) (*googlesql.TableValuedFunction, error) {
	args, err := c.routineArgTypes(r)
	if err != nil {
		return nil, err
	}

	result, err := googlesql.NewFunctionArgumentTypeAnyRelation()
	if err != nil {
		return nil, err
	}

	sig, err := googlesql.NewFunctionSignature3(result, args, 0)
	if err != nil {
		return nil, err
	}

	sigs := []*googlesql.FunctionSignature{sig}

	cols := r.Columns
	if len(cols) == 0 {
		// The schema ScriptTableFunctionOutput computed for this
		// statement's calls is exact, so no approximation is recorded.
		c.mu.Lock()
		cols = c.tvfOutputs[strings.ToUpper(strings.Join(path, "."))]
		c.mu.Unlock()
	}

	if len(cols) == 0 && len(r.Args) > 0 && r.Args[0].IsTable {
		tvf, fwdErr := googlesql.NewForwardInputSchemaToOutputSchemaTVF2(path, sigs, nil)
		if fwdErr != nil {
			return nil, fmt.Errorf("NewForwardInputSchemaToOutputSchemaTVF2 %q: %w", strings.Join(path, "."), fwdErr)
		}

		c.keepTVF(tvf)
		c.approx.addTVF(scriptTVFProfile(r, true))

		return tvf.TableValuedFunction, nil
	}

	if len(cols) == 0 {
		cols = stubTVFOutputColumns("")
		c.approx.addTVF(scriptTVFProfile(r, false))
	}

	relSchema, err := c.tvfRelation(cols)
	if err != nil {
		return nil, err
	}

	tvf, err := googlesql.NewFixedOutputSchemaTVF3(path, sigs, relSchema, nil)
	if err != nil {
		return nil, fmt.Errorf("NewFixedOutputSchemaTVF3 %q: %w", strings.Join(path, "."), err)
	}

	c.keepTVF(tvf)

	return tvf.TableValuedFunction, nil
}

// scriptProcedure builds the catalog Procedure for a script-defined
// procedure.
func (c *catalogState) scriptProcedure(path []string, r ScriptRoutine) (*googlesql.Procedure, error) {
	args, err := c.routineArgTypes(r)
	if err != nil {
		return nil, err
	}

	result, err := googlesql.NewFunctionArgumentType4(googlesql.SignatureArgumentKindArgTypeVoid, -1)
	if err != nil {
		return nil, err
	}

	sig, err := googlesql.NewFunctionSignature3(result, args, 0)
	if err != nil {
		return nil, err
	}

	proc, err := googlesql.NewProcedure(path, sig)
	if err != nil {
		return nil, fmt.Errorf("NewProcedure %q: %w", strings.Join(path, "."), err)
	}

	c.mu.Lock()
	c.keepProcs = append(c.keepProcs, proc)
	c.mu.Unlock()

	return proc, nil
}

// DeclaredColumn analyzes the declared SQL type typeSQL into a column named
// name, for a routine signature read from the parse tree. ok is false when
// the type does not analyze.
func DeclaredColumn(name, typeSQL string, opts *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) (ColumnMeta, bool) {
	t, err := AnalyzeType(typeSQL, opts, tf)
	if err != nil || t == nil {
		return ColumnMeta{}, false
	}

	return googlesqlTypeToColumnMeta(name, t), true
}
