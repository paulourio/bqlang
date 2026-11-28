package rulegen

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// OptionType is the TOML value type of one [lint.rules.<rule>] option.
type OptionType string

// Option value types accepted by bqconfig rule option decoders.
const (
	OptionBool        OptionType = "boolean"
	OptionInt         OptionType = "integer"
	OptionString      OptionType = "string"
	OptionStringArray OptionType = "array of strings"
)

// Option describes one key of a [lint.rules.<rule>] table as bqconfig decodes
// and validates it.
type Option struct {
	Name          string
	Type          OptionType
	Enum          []string // allowed string values; empty means unconstrained
	Minimum       *int     // inclusive lower bound for integers
	Regex         bool     // value must compile as a Go regular expression
	NonEmptyItems bool     // array items must not be blank
}

// OptionCatalog maps an upper-case rule code (or the "BQN" family key) to the
// options its [lint.rules.<key>] table accepts, in declaration order. A code
// mapped to an empty slice accepts an empty table only.
type OptionCatalog map[string][]Option

// errOptionSource reports a bqconfig source shape the parser does not understand.
var errOptionSource = errors.New("rulegen: unsupported bqconfig option schema source")

const (
	entryDefsFunc   = "allRuleEntryDefs"
	optsTypeName    = "opts"
	fnValidateEnum  = "validateEnumOption"
	fnValidateRegex = "validateRegexOption"
	fnValidateItems = "validateNonEmptyStrings"
	fnRuleOptsInt   = "Int"
)

// ParseOptionCatalog extracts per-rule option schemas from the bqconfig
// package sources (file name to content). bqconfig keeps each schema as a
// decode struct plus validation code inside a closure, so the source is the
// only place the option names, types, and constraints are written down. The
// parser reads that source instead of duplicating it.
func ParseOptionCatalog(sources map[string][]byte) (OptionCatalog, error) {
	fset := token.NewFileSet()
	funcs := make(map[string]*ast.FuncDecl)

	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		file, err := parser.ParseFile(fset, name, sources[name], parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("rulegen: parse bqconfig source: %w", err)
		}

		for _, decl := range file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil {
				funcs[fd.Name.Name] = fd
			}
		}
	}

	entries, ok := funcs[entryDefsFunc]
	if !ok {
		return nil, fmt.Errorf("%w: func %s not found", errOptionSource, entryDefsFunc)
	}

	bindings, err := ruleSchemaBindings(entries)
	if err != nil {
		return nil, err
	}

	out := make(OptionCatalog, len(bindings))
	for _, b := range bindings {
		if b.schemaFunc == "" {
			out[b.code] = []Option{}

			continue
		}

		fd, ok := funcs[b.schemaFunc]
		if !ok {
			return nil, fmt.Errorf("%w: schema func %s for %s not found", errOptionSource, b.schemaFunc, b.code)
		}

		opts, err := parseSchemaFunc(fd, funcs)
		if err != nil {
			return nil, fmt.Errorf("%s (%s): %w", b.code, b.schemaFunc, err)
		}

		out[b.code] = opts
	}

	return out, nil
}

type schemaBinding struct {
	code       string
	schemaFunc string
}

// ruleSchemaBindings maps each ruleEntryDef code to the schema constructor it
// uses, following both `schema: new(schemaX())` and `x := schemaX(); schema: &x`.
func ruleSchemaBindings(fd *ast.FuncDecl) ([]schemaBinding, error) {
	locals, lit := entryDefsBody(fd)
	if lit == nil {
		return nil, fmt.Errorf("%w: %s must return a composite literal", errOptionSource, entryDefsFunc)
	}

	out := make([]schemaBinding, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		entry, ok := elt.(*ast.CompositeLit)
		if !ok {
			return nil, fmt.Errorf("%w: unexpected ruleEntryDef element %T", errOptionSource, elt)
		}

		b, err := parseEntryDef(entry, locals)
		if err != nil {
			return nil, err
		}

		out = append(out, b)
	}

	return out, nil
}

