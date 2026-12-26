package api_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

func TestLocksGoToWhoeverWaitedFirst(t *testing.T) {
	ts := newBoard(t)
	file := filepath.Join(t.TempDir(), "a.go")
	lock := func(agent string, wait int) (int, string) {
		code, out := do(t, ts, "POST", "/api/locks", map[string]any{"path": file, "agent": agent, "wait": wait})
		return code, fmt.Sprint(out["error"])
	}
	free := func(agent string) { do(t, ts, "DELETE", "/api/locks?all=1&agent="+agent, nil) }
	lock("holder", 0)
	order := make(chan string, 3)
	var freed sync.WaitGroup
	for _, name := range []string{"first", "second", "third"} {
		freed.Add(1)
		go func() {
			defer freed.Done()
			if code, msg := lock(name, 20); code != 201 {
				order <- name + " failed: " + msg
				return
			}
			order <- name
			free(name)
		}()
		time.Sleep(100 * time.Millisecond)
	}
	free("holder")
	for _, want := range []string{"first", "second", "third"} {
		if got := <-order; got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	freed.Wait()
	if code, msg := lock("late", 0); code != 201 {
		t.Errorf("an empty line holds nobody up: %d %s", code, msg)
	}
	if code, msg := lock("late", 0); code != 201 {
		t.Errorf("one's own lock again: %d %s", code, msg)
	}
}

func TestAWaitThatNeverEndsIsRefused(t *testing.T) {
	ts := newBoard(t)
	dir := t.TempDir()
	lock := func(agent, name string, wait int) (int, string) {
		code, out := do(t, ts, "POST", "/api/locks", map[string]any{"path": filepath.Join(dir, name), "agent": agent, "wait": wait})
		return code, fmt.Sprint(out["error"])
	}
	lock("amy", "a.go", 0)
	lock("bob", "b.go", 0)
	lock("cat", "c.go", 0)
	done := make(chan int, 2)
	go func() { code, _ := lock("amy", "b.go", 20); done <- code }()
	time.Sleep(100 * time.Millisecond)
	go func() { code, _ := lock("bob", "c.go", 20); done <- code }()
	time.Sleep(100 * time.Millisecond)

	start := time.Now()
	code, msg := lock("cat", "a.go", 20)
	if code != 409 || !strings.Contains(msg, "would never end") || !strings.Contains(msg, "amy") || time.Since(start) > 2*time.Second {
		t.Fatalf("a circle of three: %d %q after %s", code, msg, time.Since(start))
	}
	do(t, ts, "DELETE", "/api/locks?all=1&agent=cat", nil)
	if code := <-done; code != 201 {
		t.Errorf("bob waits on: %d", code)
	}
	do(t, ts, "DELETE", "/api/locks?all=1&agent=bob", nil)
	if code := <-done; code != 201 {
		t.Errorf("amy waits on: %d", code)
	}
}

func TestTheHolderHearsOfAWait(t *testing.T) {
	ts := newBoard(t)
	file := filepath.Join(t.TempDir(), "a.go")
	do(t, ts, "POST", "/api/locks", map[string]any{"path": file, "agent": "holder"})
	code, _ := do(t, ts, "POST", "/api/locks", map[string]any{"path": file, "agent": "next", "wait": 6})
	if _, out := do(t, ts, "GET", "/api/events?thread=chat", nil); code != 409 || strings.Count(fmt.Sprint(out), "@next is waiting for your lock on") != 1 {
		t.Errorf("%d %v", code, out)
	}
}

func TestTheSameFileInAnotherWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	main := filepath.Join(t.TempDir(), "shop")
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q", main)
	for _, name := range []string{"a.go", "b.go", "c.go", ".gitignore"} {
		if err := os.WriteFile(filepath.Join(main, name), []byte("*.log\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if locks.Twin(filepath.Join(main, "a.go")) != "" {
		t.Error("without a second worktree there is nothing to compare")
	}
	git("-C", main, "add", ".")
	git("-C", main, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "x")
	tree := main + "-fix"
	git("-C", main, "worktree", "add", "-q", tree)

	if a, b := locks.Twin(filepath.Join(main, "sub", "a.go")), locks.Twin(filepath.Join(tree, "sub", "a.go")); a == "" || a != b {
		t.Errorf("twins: %q %q", a, b)
	}
	ts := newBoard(t)
	do(t, ts, "POST", "/api/agents", map[string]any{"name": "amy", "pid": os.Getpid(), "session": "s1"})
	do(t, ts, "POST", "/api/agents", map[string]any{"name": "bob", "pid": os.Getppid(), "session": "s2"})
	touch := func(session, path string) string {
		_, out := do(t, ts, "POST", "/api/touch", map[string]any{"session": session, "paths": []string{path}})
		if out["locked"] != nil {
			t.Errorf("another worktree's lock must not stop anyone: %v", out)
		}
		return fmt.Sprint(out["also"])
	}
	touch("s1", filepath.Join(main, "a.go"))
	if got := touch("s2", filepath.Join(tree, "a.go")); !strings.Contains(got, "agent:amy") || !strings.Contains(got, "elsewhere:true") {
		t.Errorf("edited there: %s", got)
	}
	do(t, ts, "POST", "/api/locks", map[string]any{"path": filepath.Join(main, "b.go"), "agent": "amy"})
	if got := touch("s2", filepath.Join(tree, "b.go")); !strings.Contains(got, "locked:true") {
		t.Errorf("locked there: %s", got)
	}
	if got := touch("s2", filepath.Join(tree, "b.go")); strings.Contains(got, "amy") {
		t.Errorf("told twice: %s", got)
	}
	touch("s1", filepath.Join(main, "out.log"))
	if got := touch("s2", filepath.Join(tree, "out.log")); strings.Contains(got, "amy") {
		t.Errorf("an ignored file is never merged: %s", got)
	}
	touch("s1", filepath.Join(main, "c.go"))
	if got := touch("s2", filepath.Join(main, "c.go")); !strings.Contains(got, "amy") || strings.Contains(got, "elsewhere") {
		t.Errorf("the very same file: %s", got)
	}
}
