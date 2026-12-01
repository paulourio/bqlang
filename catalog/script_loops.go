package catalog

import (
	"errors"
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"
)

// LoopRecordType returns the type of the variable of a FOR ... IN (query)
// loop: a STRUCT with one field per output column of the query, which rs is
// the analysis of.
func LoopRecordType(tf *googlesql.TypeFactory, rs googlesql.ResolvedStatementNode) (googlesql.Googlesql_TypeNode, bool) {
	query, ok := rs.(*googlesql.ResolvedQueryStmt)
	if !ok || tf == nil {
		return nil, false
	}

	cols, err := query.OutputColumnList()
	if err != nil {
		return nil, false
	}

	fields := make([]*googlesql.StructField, 0, len(cols))
	for _, oc := range cols {
		if isTypedNil(oc) {
			return nil, false
		}

		name, _ := oc.Name()
		rc, colErr := oc.Column()
		if colErr != nil || isTypedNil(rc) {
			return nil, false
		}

		t, typeErr := rc.Type()
		if typeErr != nil || isTypedNil(t) {
			return nil, false
		}

		fields = append(fields, &googlesql.StructField{Name: name, Type_: t})
	}

	st, err := tf.MakeStructType2(fields)
	if err != nil || isTypedNil(st) {
		return nil, false
	}

	return st, true
}

// BindVariable makes name a variable of type t until the returned function
// runs, which restores what name referred to before. It scopes the variable
// of a FOR ... IN loop to the loop body. The caller rebuilds its Catalog
// after both calls, as for AddVariable.
func (o *ScriptOverlay) BindVariable(name string, t googlesql.Googlesql_TypeNode) (func(), error) {
	if o == nil || name == "" || isTypedNil(t) {
		return nil, errors.New("ScriptOverlay.BindVariable: invalid variable or type")
	}

	val, err := googlesql.NewValueNull(t)
	if err != nil {
		return nil, fmt.Errorf("ScriptOverlay.BindVariable value %q: %w", name, err)
	}

	constant, err := googlesql.NewSimpleConstantCreate([]string{name}, val)
	if err != nil {
		return nil, fmt.Errorf("ScriptOverlay.BindVariable constant %q: %w", name, err)
	}

	key := strings.ToLower(name)

	o.mu.Lock()
	prev, hadPrev := o.variables[key]
	o.variables[key] = constant
	o.mu.Unlock()

	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()

		if hadPrev {
			o.variables[key] = prev
		} else {
			delete(o.variables, key)
		}
	}, nil
}

// IsUntypedLoopVariableError reports whether err only says that one of
// names, the variables of enclosing FOR ... IN loops whose query failed to
// analyze, is unknown. The query's own error is the one to report; this one
// follows from it.
func IsUntypedLoopVariableError(err error, names []string) bool {
	if err == nil {
		return false
	}

	rest, ok := strings.CutPrefix(err.Error(), "Unrecognized name: ")
	if !ok {
		return false
	}

	for _, name := range names {
		if name == "" || len(rest) < len(name) {
			continue
		}

		if strings.EqualFold(rest[:len(name)], name) && (len(rest) == len(name) || !isIdentByte(rest[len(name)])) {
			return true
		}
	}

	return false
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
