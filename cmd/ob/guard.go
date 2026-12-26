package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

const guardMark = "# Open-Board guard: refuses files another agent has locked."

// cmdGuard checks a commit against the board's locks. Git runs it as the
// pre-commit hook that "ob guard on" writes.
func cmdGuard(g global, args []string) int {
	switch {
	case len(args) == 0:
		c := newAPIClient(g)
		c.http = &http.Client{Timeout: 2 * time.Second}
		text, known := lockedStaged(c)
		if text == "" {
			return 0
		}
		if known {
			fmt.Fprintln(os.Stderr, text+"\nCommit only your own files, or ask them to release.")
			return 1
		}
		fmt.Fprintln(os.Stderr, "warning: "+text)
		return 0
	case len(args) == 1 && args[0] == "on":
		exe, err := os.Executable()
		if err == nil {
			err = installGuard(g, exe)
		}
		if err != nil {
			return fail(err)
		}
		fmt.Println("commits here now check the board's locks")
		return 0
	case len(args) == 1 && args[0] == "off":
		if err := removeGuard(); err != nil {
			return fail(err)
		}
		fmt.Println("guard removed")
		return 0
	}
	return misuse("usage: ob guard [on|off]")
}

// lockedStaged lists the staged files that others have locked, and whether the
// board knows who is committing. Without git or a broker there is nothing to say.
func lockedStaged(c *apiClient) (text string, known bool) {
	var out struct {
		Locks []db.FileLock `json:"locks"`
	}
	if c.do(http.MethodGet, "/api/locks", nil, &out) != nil || len(out.Locks) == 0 {
		return "", false
	}
	root, err := gitOutput("rev-parse", "--show-toplevel")
	if err != nil {
		return "", false
	}
	// Without rename detection a moved file shows under its old name too.
	staged, err := gitOutput("diff", "--cached", "--name-only", "--no-renames", "-z")
	if err != nil {
		return "", false
	}
	session := os.Getenv("CLAUDE_CODE_SESSION_ID")
	self, all, err := hookSelf(c, hookInput{SessionID: session}, 0)
	if err != nil {
		return "", false
	}
	me := envOr("OB_AGENT", os.Getenv("OB_ACTOR"))
	if self != nil {
		me = self.Name
	}
	others := slices.DeleteFunc(out.Locks, func(l db.FileLock) bool {
		return l.OwnerAgent == me || closedSession(all, l.OwnerAgent)
	})

	var lines []string
	for _, name := range strings.Split(strings.TrimRight(staged, "\x00"), "\x00") {
		_, key, err := locks.CanonicalPath(filepath.Join(root, filepath.FromSlash(name)))
		if name == "" || err != nil {
			continue
		}
		for _, l := range others {
			if locks.Covers(l.Key, key) || locks.Covers(realKey(l.FilePath), key) {
				lines = append(lines, name+" is locked by @"+l.OwnerAgent)
				break
			}
		}
	}
	if extra := len(lines) - 20; extra > 0 {
		lines = append(lines[:20], fmt.Sprintf("and %d more", extra))
	}
	return strings.Join(lines, "\n"), me != ""
}

// realKey is the key of a locked path with its links resolved: git reports real
// paths. The locked file itself may not exist.
func realKey(path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		dir, derr := filepath.EvalSymlinks(filepath.Dir(path))
		if derr != nil {
			return path
		}
		real = filepath.Join(dir, filepath.Base(path))
	}
	_, key, err := locks.CanonicalPath(real)
	if err != nil {
		return path
	}
	return key
}

func gitOutput(args ...string) (string, error) {
	out, err := exec.Command("git", args...).Output()
	return strings.TrimRight(string(out), "\r\n"), err
}

func guardHook() (string, error) {
	dir, err := gitOutput("rev-parse", "--git-path", "hooks")
	if err != nil {
		return "", errors.New("not in a git repository")
	}
	return filepath.Join(filepath.FromSlash(dir), "pre-commit"), nil
}

func isGuard(hook []byte) bool {
	text := string(hook)
	return strings.HasPrefix(text, "#!/bin/sh\n"+guardMark+"\n") && strings.Count(text, "\n") == 4
}

func installGuard(g global, exe string) error {
	path, err := guardHook()
	if err != nil {
		return err
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	ob := quote(filepath.ToSlash(exe))
	command := ob + " --server " + quote(g.server) + " --channel " + quote(g.channel) + " guard"

	old, err := os.ReadFile(path)
	if shared, _ := gitOutput("config", "core.hooksPath"); shared != "" || err == nil && !isGuard(old) {
		return fmt.Errorf("%s is not ours to write; add this line to it:\n%s || exit 1", path, command)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	script := "#!/bin/sh\n" + guardMark + "\n[ -x " + ob + " ] || exit 0\nexec " + command + "\n"
	return os.WriteFile(path, []byte(script), 0o755)
}

func removeGuard() error {
	path, err := guardHook()
	if err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !isGuard(old) {
		return fmt.Errorf("%s has other content; remove the Open-Board line by hand", path)
	}
	return os.Remove(path)
}
