package syntax

import (
	"regexp"
	"strconv"
	"strings"
)

var googleSQLErrLocRe = regexp.MustCompile(`\[at (\d+):(\d+)\]`)

// HasGoogleSQLErrorLocation reports whether err carries a GoogleSQL `[at line:col]` tag.
func HasGoogleSQLErrorLocation(err error) bool {
	return err != nil && googleSQLErrLocRe.MatchString(err.Error())
}

// ParseGoogleSQLError extracts a 1-based (line, col) location and single-line
// summary message from a GoogleSQL parser or analyzer error.
func ParseGoogleSQLError(err error) (line, col int, msg string) {
	if err == nil {
		return 0, 0, ""
	}

	raw := strings.TrimSpace(err.Error())
	if m := googleSQLErrLocRe.FindStringSubmatchIndex(raw); len(m) >= 6 {
		line, _ = strconv.Atoi(raw[m[2]:m[3]])
		col, _ = strconv.Atoi(raw[m[4]:m[5]])
	}

	firstLine, _, _ := strings.Cut(raw, "\n")

	return line, col, strings.TrimSpace(firstLine)
}