// entryDefsBody returns the `name := schemaX()` locals of fd and the
// composite literal it returns.
func entryDefsBody(fd *ast.FuncDecl) (map[string]string, *ast.CompositeLit) {
	locals := make(map[string]string)
	var lit *ast.CompositeLit

	for _, stmt := range fd.Body.List {
		switch s := stmt.(type) {
		case *ast.AssignStmt:
			for i, lhs := range s.Lhs {
				if i < len(s.Rhs) {
					if name := calledFuncName(s.Rhs[i]); name != "" && identName(lhs) != "" {
						locals[identName(lhs)] = name
					}
				}
			}
		case *ast.ReturnStmt:
			if len(s.Results) == 1 {
				lit, _ = s.Results[0].(*ast.CompositeLit)
			}
		}
	}

	return locals, lit
}

func parseEntryDef(entry *ast.CompositeLit, locals map[string]string) (schemaBinding, error) {
	var b schemaBinding

	for _, field := range entry.Elts {
		kv, ok := field.(*ast.KeyValueExpr)
		if !ok {
			continue
		}

		switch identName(kv.Key) {
		case "code":
			b.code = strings.ToUpper(stringLit(kv.Value))
		case "schema":
			b.schemaFunc = schemaRef(kv.Value, locals)
			if b.schemaFunc == "" {
				return b, fmt.Errorf("%w: unrecognized schema expression in %s entry", errOptionSource, b.code)
			}
		}
	}

	if b.code == "" {
		return b, fmt.Errorf("%w: ruleEntryDef without a code literal", errOptionSource)
	}

	return b, nil
}

// schemaRef resolves `new(schemaX())` or `&local` to the constructor name.
func schemaRef(expr ast.Expr, locals map[string]string) string {
	switch e := expr.(type) {
	case *ast.CallExpr:
		if identName(e.Fun) == "new" && len(e.Args) == 1 {
			return calledFuncName(e.Args[0])
		}
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return locals[identName(e.X)]
		}
	}

	return ""
}

// parseSchemaFunc reads the `type opts struct` decode target of a schema
// constructor and the validation calls in its body and in same-file helpers it
// calls.
func parseSchemaFunc(fd *ast.FuncDecl, funcs map[string]*ast.FuncDecl) ([]Option, error) {
	opts, err := decodeStructOptions(fd)
	if err != nil {
		return nil, err
	}

	byName := make(map[string]*Option, len(opts))
	for i := range opts {
		byName[opts[i].Name] = &opts[i]
	}

	visited := map[string]bool{fd.Name.Name: true}
	queue := []*ast.FuncDecl{fd}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		for _, callee := range applyConstraints(cur, byName) {
			if callee == fnValidateEnum || callee == fnValidateRegex || callee == fnValidateItems || visited[callee] {
				continue
			}

			if next, ok := funcs[callee]; ok {
				visited[callee] = true
				queue = append(queue, next)
			}
		}
	}

	return opts, nil
}

func decodeStructOptions(fd *ast.FuncDecl) ([]Option, error) {
	var st *ast.StructType

	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if ts, ok := n.(*ast.TypeSpec); ok && ts.Name.Name == optsTypeName {
			st, _ = ts.Type.(*ast.StructType)

			return false
		}

		return st == nil
	})

	if st == nil {
		return nil, fmt.Errorf("%w: no `type %s struct` decode target", errOptionSource, optsTypeName)
	}

	out := make([]Option, 0, len(st.Fields.List))
	for _, f := range st.Fields.List {
		if f.Tag == nil {
			return nil, fmt.Errorf("%w: option field without toml tag", errOptionSource)
		}

		tag, err := strconv.Unquote(f.Tag.Value)
		if err != nil {
			return nil, fmt.Errorf("%w: bad struct tag %s", errOptionSource, f.Tag.Value)
		}

		name, _, _ := strings.Cut(reflect.StructTag(tag).Get("toml"), ",")
		if name == "" {
			return nil, fmt.Errorf("%w: option field without toml name", errOptionSource)
		}

		typ, err := optionType(f.Type)
		if err != nil {
			return nil, fmt.Errorf("option %s: %w", name, err)
		}

		out = append(out, Option{Name: name, Type: typ})
	}

	return out, nil
}

