package sqlir

import (
	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/syntax"
)

// DebugChunkDepth exposes debugChunkDepth to the external test package.
const DebugChunkDepth = debugChunkDepth

// ExtractFlatASTChunkedLocked runs the depth-chunked DebugString extraction
// with an arbitrary chunk depth and no fallback. Callers must hold the WASM lock.
func ExtractFlatASTChunkedLocked(
	stmtSQL string,
	root googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	chunkDepth int32,
) (*FlatAST, error) {
	return extractChunked(stmtSQL, root, tokens, mask, chunkDepth, callerHoldsLock)
}

// ExtractFlatASTChunkedMaxDepthLocked runs depth-chunked extraction with a
// custom total-depth cap so tests can exercise FlatAST.Truncated deterministically.
func ExtractFlatASTChunkedMaxDepthLocked(
	stmtSQL string,
	root googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	chunkDepth int32,
	maxTotalDepth int,
) (*FlatAST, error) {
	return extractChunkedWithMaxDepth(stmtSQL, root, tokens, mask, chunkDepth, maxTotalDepth, callerHoldsLock)
}

// DebugStringDepthLocked returns root.DebugString(maxDepth). Callers must hold
// the WASM lock.
func DebugStringDepthLocked(root googlesql.ASTNode, maxDepth int32) (string, error) {
	return debugStringDepth(root, maxDepth)
}
