// Package extensions extracts SQL comments and Jinja2 template elements from
// GoogleSQL scripts while preserving exact byte offsets.
//
// Because the GoogleSQL parser discards whitespace and comments and does not
// recognize Jinja2 templates, this package scans input in a single pass via
// internal/syntax to collect top-level comments and balanced template spans.
package extensions
