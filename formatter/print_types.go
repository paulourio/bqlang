package formatter

import (
	"strings"

	"github.com/goccy/go-googlesql"
)

func (p *printer) visitArrayColumnSchema(n *googlesql.ASTArrayColumnSchema, d printerData) {
	p.visitElementTypeColumnSchema("ARRAY", n, d)
}

func (p *printer) visitRangeColumnSchema(n *googlesql.ASTRangeColumnSchema, d printerData) {
	p.visitElementTypeColumnSchema("RANGE", n, d)
}

func (p *printer) printAngleBlock(typeName, body string, simple, nestedLeft bool) {
	if simple {
		p.print(typeName + "<" + body + ">")

		return
	}

	if nestedLeft {
		inner := p.nest()
		inner.println(typeName + "<")
		inner.incDepth()
		inner.println(body)
		inner.decDepth()
		inner.print(">")
		p.print(inner.unnestLeft())

		return
	}

	p.println(typeName + "<")
	p.incDepth()
	p.print(body)
	p.println("")
	p.decDepth()
	p.print(">")
}

func (p *printer) printMapBody(n, key, val googlesql.ASTNode, d printerData) {
	keyStr := p.toString(key, d)
	valStr := p.toString(val, d)
	p.print(p.typenameFromNode(n, "MAP") + "<" + keyStr + ", " + valStr + ">")
}

func (p *printer) typenameFromNode(n googlesql.ASTNode, canonical string) string {
	style := p.fmt.opts.TypeStyle
	if style != AsIs && style != Unspecified {
		return p.typename(canonical)
	}

	return preserveLeadingWords(p.nodeErasedInput(n), canonical)
}

func preserveLeadingWords(raw, canonical string) string {
	want := strings.Fields(canonical)
	if len(want) == 0 {
		return canonical
	}

	matched := make([]string, 0, len(want))
	pos := 0

	for _, w := range want {
		for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t' || raw[pos] == '\n' || raw[pos] == '\r') {
			pos++
		}

		start := pos
		for pos < len(raw) && isIdentChar(raw[pos]) {
			pos++
		}

		if pos == start || !strings.EqualFold(raw[start:pos], w) {
			return canonical
		}

		matched = append(matched, raw[start:pos])
	}

	return strings.Join(matched, " ")
}

func (p *printer) visitElementTypeColumnSchema(
	kw string,
	n googlesql.ASTElementTypeColumnSchemaNode,
	d printerData,
) {
	p.moveBefore(n)

	pp := p.nest()
	simple := isSimpleColumnSchema(p.tree, n)

	elem, _ := n.ElementSchema()
	p2 := pp.nest()
	p2.accept(elem, d)

	pp.printAngleBlock(pp.typenameFromNode(n, kw), p2.unnestLeft(), simple, true)
	pp.printColumnSchemaTail(n, false, d)

	p.print(pp.unnestLeft())
	p.movePast(n)
}

func (p *printer) visitArrayType(n *googlesql.ASTArrayType, d printerData) {
	et, _ := n.ElementType()
	collate, _ := n.Collate()
	p.visitParameterizedContainerType("ARRAY", n, et, collate, d)
}

func (p *printer) visitRangeType(n *googlesql.ASTRangeType, d printerData) {
	et, _ := n.ElementType()
	collate, _ := n.Collate()
	p.visitParameterizedContainerType("RANGE", n, et, collate, d)
}

func (p *printer) visitParameterizedContainerType(
	kw string,
	n googlesql.ASTNode,
	et googlesql.ASTTypeNode,
	collate *googlesql.ASTCollate,
	d printerData,
) {
	pp := p.nest()
	pp.moveBefore(n)

	simple := isSimpleType(p.tree, et)
	pp2 := pp.nest()
	pp2.accept(et, d)

	var body string
	if simple {
		body = pp2.String()
	} else {
		body = pp2.unnest()
	}

	pp.printAngleBlock(pp.typenameFromNode(n, kw), body, simple, false)
	pp.accept(collate, d)
	p.print(pp.encoded())
}