func optionType(expr ast.Expr) (OptionType, error) {
	switch e := expr.(type) {
	case *ast.StarExpr:
		switch identName(e.X) {
		case "bool":
			return OptionBool, nil
		case "int":
			return OptionInt, nil
		case "string":
			return OptionString, nil
		}
	case *ast.ArrayType:
		if e.Len == nil && identName(e.Elt) == "string" {
			return OptionStringArray, nil
		}
	}

	return "", fmt.Errorf("%w: unsupported option field type %T", errOptionSource, expr)
}

// applyConstraints records enum, regex, non-empty-item, and minimum
// constraints found in fd onto the named options, and returns the names of
// every function fd calls so helpers can be followed.
func applyConstraints(fd *ast.FuncDecl, byName map[string]*Option) []string {
	rangeLists := make(map[string][]string) // loop variable -> string literals it ranges over
	intVars := make(map[string][]string)    // variable bound to m.Int(key) -> option keys
	var callees []string

	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.RangeStmt:
			if id, ok := node.Value.(*ast.Ident); ok {
				if lits := stringListLit(node.X); lits != nil {
					rangeLists[id.Name] = lits
				}
			}
		case *ast.AssignStmt:
			bindIntVars(node, rangeLists, intVars)
		case *ast.BinaryExpr:
			applyMinimum(node, intVars, byName)
		case *ast.CallExpr:
			name := calledFuncName(node)
			if name != "" {
				callees = append(callees, name)
			}

			applyValidatorCall(name, node, rangeLists, byName)
		}

		return true
	})

	return callees
}

func bindIntVars(node *ast.AssignStmt, rangeLists, intVars map[string][]string) {
	if len(node.Lhs) == 0 || len(node.Rhs) != 1 {
		return
	}

	call, ok := node.Rhs[0].(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return
	}

	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != fnRuleOptsInt {
		return
	}

	if id, ok := node.Lhs[0].(*ast.Ident); ok {
		intVars[id.Name] = keyNames(call.Args[0], rangeLists)
	}
}

func applyMinimum(node *ast.BinaryExpr, intVars map[string][]string, byName map[string]*Option) {
	if node.Op != token.LSS {
		return
	}

	keys := intVars[identName(node.X)]
	lit, ok := node.Y.(*ast.BasicLit)
	if len(keys) == 0 || !ok || lit.Kind != token.INT {
		return
	}

	bound, err := strconv.Atoi(lit.Value)
	if err != nil {
		return
	}

	for _, k := range keys {
		if o := byName[k]; o != nil && o.Type == OptionInt {
			o.Minimum = &bound
		}
	}
}

func applyValidatorCall(name string, call *ast.CallExpr, rangeLists map[string][]string, byName map[string]*Option) {
	if len(call.Args) == 0 {
		return
	}

	for _, key := range keyNames(call.Args[0], rangeLists) {
		o := byName[key]
		if o == nil {
			continue
		}

		switch name {
		case fnValidateEnum:
			for _, arg := range call.Args[2:] {
				if v := stringLit(arg); v != "" && !slices.Contains(o.Enum, v) {
					o.Enum = append(o.Enum, v)
				}
			}
		case fnValidateRegex:
			o.Regex = true
		case fnValidateItems:
			o.NonEmptyItems = true
		}
	}
}

// keyNames resolves an option key argument that is either a string literal or
// a loop variable ranging over a string-slice literal.
func keyNames(expr ast.Expr, rangeLists map[string][]string) []string {
	if s := stringLit(expr); s != "" {
		return []string{s}
	}

	return rangeLists[identName(expr)]
}

func stringListLit(expr ast.Expr) []string {
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return nil
	}

	out := make([]string, 0, len(lit.Elts))
	for _, e := range lit.Elts {
		s := stringLit(e)
		if s == "" {
			return nil
		}

		out = append(out, s)
	}

	return out
}

func calledFuncName(expr ast.Expr) string {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return ""
	}

	return identName(call.Fun)
}

func identName(expr ast.Expr) string {
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}

	return ""
}

func stringLit(expr ast.Expr) string {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}

	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return ""
	}

	return s
}
