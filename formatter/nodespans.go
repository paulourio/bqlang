package formatter

import (
	"reflect"
	"sync"

	"github.com/goccy/go-googlesql"
)

// nodeSpans caches the byte range of each node of one parse tree. The
// printer asked for each node's range about three times while formatting,
// and every answer is a call into the WASM parser (GetLocationString)
// that encodes a request, decodes a reply and parses a location string.
//
// The cache is keyed by the node's address in WASM memory. go-googlesql
// returns a new Go wrapper from every call that yields a node and keeps the
// address in an unexported field, so nodeAddress reads that field by
// reflection, finding where it lies once per node type. An address names a
// node only while its tree lives: Format parses once and keeps that tree
// until it has printed, so one cache serves one Format, shared by its
// nested printers. Its entries are bounded by the tree's nodes. A nil
// *nodeSpans computes every range.
type nodeSpans struct {
	m map[uint64][2]int
}

func newNodeSpans() *nodeSpans {
	return &nodeSpans{m: make(map[uint64][2]int)}
}

// of returns n's byte range, as nodeByteRange does.
func (c *nodeSpans) of(n googlesql.ASTNode) (start, end int) {
	if c == nil || !nodeDefined(n) {
		return nodeByteRange(n)
	}

	addr, ok := nodeAddress(n)
	if !ok {
		return nodeByteRange(n)
	}

	if r, hit := c.m[addr]; hit {
		return r[0], r[1]
	}

	start, end = nodeByteRange(n)
	c.m[addr] = [2]int{start, end}

	return start, end
}

// addressPaths maps a node's reflect.Type to the field index path of its
// address, or to nil when the type has none.
var addressPaths sync.Map

// nodeAddress returns the WASM address of n's node, or false when n's type
// holds no address field, as after a go-googlesql change.
func nodeAddress(n googlesql.ASTNode) (uint64, bool) {
	v := reflect.ValueOf(n)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return 0, false
	}

	path, cached := addressPaths.Load(v.Type())
	if !cached {
		var index []int
		if f, ok := v.Type().Elem().FieldByName("ptr"); ok && f.Type.Kind() == reflect.Uint64 {
			index = f.Index
		}

		path, _ = addressPaths.LoadOrStore(v.Type(), index)
	}

	index, _ := path.([]int)
	if index == nil {
		return 0, false
	}

	f, err := v.Elem().FieldByIndexErr(index)
	if err != nil {
		return 0, false
	}

	return f.Uint(), true
}
