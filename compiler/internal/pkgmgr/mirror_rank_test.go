package pkgmgr

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRankGitSourcesLocalRepos(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "a.git")
	b := filepath.Join(dir, "b.git")
	for _, repo := range []string{a, b} {
		if out, err := exec.Command("git", "init", "--bare", repo).CombinedOutput(); err != nil {
			t.Fatalf("git init --bare: %v (%s)", err, out)
		}
	}
	ranks, err := RankGitSources([]string{a, b})
	if err != nil {
		t.Fatalf("rank: %v", err)
	}
	if len(ranks) != 2 {
		t.Fatalf("want 2 ranks, got %d", len(ranks))
	}
	for _, r := range ranks {
		if r.Err != nil {
			t.Fatalf("local repo must be reachable: %v", r.Err)
		}
	}

	missing := filepath.Join(dir, "missing.git")
	ranks, err = RankGitSources([]string{missing})
	if err == nil {
		t.Fatal("missing repo must report an error")
	}
	if len(ranks) != 1 || ranks[0].Err == nil {
		t.Fatalf("missing repo rank = %+v", ranks)
	}
}
