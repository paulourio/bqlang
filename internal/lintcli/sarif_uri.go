package lintcli

import (
	"errors"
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

// SARIFBaseURINone is the -sarif-base-uri value that leaves
// run.originalUriBaseIds out, so a report names no local directory and its
// consumer resolves %SRCROOT% itself.
const SARIFBaseURINone = "none"

var errSARIFBaseURI = errors.New(
	"-sarif-base-uri must be \"none\", an absolute path, or an absolute URI without query or fragment, such as https://github.com/org/repo/blob/main/")

// ParseSARIFBaseURI validates a -sarif-base-uri value and returns it
// normalized: "" (use the working directory) and SARIFBaseURINone as given,
// an absolute path as a file URI, and an absolute URI as given. Paths and
// URIs gain a trailing slash, which a base URI needs (SARIF 2.1.0 section
// 3.14.14).
func ParseSARIFBaseURI(raw string) (string, error) {
	switch {
	case raw == "" || raw == SARIFBaseURINone:
		return raw, nil
	case filepath.IsAbs(raw):
		return withTrailingSlash(sarifArtifactURI(raw).URI), nil
	}

	if strings.ContainsAny(raw, "?# \t\r\n") {
		return "", errSARIFBaseURI
	}

	u, err := url.Parse(raw)
	// A one-letter scheme is a Windows drive written with forward slashes.
	if err != nil || len(u.Scheme) < 2 || u.Opaque != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", errSARIFBaseURI
	}

	if (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) && u.Host == "" {
		return "", errSARIFBaseURI
	}

	return withTrailingSlash(u.String()), nil
}

// sarifBaseURIs returns run.originalUriBaseIds mapping %SRCROOT% to base, a
// value ParseSARIFBaseURI returned, or to baseDir when base is empty. It
// returns nil for SARIFBaseURINone and when neither is known.
func sarifBaseURIs(baseDir, base string) map[string]sarifArtifactLocation {
	switch {
	case base == SARIFBaseURINone:
		return nil
	case base != "":
		return map[string]sarifArtifactLocation{sarifSrcRoot: {URI: base}}
	case baseDir == "" || !filepath.IsAbs(baseDir):
		return nil
	}

	loc := sarifArtifactURI(baseDir)
	loc.URI = withTrailingSlash(loc.URI)

	return map[string]sarifArtifactLocation{sarifSrcRoot: loc}
}

func withTrailingSlash(uri string) string {
	if strings.HasSuffix(uri, "/") {
		return uri
	}

	return uri + "/"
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
