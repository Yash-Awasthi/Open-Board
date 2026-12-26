package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRepo(t *testing.T) (dir string, git func(args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	for _, name := range []string{"GIT_DIR", "GIT_INDEX_FILE", "GIT_WORK_TREE", "OB_AGENT", "OB_ACTOR", "CLAUDE_CODE_SESSION_ID"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir = t.TempDir()
	t.Chdir(dir)
	git = func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	return dir, git
}

func write(t *testing.T, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGuardChecksStagedFiles(t *testing.T) {
	c := hookBoard(t)
	dir, git := gitRepo(t)
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1"})
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid()})
	must(t, c, "/api/agents", map[string]any{"name": "closed", "pid": deadPID, "host_pid": 79})
	for path, owner := range map[string]string{"mine.go": "me", "their dir": "other", "stale.go": "closed"} {
		must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, path), "agent": owner})
	}
	check := func(want bool, wantKnown bool) string {
		t.Helper()
		text, known := lockedStaged(c)
		if (text != "") != want || want && known != wantKnown {
			t.Fatalf("got %q, known %v", text, known)
		}
		return text
	}

	t.Setenv("CLAUDE_CODE_SESSION_ID", "s1")
	write(t, "mine.go")
	write(t, "stale.go")
	write(t, "their dir/ü.go")
	git("add", "mine.go", "stale.go")
	check(false, true)
	git("add", ".")
	if text := check(true, true); !strings.Contains(text, "their dir/ü.go") || !strings.Contains(text, "@other") || strings.Contains(text, "mine.go") {
		t.Fatalf("got %q", text)
	}

	// Someone the board does not know may be a person: warned, not stopped.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	check(true, false)
	t.Setenv("OB_AGENT", "other")
	if text := check(true, true); strings.Contains(text, "their dir") || !strings.Contains(text, "mine.go") {
		t.Fatalf("got %q", text)
	}

	c.base = "http://127.0.0.1:1"
	check(false, false)
}

func TestGuardSeesMovedAndDeletedFiles(t *testing.T) {
	c := hookBoard(t)
	dir, git := gitRepo(t)
	write(t, "a.go")
	git("add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "x")
	must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, "a.go"), "agent": "other"})
	git("mv", "a.go", "b.go")
	if text, _ := lockedStaged(c); !strings.Contains(text, "a.go") {
		t.Fatalf("got %q", text)
	}
}

func TestGuardInstall(t *testing.T) {
	_, git := gitRepo(t)
	hook := filepath.Join(".git", "hooks", "pre-commit")
	os.Remove(hook)
	g := global{server: "http://127.0.0.1:1", channel: "default"}

	for range 2 { // repeating it is harmless
		if err := installGuard(g, "/opt/it's/ob"); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(hook)
	if text := string(data); !strings.HasPrefix(text, "#!/bin/sh\n") || !strings.Contains(text, `'/opt/it'\''s/ob'`) {
		t.Fatalf("got %q", text)
	}
	// The program is gone: commits must still work.
	write(t, "a.go")
	git("add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "x")
	if err := removeGuard(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Fatalf("the hook is still there: %v", err)
	}

	mine := "#!/bin/sh\necho mine\n"
	if err := os.WriteFile(hook, []byte(mine), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installGuard(g, "/opt/ob"); err == nil || !strings.Contains(err.Error(), "guard || exit 1") {
		t.Fatalf("someone else's hook: %v", err)
	}
	if err := removeGuard(); err == nil {
		t.Fatal("someone else's hook must not be removed")
	}
	if data, _ := os.ReadFile(hook); string(data) != mine {
		t.Fatalf("the hook was changed: %q", data)
	}
	os.Remove(hook)
	git("config", "core.hooksPath", "shared")
	if err := installGuard(g, "/opt/ob"); err == nil {
		t.Fatal("a shared hook folder must be left alone")
	}
}

// The broker runs in another folder, so a relative path would name another file.
func TestCLILocksSendAbsolutePaths(t *testing.T) {
	var sent []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent = append(sent, body.Path+r.URL.Query().Get("path"))
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	t.Chdir(t.TempDir())
	here, _ := os.Getwd()
	g := global{server: ts.URL, channel: "default"}
	cmdLock(g, []string{"a.go", "--as", "me"})
	cmdUnlock(g, []string{"a.go", "--as", "me"})
	want := filepath.Join(here, "a.go")
	if len(sent) != 2 || sent[0] != want || sent[1] != want {
		t.Fatalf("sent %q, want %q twice", sent, want)
	}
}
