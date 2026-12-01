// Package buildinfo formats CLI version strings from ldflags or Go VCS build
// info so bqfmt, bqlint, and bqpls share one canonical implementation.
package buildinfo

import "runtime/debug"

// Version returns override when non-empty and not "dev", otherwise derives
// the version from runtime/debug.ReadBuildInfo.
func Version(override string) string {
	if override != "" && override != "dev" {
		return override
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}

	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	var (
		rev      string
		modified bool
	)

	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}

	if rev == "" {
		return "dev"
	}

	if len(rev) > 12 {
		rev = rev[:12]
	}

	if modified {
		return "dev+" + rev + "-dirty"
	}

	return "dev+" + rev
}