func (p *printer) visitMapType(n *googlesql.ASTMapType, d printerData) {
	pp := p.nest()
	pp.moveBefore(n)

	kt, _ := n.KeyType()
	vt, _ := n.ValueType()
	collate, _ := n.Collate()

	pp.printMapBody(n, kt, vt, d)
	pp.accept(collate, d)
	p.print(pp.encoded())
}

func (p *printer) visitColumnDefinition(n *googlesql.ASTColumnDefinition, d printerData) {
	p.moveBefore(n)

	name, _ := n.Name()
	schema, _ := n.Schema()

	p.accept(name, d)
	p.print("\v")
	p.acceptNestedString(schema, d)
}

func (p *printer) visitColumnSchema(n *googlesql.ASTColumnSchema, _ printerData) {
	p.addError(&PrinterError{
		Msg:   "unexpected abstract column schema node",
		Node:  n,
		Input: &p.input,
	})
}

func (p *printer) printColumnSchemaTail(
	n googlesql.ASTColumnSchemaNode,
	includeTypeParams bool,
	d printerData,
) {
	if includeTypeParams {
		tp, _ := n.TypeParameters()
		p.accept(tp, d)
	}

	collate, _ := n.Collate()
	gen, _ := n.GeneratedColumnInfo()
	def, _ := n.DefaultExpression()
	attrs, _ := n.Attributes()
	opts, _ := n.OptionsList()

	p.accept(collate, d)
	p.accept(gen, d)

	if nodeDefined(def) {
		p.print(p.keyword("DEFAULT"))
		p.acceptNested(def, d)
	}

	p.accept(attrs, d)
	p.accept(opts, d)
}

func (p *printer) visitMapColumnSchema(n *googlesql.ASTMapColumnSchema, d printerData) {
	p.moveBefore(n)

	ks, _ := n.KeySchema()
	vs, _ := n.ValueSchema()

	pp := p.nest()
	pp.printMapBody(n, ks, vs, d)
	pp.printColumnSchemaTail(n, false, d)

	p.print(pp.unnestLeft())
	p.movePast(n)
}

func (p *printer) visitInferredTypeColumnSchema(n *googlesql.ASTInferredTypeColumnSchema, d printerData) {
	p.moveBefore(n)

	pp := p.nest()
	pp.printColumnSchemaTail(n, false, d)
	p.print(strings.TrimPrefix(pp.unnest(), "\v"))
	p.movePast(n)
}

func (p *printer) visitSimpleColumnSchema(n *googlesql.ASTSimpleColumnSchema, d printerData) {
	p.moveBefore(n)

	typeName, _ := n.TypeName()

	pp := p.nest()
	pp.print(p.typename(pp.rawPathString(typeName, d)))
	pp.printColumnSchemaTail(n, true, d)

	p.print(pp.unnest())
	p.movePast(n)
}

func (p *printer) visitSimpleType(n *googlesql.ASTSimpleType, d printerData) {
	p.moveBefore(n)

	typeName, _ := n.TypeName()
	tp, _ := n.TypeParameters()
	collate, _ := n.Collate()

	p.print(p.typename(p.rawPathString(typeName, d)))
	p.accept(tp, d)
	p.accept(collate, d)
}

func (p *printer) visitStructColumnSchema(n *googlesql.ASTStructColumnSchema, d printerData) {
	p.moveBefore(n)

	pp := p.nest()
	simple := isSimpleColumnSchema(p.tree, n)
	p1 := pp.nest()

	fields := selectChildrenOfType[*googlesql.ASTStructColumnField](p.tree, n)
	printCommaList(p1, fields, d, commaListOpts{multiline: true})

	pp.printAngleBlock(pp.typenameFromNode(n, "STRUCT"), p1.unnestLeft(), simple, true)
	pp.printColumnSchemaTail(n, false, d)

	p.print(pp.unnestLeft())
	p.movePast(n)
}

