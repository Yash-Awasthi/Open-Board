package mcp_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/mcp"
)

// fails returns the text of a call that must be a tool error.
func fails(a *agent, tool string, args map[string]any) string {
	a.t.Helper()
	result := a.rpc("tools/call", map[string]any{"name": tool, "arguments": args})["result"].(map[string]any)
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if result["isError"] != true {
		a.t.Fatalf("%s %v should fail, got %q", tool, args, text)
	}
	return text
}

func TestTaskLifecycle(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	task := func(a *agent, args map[string]any) string { return say(a, "board_task", args) }

	if got := task(alpha, map[string]any{"op": "add", "room": "s1", "title": "parse"}); got != "s1.T1 queued: parse" {
		t.Fatalf("add: %q", got)
	}
	task(alpha, map[string]any{"op": "add", "room": "s1", "title": "print", "after": "s1.T1"})

	if got := task(beta, map[string]any{"op": "claim", "room": "s1"}); !strings.HasPrefix(got, "s1.T1 claimed @beta") {
		t.Fatalf("claim without id should take the oldest free task: %q", got)
	}
	if got := fails(alpha, "board_task", map[string]any{"op": "claim", "room": "s1"}); !strings.Contains(got, "no free task; 1 queued but waiting") {
		t.Fatalf("the other task is blocked: %q", got)
	}
	if got := fails(alpha, "board_task", map[string]any{"op": "working", "id": "s1.T1"}); !strings.Contains(got, "not held by you") {
		t.Fatalf("working on another's task: %q", got)
	}
	if got := task(beta, map[string]any{"op": "working", "id": "s1.T1", "note": "halfway"}); got != "s1.T1 working" {
		t.Fatalf("working: %q", got)
	}
	if got := task(beta, map[string]any{"op": "done", "id": "s1.T1"}); !strings.HasPrefix(got, "s1.T1 done") || !strings.HasSuffix(got, "unblocked: s1.T2") {
		t.Fatalf("done: %q", got)
	}
	if got := task(alpha, map[string]any{"op": "claim"}); !strings.HasPrefix(got, "s1.T2 claimed @alpha") {
		t.Fatalf("a finished dependency frees the next task: %q", got)
	}
	if got := task(alpha, map[string]any{"op": "fail", "id": "s1.T2", "note": "no printer"}); got != "s1.T2 failed" {
		t.Fatalf("fail: %q", got)
	}
	if got := say(beta, "board_status", map[string]any{}); !strings.Contains(got, "2 closed tasks") || strings.Contains(got, "print") {
		t.Fatalf("closed tasks should be a count: %q", got)
	}
	if got := say(beta, "board_status", map[string]any{"state": "failed"}); !strings.Contains(got, "s1.T2 failed @alpha: print") {
		t.Fatalf("state should list them: %q", got)
	}
	fails(alpha, "board_task", map[string]any{"op": "done"})
	fails(alpha, "board_task", map[string]any{"op": "dance", "id": "s1.T1"})
}

func TestLocks(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	a, b := filepath.Join(t.TempDir(), "a.go"), filepath.Join(t.TempDir(), "b.go")

	say(alpha, "board_lock", map[string]any{"paths": a}) // a bare string is one path
	if got := say(alpha, "board_lock", map[string]any{"paths": []string{a}}); got != "locked "+a {
		t.Fatalf("locking your own file again is fine: %q", got)
	}
	got := fails(beta, "board_lock", map[string]any{"paths": []string{a, b}})
	if !strings.Contains(got, "locked "+b) || !strings.Contains(got, "not "+a+": path is locked by alpha") {
		t.Fatalf("a partial lock should say which is which: %q", got)
	}
	fails(beta, "board_lock", map[string]any{"paths": []string{a}, "release": true})
	if got := say(beta, "board_lock", map[string]any{"paths": []string{b}, "release": true}); got != "released "+b {
		t.Fatalf("release: %q", got)
	}
	fails(alpha, "board_lock", map[string]any{})
}

