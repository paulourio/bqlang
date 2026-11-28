package lintcli

import (
	"net/url"
	"path/filepath"
	"strings"
)

// sarifSrcRoot is the uriBaseId of relative SARIF artifact locations: the
// directory display paths are relative to (SARIF 2.1.0 section 3.4.4).
const sarifSrcRoot = "%SRCROOT%"

// sarifArtifactURI converts a display path into a SARIF artifactLocation:
// an RFC 3986 relative reference with uriBaseId %SRCROOT% for relative paths,
// and a file URI for absolute ones (SARIF 2.1.0 section 3.4.3). Each path
// segment is percent-encoded, so spaces, '#', '?', '%', and ':' never change
// how a consumer splits the reference.
func sarifArtifactURI(displayPath string) sarifArtifactLocation {
	slashed := filepath.ToSlash(displayPath)
	if !filepath.IsAbs(displayPath) {
		return sarifArtifactLocation{URI: encodePathSegments(slashed, false), URIBaseID: sarifSrcRoot}
	}

	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed // Windows drive path: C:/x -> /C:/x
	}

	return sarifArtifactLocation{URI: "file://" + encodePathSegments(slashed, true)}
}

// sarifBaseURIs returns run.originalUriBaseIds mapping %SRCROOT% to baseDir,
// or nil when baseDir is unknown.
func sarifBaseURIs(baseDir string) map[string]sarifArtifactLocation {
	if baseDir == "" || !filepath.IsAbs(baseDir) {
		return nil
	}

	loc := sarifArtifactURI(baseDir)
	if !strings.HasSuffix(loc.URI, "/") {
		loc.URI += "/" // a base URI must end with a slash (section 3.14.14)
	}

	return map[string]sarifArtifactLocation{sarifSrcRoot: loc}
}

// encodePathSegments percent-encodes each '/'-separated segment of p. A ':'
// is always encoded, because in a relative reference it would make the first
// segment parse as a scheme; only a leading Windows drive ("/C:") of an
// absolute path keeps it.
func encodePathSegments(p string, absolute bool) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		if absolute && i == 1 && isDriveLetter(seg) {
			continue
		}

		segs[i] = strings.ReplaceAll(url.PathEscape(seg), ":", "%3A")
	}

	return strings.Join(segs, "/")
}

func isDriveLetter(seg string) bool {
	return len(seg) == 2 && seg[1] == ':' &&
		(('a' <= seg[0] && seg[0] <= 'z') || ('A' <= seg[0] && seg[0] <= 'Z'))
}