func (p *printer) visitStructField(n *googlesql.ASTStructField, d printerData) {
	p.moveBefore(n)
	name, _ := n.Name()
	typ, _ := n.Type()

	p.accept(name, d)
	p.acceptNested(typ, d)
}

func (p *printer) visitStructType(n *googlesql.ASTStructType, d printerData) {
	pp := p.nest()
	pp.moveBefore(n)

	fields := selectChildrenOfType[*googlesql.ASTStructField](p.tree, n)
	simple := areSimpleStructFields(p.tree, fields)
	pp2 := pp.nest()

	printCommaList(pp2, fields, d, commaListOpts{multiline: !simple})
	pp.printAngleBlock(pp.typenameFromNode(n, "STRUCT"), pp2.unnestLeft(), simple, false)

	tp, _ := n.TypeParameters()
	collate, _ := n.Collate()

	pp.accept(tp, d)
	pp.accept(collate, d)
	p.print(pp.unnest())
}

func (p *printer) visitTemplatedParameterType(n *googlesql.ASTTemplatedParameterType, _ printerData) {
	p.moveBefore(n)
	kind, _ := n.Kind()

	switch kind {
	case googlesql.ASTTemplatedParameterTypeEnums_TemplatedTypeKindUninitialized,
		googlesql.ASTTemplatedParameterTypeEnums_TemplatedTypeKindAnyType:
		p.print(p.typenameFromNode(n, "ANY TYPE"))
	case googlesql.ASTTemplatedParameterTypeEnums_TemplatedTypeKindAnyProto:
		p.print(p.typenameFromNode(n, "ANY PROTO"))
	case googlesql.ASTTemplatedParameterTypeEnums_TemplatedTypeKindAnyEnum:
		p.print(p.typenameFromNode(n, "ANY ENUM"))
	case googlesql.ASTTemplatedParameterTypeEnums_TemplatedTypeKindAnyStruct:
		p.print(p.typenameFromNode(n, "ANY STRUCT"))
	case googlesql.ASTTemplatedParameterTypeEnums_TemplatedTypeKindAnyArray:
		p.print(p.typenameFromNode(n, "ANY ARRAY"))
	case googlesql.ASTTemplatedParameterTypeEnums_TemplatedTypeKindAnyTable:
		p.print(p.typenameFromNode(n, "ANY TABLE"))
	}

	p.movePast(n)
}

func (p *printer) visitTVFSchema(n *googlesql.ASTTVFSchema, d printerData) {
	cols := selectChildrenOfType[*googlesql.ASTTVFSchemaColumn](p.tree, n)
	simple := len(cols) <= 4 && areSimpleTVFSchemaColumns(p.tree, cols)

	pp := p.nest()
	pp.moveBefore(n)

	p1 := pp.nest()
	printCommaList(p1, cols, d, commaListOpts{multiline: !simple})

	parent := p.tree.parent(n)
	isReturnSchema := nodeDefined(parent) && p.tree.kind(parent) == googlesql.ASTNodeKindAstCreateTableFunctionStatement

	if isReturnSchema {
		pp.print(pp.keyword("RETURNS"))
		if !simple {
			pp.println("")
			pp.incDepth()
		}
	}

	pp.printAngleBlock(pp.typenameFromNode(n, "TABLE"), p1.unnestLeft(), simple, false)

	if isReturnSchema && !simple {
		pp.decDepth()
	}

	p.print(pp.unnestLeft())
}

func (p *printer) visitTVFSchemaColumn(n *googlesql.ASTTVFSchemaColumn, d printerData) {
	pp := p.nest()
	pp.moveBefore(n)
	name, _ := n.Name()
	typ, _ := n.Type()

	pp.accept(name, d)
	pp.acceptNested(typ, d)
	p.print(pp.encoded())
}