// The broker runs in its own folder, so it must be sent absolute paths.
func TestRelativeLockPathsUseTheClientsFolder(t *testing.T) {
	ts := realBroker(t)
	t.Chdir(t.TempDir())
	here, _ := os.Getwd()
	c := mcp.NewClient(ts.URL, "default")
	c.Agent, c.PID = "alpha", os.Getpid()
	var out strings.Builder
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"board_lock","arguments":{"paths":["x.go"]}}}` + "\n")
	if err := mcp.Serve(context.Background(), in, &out, c); err != nil {
		t.Fatal(err)
	}
	t.Chdir(os.TempDir())
	beta := startAgent(t, ts.URL, "beta")
	if got := fails(beta, "board_lock", map[string]any{"paths": []string{filepath.Join(here, "x.go")}}); !strings.Contains(got, "alpha") {
		t.Fatalf("%q; lock reply %s", got, out.String())
	}
}

func TestFolderLocks(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	dir := t.TempDir()
	inside, beside := filepath.Join(dir, "a.go"), dir+"-other"

	say(alpha, "board_lock", map[string]any{"paths": []string{dir}})
	if got := fails(beta, "board_lock", map[string]any{"paths": []string{inside}}); !strings.Contains(got, "who holds "+dir) {
		t.Fatalf("a folder lock should cover its files: %q", got)
	}
	say(beta, "board_lock", map[string]any{"paths": []string{beside}})
	say(alpha, "board_lock", map[string]any{"paths": []string{inside}})
	say(alpha, "board_lock", map[string]any{"paths": []string{dir}, "release": true})
	if got := fails(beta, "board_lock", map[string]any{"paths": []string{dir}}); !strings.Contains(got, "who holds "+inside) {
		t.Fatalf("a held file should block its folder: %q", got)
	}
}

func TestLockWaitsForRelease(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	file := filepath.Join(t.TempDir(), "a.go")
	say(alpha, "board_lock", map[string]any{"paths": file})
	fails(beta, "board_lock", map[string]any{"paths": file, "wait": 1})

	start := time.Now()
	beta.send("tools/call", map[string]any{"name": "board_lock", "arguments": map[string]any{"paths": file, "wait": 60}})
	time.Sleep(200 * time.Millisecond)
	say(alpha, "board_lock", map[string]any{"paths": file, "release": true})
	if got := toolText(t, beta.read()); got != "locked "+file || time.Since(start) > 3*time.Second {
		t.Fatalf("after %s: %q", time.Since(start), got)
	}
}

func TestAClosedSessionsLockIsTakenOver(t *testing.T) {
	ts := realBroker(t)
	file := filepath.Join(t.TempDir(), "a.go")
	post := func(path, body string) {
		t.Helper()
		resp, err := http.Post(ts.URL+path, "application/json", strings.NewReader(body))
		if err != nil || resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s: %v %v", path, resp, err)
		}
		resp.Body.Close()
	}
	hold := func(name string) { post("/api/locks", fmt.Sprintf(`{"path":%q,"agent":%q}`, file, name)) }
	beta := startAgent(t, ts.URL, "beta")

	// Without a host process the holder may be a person at a terminal.
	post("/api/agents", `{"name":"cli","pid":2147483646}`)
	hold("cli")
	fails(beta, "board_lock", map[string]any{"paths": file})
	post("/api/agents", `{"name":"cli","pid":2147483646,"host_pid":5}`)
	say(beta, "board_lock", map[string]any{"paths": file})

	if got := say(startAgent(t, ts.URL, "cli"), "chat_read", map[string]any{}); !strings.Contains(got, "passed to @beta") {
		t.Fatalf("the old holder should be told: %q", got)
	}
}

func TestSendingToSomeoneWhoIsAway(t *testing.T) {
	ts := realBroker(t)
	alpha := startAgent(t, ts.URL, "alpha")
	startAgent(t, ts.URL, "beta")
	start := time.Now()
	got := say(alpha, "chat_send", map[string]any{"to": "ghost", "message": "hello?", "wait": 30})
	if !strings.Contains(got, "nobody called @ghost has joined; here: @beta") || time.Since(start) > 3*time.Second {
		t.Fatalf("after %s: %q", time.Since(start), got)
	}
	if got := say(alpha, "chat_send", map[string]any{"to": "beta,human,all", "message": "ask @nobody"}); strings.Contains(got, "@nobody") {
		t.Fatalf("only recipients who are away should be named: %q", got)
	}
}

func TestSearchAndWaitingAgents(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	say(alpha, "chat_send", map[string]any{"room": "s1", "message": "the parser is flaky"})
	if got := say(beta, "chat_read", map[string]any{"search": "flaky"}); !strings.Contains(got, "@alpha in s1] the parser is flaky") {
		t.Fatalf("search: %q", got)
	}
	if got := say(beta, "chat_read", map[string]any{"search": "zebra"}); got != "nothing found" {
		t.Fatalf("empty search: %q", got)
	}

	alpha.send("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"wait": 3}})
	time.Sleep(200 * time.Millisecond)
	if got := say(beta, "board_status", map[string]any{}); !strings.Contains(got, "@alpha waiting for a message") {
		t.Fatalf("status: %q", got)
	}
	if got := say(beta, "chat_read", map[string]any{"wait": 1}); !strings.Contains(got, "also waiting: @alpha") {
		t.Fatalf("both waiting: %q", got)
	}
	toolText(t, alpha.read())
	if got := say(beta, "board_status", map[string]any{}); strings.Contains(got, "waiting") {
		t.Fatalf("the mark should clear: %q", got)
	}
}

func TestDoneWakesAWaitingAgent(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	say(alpha, "board_task", map[string]any{"op": "add", "title": "parse"})
	say(alpha, "board_task", map[string]any{"op": "claim"})
	beta.send("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"wait": 60}})
	say(alpha, "board_task", map[string]any{"op": "done", "id": "chat.T1", "note": "for @beta"})
	if got := toolText(t, beta.read()); !strings.Contains(got, "for @beta") {
		t.Fatalf("got %q", got)
	}
}

func TestSendToRoomAndSliceSeveral(t *testing.T) {
	ts := realBroker(t)
	alpha := startAgent(t, ts.URL, "alpha")
	if got := say(alpha, "chat_send", map[string]any{"message": "working: tidying"}); !strings.HasPrefix(got, "sent #1") {
		t.Fatalf("room post: %q", got)
	}
	fails(alpha, "chat_send", map[string]any{"message": "hello", "wait": 5})
	fails(alpha, "chat_send", map[string]any{"to": "beta"})

	file := filepath.Join(t.TempDir(), "s.go")
	if err := os.WriteFile(file, []byte("package s\n\nfunc A() {\n}\n\nfunc B() {\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := say(alpha, "board_slice", map[string]any{"path": file, "target": "A, 6-7"})
	if !strings.Contains(got, "func A") || !strings.Contains(got, "func B") || strings.Contains(got, "package") {
		t.Fatalf("slices: %q", got)
	}
}

func TestResumedSessionKeepsItsName(t *testing.T) {
	ts := realBroker(t)
	register := func(name, session string, pid string) {
		t.Helper()
		resp, err := http.Post(ts.URL+"/api/agents", "application/json",
			strings.NewReader(`{"name":"`+name+`","pid":`+pid+`,"session":"`+session+`"}`))
		if err != nil || resp.StatusCode != http.StatusCreated {
			t.Fatalf("register: %v", err)
		}
		resp.Body.Close()
	}
	const deadPID = "2147483646"
	register("claude-code", "one", deadPID)
	register("claude-code-2", "two", deadPID)

	for client, want := range map[string]string{"claude-code": "claude-code-2", "codex": "claude-code"} {
		t.Setenv("CLAUDE_CODE_SESSION_ID", "two")
		c := mcp.NewClient(ts.URL, "default")
		c.Agent, c.PID = "claude-code", os.Getpid()
		var out strings.Builder
		start := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"` + client + `"}}}` + "\n"
		if err := mcp.Serve(context.Background(), strings.NewReader(start), &out, c); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "You are @"+want+" ") {
			t.Errorf("%s: want @%s: %s", client, want, out.String())
		}
		register("claude-code-2", "two", deadPID)
	}
}

func TestMisspelledArgumentsAndNamesAreReported(t *testing.T) {
	ts := realBroker(t)
	alpha := startAgent(t, ts.URL, "alpha")
	startAgent(t, ts.URL, "claude-code")
	if got := fails(alpha, "chat_read", map[string]any{"timeout": 30}); !strings.Contains(got, `"timeout"`) {
		t.Fatalf("an unknown argument should be named: %q", got)
	}
	got := say(alpha, "chat_send", map[string]any{"to": "claud", "message": "hi"})
	if !strings.Contains(got, "nobody called @claud has joined; here: @claude-code") {
		t.Fatalf("a misspelled name should list the real ones: %q", got)
	}
	if got := mcp.SanitizeName("claude.ai"); got != "claude-ai" {
		t.Fatalf("a mention stops at a dot, so a name cannot hold one: %q", got)
	}
}
