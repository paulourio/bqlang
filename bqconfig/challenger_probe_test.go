package bqconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChallenger_P230_ExtendsSiblingPreservesParentRelativeGlobs(t *testing.T) {
	root := t.TempDir()
	teamA := filepath.Join(root, "team-a")
	teamB := filepath.Join(root, "team-b")
	for _, d := range []string{teamA, teamB} {
		if err := os.MkdirAll(filepath.Join(d, ".bqlang"), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	parentCfg := strings.Join([]string{
		"[lint]",
		`exclude = ["legacy/*.sql", "../common/*.sql"]`,
		"[lint.per_file_ignores]",
		`"models/*.sql" = ["AL01"]`,
		`"../common/*.sql" = ["CP01"]`,
	}, "\n")
	if err := os.WriteFile(FolderConfigPath(teamA), []byte(parentCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	siblingCfg := "extends = \"../team-a/.bqlang/config.toml\"\n"
	if err := os.WriteFile(FolderConfigPath(teamB), []byte(siblingCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	loader, err := NewLoader("", WithHome(root), WithUserConfig(""))
	if err != nil {
		t.Fatal(err)
	}

	sibLoaded, err := loader.ConfigFor(filepath.Join(teamB, "q.sql"), false)
	if err != nil {
		t.Fatal(err)
	}

	if sibLoaded.Lint == nil {
		t.Fatal("sibLoaded.Lint is nil")
	}

	if MatchPerFileIgnore(sibLoaded.Lint.PerFileIgnores, "models/x.sql", "AL01") {
		t.Errorf("sibling config leaked parent models/*.sql onto team-b/models/x.sql: %+v", sibLoaded.Lint.PerFileIgnores)
	}

	if !MatchPerFileIgnore(sibLoaded.Lint.PerFileIgnores, "../team-a/models/x.sql", "AL01") {
		t.Errorf("sibling config failed to rebase parent models/*.sql to ../team-a/models/*.sql: %+v", sibLoaded.Lint.PerFileIgnores)
	}

	if !MatchPerFileIgnore(sibLoaded.Lint.PerFileIgnores, "../common/x.sql", "CP01") {
		t.Errorf("sibling config dropped parent ../common/*.sql glob: %+v", sibLoaded.Lint.PerFileIgnores)
	}
}
