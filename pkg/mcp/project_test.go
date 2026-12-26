package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRepoName(t *testing.T) {
	for remote, want := range map[string]string{
		"git@github.com:Me/Api.git":            "me/api",
		"https://user:pw@gitlab.com/a/b/c.git": "a/b/c",
		"ssh://git@host:2222/me/api":           "me/api",
		"github-work:me/api.git":               "me/api",
		`C:\repos\api.git`:                     "",
		"/srv/git/api.git":                     "",
		"":                                     "",
	} {
		if got := repoName(remote); got != want {
			t.Errorf("%q: got %q, want %q", remote, got, want)
		}
	}
}

func TestProjectIsTheSameInEveryFolderOfARepository(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Shop")
	sub := filepath.Join(root, "src")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	git("init", "-q")
	if got := Project(sub); got != "shop" {
		t.Errorf("without a remote: %q", got)
	}
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	tree := filepath.Join(filepath.Dir(root), "other")
	git("worktree", "add", "-q", tree)
	if got := Project(tree); got != "shop" {
		t.Errorf("in a worktree: %q", got)
	}
	git("remote", "add", "origin", "git@github.com:me/shop.git")
	if got := Project(sub); got != "me/shop" {
		t.Errorf("with a remote: %q", got)
	}
	if got := Project(filepath.Join(root, "missing")); got != "" {
		t.Errorf("no such folder: %q", got)
	}
}
