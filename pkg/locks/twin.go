package locks

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Twin returns a key that a file shares with its versions in the other worktrees
// of its repository. It is empty outside a repository and in one without linked
// worktrees. It starts no git: sessions wait for it before every edit.
func Twin(path string) string {
	if IsName(path) {
		return ""
	}
	path = filepath.Clean(path)
	for root := filepath.Dir(path); ; root = filepath.Dir(root) {
		git := filepath.Join(root, ".git")
		if info, err := os.Stat(git); err == nil {
			if !info.IsDir() {
				if git = commonDir(root, git); git == "" {
					return ""
				}
			}
			if linked, err := os.ReadDir(filepath.Join(git, "worktrees")); err != nil || len(linked) == 0 {
				return ""
			}
			// The path in a .git file is a real one; the way here may lead over links.
			if real, err := filepath.EvalSymlinks(git); err == nil {
				git = real
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return ""
			}
			_, key, err := CanonicalPath(filepath.Join(git, "worktrees", rel))
			if err != nil {
				return ""
			}
			return key
		}
		if root == filepath.Dir(root) {
			return ""
		}
	}
}

// commonDir reads which repository the .git file of a linked worktree belongs to.
func commonDir(root, file string) string {
	data, err := os.ReadFile(file)
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if err != nil || !ok {
		return ""
	}
	if dir = filepath.FromSlash(dir); !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	if data, err = os.ReadFile(filepath.Join(dir, "commondir")); err != nil {
		return "" // a submodule
	}
	common := filepath.FromSlash(strings.TrimSpace(string(data)))
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	return filepath.Clean(common)
}

// Ignored reports a file that git ignores. Worktrees never merge those.
func Ignored(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "git", "-C", filepath.Dir(path), "check-ignore", "-q", "--", path).Run() == nil
}
