package lintcli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// gitlabFingerprints returns one stable fingerprint per finding for the
// GitLab code quality report. A fingerprint hashes the path, the rule code,
// and the trimmed text of the finding's source line, plus the occurrence
// index among findings sharing those three, so inserting or deleting
// unrelated lines does not change it and GitLab keeps tracking the same
// issue across commits. Without source text the message stands in for the
// line content.
func gitlabFingerprints(findings []Finding, sources map[string]string) []string {
	lineIdxCache := make(map[string]*syntax.LineIndex)
	occ := make(map[string]int, len(findings))
	out := make([]string, len(findings))

	for i, f := range findings {
		content, ok := sourceLine(lineIdxCache, sources, f.File, f.Line)
		if !ok {
			content = "\x01" + f.Message
		}

		key := fmt.Sprintf("%s\x00%s\x00%s", filepath.ToSlash(f.File), f.Code, strings.TrimSpace(content))
		idx := occ[key]
		occ[key] = idx + 1

		sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d", key, idx))
		out[i] = hex.EncodeToString(sum[:])
	}

	return out
}

func sourceLine(cache map[string]*syntax.LineIndex, sources map[string]string, file string, line int) (string, bool) {
	if line < 1 {
		return "", false
	}

	li, ok := cache[file]
	if !ok {
		src, hasSrc := sources[file]
		if !hasSrc {
			return "", false
		}

		li = syntax.NewLineIndex(src)
		cache[file] = li
	}

	line0 := line - 1
	if line0 >= li.LineCount() {
		return "", false
	}

	src := sources[file]

	return src[li.LineStart(line0):li.LineEnd(line0)], true
}
