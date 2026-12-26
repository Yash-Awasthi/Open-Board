package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/api"
)

func hookBoard(t *testing.T) *apiClient {
	t.Helper()
	store, err := api.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(api.NewServer(store, "default").Handler(nil))
	t.Cleanup(func() { ts.Close(); store.Close() })
	return newAPIClient(global{server: ts.URL, channel: "default"})
}

func must(t *testing.T, c *apiClient, path string, body map[string]any) {
	t.Helper()
	if err := c.do("POST", path, body, nil); err != nil {
		t.Fatal(err)
	}
}

const deadPID = 2147483646

func TestHookRefusesEditsToLockedFiles(t *testing.T) {
	c := hookBoard(t)
	dir := t.TempDir()
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1", "host_pid": 77})
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid(), "host_pid": 78})
	must(t, c, "/api/agents", map[string]any{"name": "closed", "pid": deadPID, "host_pid": 79})
	for file, owner := range map[string]string{"mine.go": "me", "theirs.go": "other", "stale.go": "closed"} {
		must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, file), "agent": owner})
	}

	for _, tc := range []struct {
		file, session string
		host          int
		refused       bool
	}{
		{"theirs.go", "s1", 0, true},
		{"theirs.go", "after-clear", 77, true}, // found by its parent process
		{"theirs.go", "unknown", 0, false},     // not on the board
		{"mine.go", "s1", 0, false},
		{"stale.go", "s1", 0, false},
		{"free.go", "s1", 0, false},
	} {
		in := hookInput{SessionID: tc.session, CWD: dir}
		in.ToolInput.FilePath = tc.file
		got := lockedByOther(c, in, tc.host)
		if (got != "") != tc.refused || tc.refused && !strings.Contains(got, "@other") {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

func TestHookRemindsAfterCompaction(t *testing.T) {
	c := hookBoard(t)
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1"})
	in := hookInput{SessionID: "s1"}
	if got := holdings(c, in, 0); got != "" {
		t.Fatalf("nothing is held: %q", got)
	}
	must(t, c, "/api/tasks", map[string]any{"thread": "s", "title": "peer words"})
	must(t, c, "/api/tasks", map[string]any{"thread": "s", "title": "free"})
	must(t, c, "/api/claim", map[string]any{"task_id": "s.T1", "agent": "me"})
	file := filepath.Join(t.TempDir(), "a.go")
	must(t, c, "/api/locks", map[string]any{"path": file, "agent": "me"})
	want := "Open-Board: you are @me. Your open tasks: s.T1. Your locks: " + file + "."
	if got := holdings(c, in, 0); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestHookWakesOnMailWithoutItsText(t *testing.T) {
	c := hookBoard(t)
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1"})
	got := make(chan string, 1)
	go func() { got <- waitForMail(c, hookInput{SessionID: "s1"}, 0) }()
	time.Sleep(100 * time.Millisecond)
	must(t, c, "/api/post", map[string]any{"actor": "other", "thread": "chat", "content": "@me secret words"})
	select {
	case text := <-got:
		if !strings.Contains(text, "1 in chat") || strings.Contains(text, "secret") {
			t.Fatalf("got %q", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the hook did not wake")
	}
	if text := waitForMail(c, hookInput{SessionID: "nobody"}, 0); text != "" {
		t.Fatalf("a session that is not on the board: %q", text)
	}
}
