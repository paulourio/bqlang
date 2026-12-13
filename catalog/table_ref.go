package catalog

import (
	"fmt"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// ParseTableRef parses a table reference as written in SQL or BigQuery error
// messages: "table", "dataset.table", "project.dataset.table",
// "project:dataset.table", "example.com:proj.dataset.table", or
// "example.com:proj:dataset.table", with or without backticks around the whole
// path or each segment. Empty segments and malformed paths return
// ErrInvalidTableRef.
func ParseTableRef(s string) (TableRef, error) {
	parts, ok := splitTableRefParts(s)
	if !ok || len(parts) == 0 || len(parts) > 3 {
		return TableRef{}, fmt.Errorf("%w: %q", ErrInvalidTableRef, s)
	}

	switch len(parts) {
	case 1:
		return TableRef{Table: parts[0]}, nil
	case 2:
		return TableRef{Dataset: parts[0], Table: parts[1]}, nil
	default:
		return TableRef{Project: parts[0], Dataset: parts[1], Table: parts[2]}, nil
	}
}

// TableRefFromPath resolves the name path of a table or model, split at
// dots inside backticks too, against the default project and dataset.
func TableRefFromPath(parts []string, defaultProject, defaultDataset string) TableRef {
	norm := normalizePathParts(parts)
	if ref := normalizeTableParts(norm, defaultProject, defaultDataset); ref.Table != "" {
		return ref
	}

	if ref, ok := infoSchemaTableRef(parts, defaultProject, defaultDataset); ok {
		return ref
	}

	return TableRef{}
}

func normalizeTableParts(parts []string, defaultProject, defaultDataset string) TableRef {
	if len(parts) == 1 {
		return TableRef{Project: defaultProject, Dataset: defaultDataset, Table: parts[0]}
	}
	if len(parts) == 2 {
		return TableRef{Project: defaultProject, Dataset: parts[0], Table: parts[1]}
	}
	if len(parts) == 3 {
		return TableRef{Project: parts[0], Dataset: parts[1], Table: parts[2]}
	}

	return TableRef{}
}

func normalizePathParts(path []string) []string {
	if len(path) == 0 {
		return nil
	}

	cleaned := make([]string, 0, len(path))
	for _, raw := range path {
		seg := strings.TrimSpace(raw)
		if len(seg) >= 2 && seg[0] == '`' && seg[len(seg)-1] == '`' {
			unescaped, ok := syntax.UnquoteBacktick(seg)
			if !ok {
				return nil
			}
			seg = unescaped
		}

		if strings.TrimSpace(seg) == "" {
			return nil
		}

		cleaned = append(cleaned, seg)
	}

	// A 2-segment path whose leading segment encodes `project.dataset`
	// (e.g., `my-proj.my-ds`.my_table or `example.com:my-proj.my-ds`.my_table)
	// splits into [project, dataset, table].
	if len(cleaned) == 2 {
		if proj, ds, ok := splitLeadingProjectDataset(cleaned[0]); ok {
			return []string{proj, ds, cleaned[1]}
		}
	}

	// Multi-element paths from GoogleSQL (e.g., `example.com:my-proj`.ds.tbl)
	// already carry distinct identifier segments; preserve dots inside each
	// segment instead of splitting them.
	if len(cleaned) > 1 {
		return cleaned
	}

	parts, ok := splitSingleRefSegment(cleaned[0])
	if !ok {
		return nil
	}

	return parts
}

// splitTableRefParts parses a raw SQL/error table reference string into 1-3
// validated non-empty segments ([table], [dataset, table], or
// [project, dataset, table]).
func splitTableRefParts(raw string) ([]string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}

	if !strings.ContainsRune(trimmed, '`') {
		return splitSingleRefSegment(trimmed)
	}

	segs, ok := splitBacktickDotted(trimmed)
	if !ok || len(segs) == 0 {
		return nil, false
	}

	switch len(segs) {
	case 1:
		return splitSingleRefSegment(segs[0])
	case 2:
		if proj, ds, splitOK := splitLeadingProjectDataset(segs[0]); splitOK {
			return []string{proj, ds, segs[1]}, true
		}

		if strings.ContainsAny(segs[0], ".:") || strings.ContainsAny(segs[1], ".:") {
			return nil, false
		}

		return segs, true
	case 3:
		return segs, true
	default:
		// Rejoin domain-scoped project prefixes split on unquoted dots before
		// backticked dataset/table segments, e.g. example.com:proj.`ds`.`tbl`.
		prefix := strings.Join(segs[:len(segs)-2], ".")
		if isValidDomainProject(prefix) {
			return []string{prefix, segs[len(segs)-2], segs[len(segs)-1]}, true
		}

		return nil, false
	}
}

// splitBacktickDotted splits s on dots outside backtick-quoted segments,
// unwraps matching outer backticks on each segment, and rejects empty segments
// or unbalanced backticks.
func splitBacktickDotted(s string) ([]string, bool) {
	var (
		parts      []string
		inBacktick bool
		start      int
	)

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if inBacktick && i+1 < len(s) {
				i++
			}
		case '`':
			inBacktick = !inBacktick
		case '.':
			if !inBacktick {
				seg, ok := unwrapTableSegment(s[start:i])
				if !ok {
					return nil, false
				}

				parts = append(parts, seg)
				start = i + 1
			}
		}
	}

	if inBacktick {
		return nil, false
	}

	seg, ok := unwrapTableSegment(s[start:])
	if !ok {
		return nil, false
	}

	parts = append(parts, seg)

	return parts, true
}

