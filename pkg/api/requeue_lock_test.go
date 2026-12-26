package api_test

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func TestRequeueWakesWhoeverWaitsForItsLock(t *testing.T) {
	ts := newBoard(t)
	file := filepath.Join(t.TempDir(), "a.go")
	do(t, ts, "POST", "/api/tasks", map[string]any{"thread": "s", "title": "x"})
	do(t, ts, "POST", "/api/claim", map[string]any{"task_id": "s.T1", "agent": "stuck"})
	do(t, ts, "POST", "/api/locks", map[string]any{"path": file, "agent": "stuck", "task": "s.T1"})

	start, got := time.Now(), make(chan int, 1)
	go func() {
		code, _ := do(t, ts, "POST", "/api/locks", map[string]any{"path": file, "agent": "next", "wait": 20})
		got <- code
	}()
	time.Sleep(200 * time.Millisecond)
	do(t, ts, "POST", "/api/tasks/requeue", map[string]any{"task_id": "s.T1"})
	// Without a wake-up the waiter looks again only after five seconds.
	if code := <-got; code != http.StatusCreated || time.Since(start) > 3*time.Second {
		t.Fatalf("answered %d after %s", code, time.Since(start))
	}
}

func TestPatternLocksAreRefusedAsABadRequest(t *testing.T) {
	ts := newBoard(t)
	body := map[string]any{"path": filepath.Join(t.TempDir(), "*.go"), "agent": "a"}
	if code, _ := do(t, ts, "POST", "/api/locks", body); code != http.StatusBadRequest {
		t.Fatalf("got %d", code)
	}
}