func (p *printer) visitTypeParameterList(n *googlesql.ASTTypeParameterList, d printerData) {
	p.moveBefore(n)
	p.print("(")

	params := selectChildrenOfType[googlesql.ASTLeafNode](p.tree, n)
	printNestedWithSep(p, params, d, ",")
	p.print(")")
}

func (p *printer) visitFunctionType(n *googlesql.ASTFunctionType, d printerData) {
	p.moveBefore(n)

	argList, _ := n.ArgList()
	retType, _ := n.ReturnType()
	tp, _ := n.TypeParameters()
	collate, _ := n.Collate()

	args := selectChildrenOfType[googlesql.ASTTypeNode](p.tree, argList)

	pp := p.nest()
	argPrinters, argsMultiline := pp.renderFunctionTypeArgs(args, d)

	pRet := pp.nest()
	pRet.accept(retType, d)
	pRet.flushCommentsBeforeFunctionTypeClose(n, retType)

	retRaw := pRet.String()
	retMultiline := p.hasLineBreakOrLineComment(retRaw)

	fnType := pp.typenameFromNode(n, "FUNCTION")
	if !argsMultiline && !retMultiline {
		argStrs := alignedPrinterStrings(argPrinters)
		pp.print(fnType + "<(" + strings.Join(argStrs, ", ") + ") -> " + alignNested(retRaw) + ">")
	} else {
		pp.printMultilineFunctionType(fnType, argPrinters, argsMultiline, pRet)
	}

	pp.accept(tp, d)
	pp.accept(collate, d)

	p.print(pp.unnest())
	p.movePast(n)
}

func (p *printer) renderFunctionTypeArgs(args []googlesql.ASTTypeNode, d printerData) ([]*printer, bool) {
	argPrinters := make([]*printer, len(args))
	multiline := false

	for i, arg := range args {
		ap := p.nest()
		ap.accept(arg, d)
		argPrinters[i] = ap

		if p.hasLineBreakOrLineComment(ap.String()) {
			multiline = true
		}
	}

	return argPrinters, multiline
}

func (p *printer) flushCommentsBeforeFunctionTypeClose(
	n *googlesql.ASTFunctionType,
	retType googlesql.ASTTypeNode,
) {
	_, retEnd := p.tree.span(retType)
	_, nEnd := p.tree.span(n)
	if retEnd <= 0 || nEnd <= retEnd {
		return
	}

	if gtIdx := strings.IndexByte(p.viewErasedInput(retEnd, nEnd), '>'); gtIdx >= 0 {
		p.moveAt(retEnd + gtIdx)
	}
}

func (p *printer) printMultilineFunctionType(fnType string, argPrinters []*printer, argsMultiline bool, pRet *printer) {
	p.println(fnType + "<")
	p.incDepth()

	if !argsMultiline {
		argStrs := alignedPrinterStrings(argPrinters)
		p.println("(" + strings.Join(argStrs, ", ") + ") ->")
	} else {
		p.println("(")
		p.incDepth()

		for i, ap := range argPrinters {
			if i > 0 {
				p.println(",")
			}

			p.print(ap.unnest())
		}

		p.println("")
		p.decDepth()
		p.println(") ->")
	}

	p.incDepth()
	p.print(pRet.unnest())
	p.println("")
	p.decDepth()
	p.decDepth()
	p.print(">")
}

func alignedPrinterStrings(printers []*printer) []string {
	out := make([]string, len(printers))
	for i, pr := range printers {
		out[i] = alignNested(pr.String())
	}

	return out
}

func (p *printer) hasLineBreakOrLineComment(s string) bool {
	return strings.Contains(s, "\n") ||
		strings.Contains(s, p.fmt.sentinels.trailingComment) ||
		strings.Contains(s, p.fmt.sentinels.unalignedLineComment)
}