func unwrapTableSegment(raw string) (string, bool) {
	seg := strings.TrimSpace(raw)
	if seg == "" {
		return "", false
	}

	if strings.HasPrefix(seg, "`") || strings.HasSuffix(seg, "`") {
		if len(seg) < 2 || seg[0] != '`' || seg[len(seg)-1] != '`' {
			return "", false
		}

		unescaped, ok := syntax.UnquoteBacktick(seg)
		if !ok {
			return "", false
		}

		seg = unescaped
	}

	if strings.TrimSpace(seg) == "" {
		return "", false
	}

	return seg, true
}

// splitSingleRefSegment splits a single unquoted table reference string into
// 1-3 validated segments, handling standard dot syntax, legacy colon syntax
// (project:dataset.table), and domain-scoped projects
// (example.com:proj.dataset.table and example.com:proj:dataset.table).
func splitSingleRefSegment(seg string) ([]string, bool) {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return nil, false
	}

	switch strings.Count(seg, ":") {
	case 0:
		parts, ok := splitStrictDotSegments(seg)
		if !ok || len(parts) == 0 || len(parts) > 3 {
			return nil, false
		}

		return parts, true
	case 1:
		return splitSingleColonRef(seg)
	case 2:
		return splitDoubleColonRef(seg)
	default:
		return nil, false
	}
}

func splitSingleColonRef(seg string) ([]string, bool) {
	before, after, _ := strings.Cut(seg, ":")
	before = strings.TrimSpace(before)
	after = strings.TrimSpace(after)
	afterParts, ok := splitStrictDotSegments(after)
	if !ok {
		return nil, false
	}

	switch len(afterParts) {
	case 3:
		// Domain-scoped project with dot separator: example.com:proj.ds.tbl
		proj := before + ":" + afterParts[0]
		if !isValidDomainProject(proj) {
			return nil, false
		}

		return []string{proj, afterParts[1], afterParts[2]}, true
	case 2:
		// Legacy project:dataset.table separator (non-domain project).
		if before == "" || strings.ContainsAny(before, ".:") {
			return nil, false
		}

		return []string{before, afterParts[0], afterParts[1]}, true
	default:
		return nil, false
	}
}

func splitDoubleColonRef(seg string) ([]string, bool) {
	// Domain-scoped project with legacy colon separator: example.com:proj:ds.tbl
	lastColon := strings.LastIndexByte(seg, ':')
	proj := strings.TrimSpace(seg[:lastColon])
	rest := strings.TrimSpace(seg[lastColon+1:])
	if !isValidDomainProject(proj) {
		return nil, false
	}

	restParts, ok := splitStrictDotSegments(rest)
	if !ok || len(restParts) != 2 {
		return nil, false
	}

	return []string{proj, restParts[0], restParts[1]}, true
}

func splitLeadingProjectDataset(seg string) (proj, ds string, ok bool) {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return "", "", false
	}

	switch strings.Count(seg, ":") {
	case 2:
		lastColon := strings.LastIndexByte(seg, ':')
		p := strings.TrimSpace(seg[:lastColon])
		d := strings.TrimSpace(seg[lastColon+1:])
		if !isValidDomainProject(p) || d == "" || strings.ContainsAny(d, ".:") {
			return "", "", false
		}

		return p, d, true
	case 1:
		before, after, _ := strings.Cut(seg, ":")
		before = strings.TrimSpace(before)
		after = strings.TrimSpace(after)
		if strings.Contains(after, ".") {
			afterParts, valid := splitStrictDotSegments(after)
			if !valid || len(afterParts) != 2 {
				return "", "", false
			}

			p := before + ":" + afterParts[0]
			if !isValidDomainProject(p) {
				return "", "", false
			}

			return p, afterParts[1], true
		}

		if before == "" || after == "" || strings.ContainsAny(before, ".:") {
			return "", "", false
		}

		return before, after, true
	case 0:
		parts, valid := splitStrictDotSegments(seg)
		if !valid || len(parts) != 2 {
			return "", "", false
		}

		return parts[0], parts[1], true
	default:
		return "", "", false
	}
}

func splitStrictDotSegments(s string) ([]string, bool) {
	if s == "" {
		return nil, false
	}

	raw := strings.Split(s, ".")
	parts := make([]string, 0, len(raw))
	for _, seg := range raw {
		trimmed := strings.TrimSpace(seg)
		if trimmed == "" {
			return nil, false
		}

		parts = append(parts, trimmed)
	}

	return parts, true
}

func isValidDomainProject(proj string) bool {
	domain, id, ok := strings.Cut(proj, ":")
	if !ok || strings.ContainsAny(id, ".:") || strings.TrimSpace(id) == "" {
		return false
	}

	parts, valid := splitStrictDotSegments(domain)

	return valid && len(parts) > 0
}
