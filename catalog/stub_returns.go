package catalog

import (
	"strings"
	"sync"

	"github.com/paulourio/bqlang/internal/funcdocs"
)

// documentedReturnTypes maps upper-case function names to the result type
// their BigQuery reference documents, for the functions whose documented
// return type names exactly one type; see docReturnType.
var documentedReturnTypes = sync.OnceValue(func() map[string]ColumnMeta {
	docs := funcdocs.All()
	out := make(map[string]ColumnMeta, len(docs))
	for _, doc := range docs {
		if col, ok := docReturnType(doc.Name, doc.ReturnType); ok {
			out[strings.ToUpper(doc.Name)] = col
		}
	}

	return out
})

// docReturnType reads the result type from the free-text return type of a
// function's documentation, such as "`BOOL`", "KLL sketch as `BYTES`", or
// "`ML.DISTANCE` returns a `FLOAT64` value that ...". It accepts the text
// only when its backticked spans name exactly one distinct type and the text
// does not open with a condition ("If you don't specify ..."), since such
// text describes one case of several. Bare STRUCT and ARRAY, which leave the
// fields or elements unknown, do not count as types.
func docReturnType(name, text string) (ColumnMeta, bool) {
	text = strings.TrimSpace(text)
	if text == "" || strings.HasPrefix(text, "If ") {
		return ColumnMeta{}, false
	}

	var (
		found ColumnMeta
		key   string
	)

	spans := strings.Split(text, "`")
	for i := 1; i < len(spans); i += 2 {
		span := strings.TrimSpace(spans[i])
		if strings.EqualFold(span, name) {
			continue
		}

		col, ok := parseDocType(span)
		if !ok {
			continue
		}

		if sql := col.SQLType(); key == "" {
			found, key = col, sql
		} else if sql != key {
			return ColumnMeta{}, false
		}
	}

	return found, key != ""
}

// parseDocType parses a BigQuery type as the documentation writes it.
func parseDocType(s string) (ColumnMeta, bool) {
	p := docTypeParser{src: s}
	col, ok := p.parseType("")
	p.skipSpace()

	return col, ok && p.pos == len(p.src)
}

type docTypeParser struct {
	src string
	pos int
}

func (p *docTypeParser) skipSpace() {
	for p.pos < len(p.src) && (p.src[p.pos] == ' ' || p.src[p.pos] == '\n' || p.src[p.pos] == '\t') {
		p.pos++
	}
}

func (p *docTypeParser) ident() string {
	p.skipSpace()
	start := p.pos
	for p.pos < len(p.src) && isIdentByte(p.src[p.pos]) {
		p.pos++
	}

	return p.src[start:p.pos]
}

func (p *docTypeParser) consume(b byte) bool {
	p.skipSpace()
	if p.pos < len(p.src) && p.src[p.pos] == b {
		p.pos++

		return true
	}

	return false
}

func (p *docTypeParser) parseType(name string) (ColumnMeta, bool) {
	word := strings.ToUpper(p.ident())
	switch word {
	case "ARRAY":
		if !p.consume('<') {
			return ColumnMeta{}, false
		}

		elem, ok := p.parseType(name)
		if !ok || elem.Mode == ModeRepeated || !p.consume('>') {
			return ColumnMeta{}, false
		}

		elem.Mode = ModeRepeated

		return elem, true
	case "STRUCT":
		return p.parseStruct(name)
	case "RANGE":
		if !p.consume('<') {
			return ColumnMeta{}, false
		}

		elem := strings.ToUpper(p.ident())
		if !isDocRangeElement(elem) || !p.consume('>') {
			return ColumnMeta{}, false
		}

		return ColumnMeta{Name: name, Type: "RANGE", RangeElementType: &RangeElementType{Type: elem}}, true
	case "DOUBLE", "FLOAT", "FLOAT64":
		return ColumnMeta{Name: name, Type: "FLOAT64"}, true
	case "INT64", "STRING", "BYTES", "BOOL", "NUMERIC", "BIGNUMERIC", "DATE", "DATETIME",
		"TIME", "TIMESTAMP", "JSON", "GEOGRAPHY", "INTERVAL":
		return ColumnMeta{Name: name, Type: word}, true
	default:
		return ColumnMeta{}, false
	}
}

// parseStruct parses the fields of STRUCT<...>, named ("term STRING") or not
// ("ARRAY<INT64>").
func (p *docTypeParser) parseStruct(name string) (ColumnMeta, bool) {
	if !p.consume('<') {
		return ColumnMeta{}, false
	}

	col := ColumnMeta{Name: name, Type: "STRUCT"}
	for {
		save := p.pos
		fieldName := p.ident()

		field, ok := p.parseType(fieldName)
		if !ok {
			// The first word was a type, not a field name.
			p.pos = save
			field, ok = p.parseType("")
		}

		if !ok {
			return ColumnMeta{}, false
		}

		col.Fields = append(col.Fields, field)
		if p.consume('>') {
			return col, true
		}

		if !p.consume(',') {
			return ColumnMeta{}, false
		}
	}
}

func isDocRangeElement(t string) bool {
	return t == "DATE" || t == "DATETIME" || t == "TIMESTAMP"
}
