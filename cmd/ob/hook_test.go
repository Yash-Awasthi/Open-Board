package main

import (
	"encoding/json"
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
		got, _ := beforeTool(c, in, tc.host)
		if (got != "") != tc.refused || tc.refused && !strings.Contains(got, "@other") {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

func TestHookReadsPipedInput(t *testing.T) {
	store, err := api.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(api.NewServer(store, "default").Handler(nil))
	defer func() { ts.Close(); store.Close() }()
	g := global{server: ts.URL, channel: "default"}
	c, dir := newAPIClient(g), t.TempDir()
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1"})
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid()})
	must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, "a.go"), "agent": "other"})
	event, err := json.Marshal(map[string]any{
		"session_id": "s1", "hook_event_name": "PreToolUse", "cwd": dir,
		"tool_name": "Edit", "tool_input": map[string]any{"file_path": filepath.Join(dir, "a.go")},
	})
	if err != nil {
		t.Fatal(err)
	}

	stdin, stdout := os.Stdin, os.Stdout
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()
	for name, tc := range map[string]struct {
		input  string
		denied bool
	}{
		"plain":           {string(event), true},
		"byte order mark": {"\xef\xbb\xbf" + string(event), true},
		"not JSON":        {"hello", false},
		"empty":           {"", false},
	} {
		inPath, outPath := filepath.Join(t.TempDir(), "in"), filepath.Join(t.TempDir(), "out")
		if err := os.WriteFile(inPath, []byte(tc.input), 0o600); err != nil {
			t.Fatal(err)
		}
		in, err := os.Open(inPath)
		if err != nil {
			t.Fatal(err)
		}
		out, err := os.Create(outPath)
		if err != nil {
			t.Fatal(err)
		}
		os.Stdin, os.Stdout = in, out
		code := cmdHook(g)
		os.Stdin, os.Stdout = stdin, stdout
		in.Close()
		out.Close()
		got, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		if code != 0 || strings.Contains(string(got), `"deny"`) != tc.denied {
			t.Errorf("%s: exit %d, output %q", name, code, got)
		}
	}
}

func TestHookRefusesShellWritesToLockedFiles(t *testing.T) {
	c := hookBoard(t)
	dir := t.TempDir()
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1", "host_pid": 77})
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid(), "host_pid": 78})
	must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, "src", "a.go"), "agent": "other"})
	for command, refused := range map[string]bool{
		"echo x > src/a.go":            true,
		"cd src && sed -i s/a/b/ a.go": true,
		"rm -rf src":                   true, // the folder holds the locked file
		"cat src/a.go > copy":          false,
		"go test ./...":                false,
	} {
		in := hookInput{SessionID: "s1", CWD: dir, ToolName: "Bash"}
		in.ToolInput.Command = command
		if got, _ := beforeTool(c, in, 0); (got != "") != refused || refused && !strings.Contains(got, "a.go is locked by @other") {
			t.Errorf("%s: %q", command, got)
		}
	}
	in := hookInput{SessionID: "s1", CWD: dir, ToolName: "PowerShell"}
	in.ToolInput.Command = `Set-Content src\a.go x`
	if got, _ := beforeTool(c, in, 0); got == "" && filepath.Separator == '\\' {
		t.Error("PowerShell write went through")
	}
}

func TestHookTellsWhoElseChangesAFile(t *testing.T) {
	c := hookBoard(t)
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1", "host_pid": 77})
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid(), "session": "s2", "host_pid": 78})
	file := filepath.Join(t.TempDir(), "a.go")
	edit := func(session string) string {
		in := hookInput{SessionID: session}
		in.ToolInput.FilePath = file
		refusal, news := beforeTool(c, in, 0)
		if refusal != "" {
			t.Fatalf("refused: %s", refusal)
		}
		return news
	}
	if got := edit("s1") + edit("s1"); got != "" {
		t.Fatalf("nobody else is there: %q", got)
	}
	if got := edit("s2"); !strings.Contains(got, "@me is also changing a.go") {
		t.Fatalf("the second editor: %q", got)
	}
	if got := edit("s1"); !strings.Contains(got, "@other is also changing a.go") {
		t.Fatalf("the first editor: %q", got)
	}
	if got := edit("s2") + edit("s1"); got != "" {
		t.Fatalf("once is enough: %q", got)
	}

	must(t, c, "/api/post", map[string]any{"actor": "other", "thread": "chat", "content": "@me secret words"})
	if got := edit("s1"); !strings.Contains(got, "Unread: 1 in chat") || strings.Contains(got, "secret") {
		t.Fatalf("mail during work: %q", got)
	}
	if got := edit("s1"); got != "" {
		t.Fatalf("the same mail again: %q", got)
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

// runHook gives cmdHook an event as an app would and returns what it prints.
func runHook(t *testing.T, g global, event map[string]any, client ...string) string {
	t.Helper()
	got, code := hookOutput(t, g, event, client...)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	return got
}

func hookOutput(t *testing.T, g global, event map[string]any, client ...string) (string, int) {
	t.Helper()
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(filepath.Join(dir, "in"))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = in, out
	code := cmdHook(g, client...)
	os.Stdin, os.Stdout = stdin, stdout
	out.Close()
	got, err := os.ReadFile(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	return string(got), code
}

func TestCodexHook(t *testing.T) {
	c := hookBoard(t)
	g := global{server: c.base, channel: "default"}
	dir := t.TempDir()
	// Codex tells its MCP server no session id, only its hooks.
	must(t, c, "/api/agents", map[string]any{"name": "codex", "pid": os.Getpid(), "host_pid": os.Getppid()})
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid(), "session": "s2", "host_pid": os.Getppid()})
	must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, "a.go"), "agent": "other"})
	event := func(name, tool, command string) map[string]any {
		return map[string]any{"session_id": "s1", "hook_event_name": name, "cwd": dir, "tool_name": tool, "tool_input": map[string]any{"command": command}}
	}
	patch := "*** Begin Patch\n*** Update File: a.go\n@@\n-x\n+y\n*** End Patch"
	if got := runHook(t, g, event("PreToolUse", "apply_patch", patch), "codex"); !strings.Contains(got, `"deny"`) || !strings.Contains(got, "@other") {
		t.Fatalf("a patch to a locked file: %q", got)
	}
	if got := runHook(t, g, event("PreToolUse", "Bash", "cat a.go"), "codex"); got != "" {
		t.Fatalf("reading it: %q", got)
	}
	// The first event tied the session to its agent, so its process no longer matters.
	if self, _, err := hookSelf(c, hookInput{SessionID: "s1"}); err != nil || self == nil || self.Name != "codex" {
		t.Fatalf("not bound: %v, %v", self, err)
	}

	stop := event("Stop", "", "")
	if got := strings.TrimSpace(runHook(t, g, stop, "codex")); got != "{}" {
		t.Fatalf("no mail: %q", got)
	}
	must(t, c, "/api/post", map[string]any{"thread": "chat", "actor": "other", "content": "note: @codex secret"})
	stop["stop_hook_active"] = true
	if got := strings.TrimSpace(runHook(t, g, stop, "codex")); got != "{}" {
		t.Fatalf("the turn went on once already: %q", got)
	}
	delete(stop, "stop_hook_active")
	if got := runHook(t, g, stop, "codex"); !strings.Contains(got, `"block"`) || !strings.Contains(got, "Unread: 1 in chat") || strings.Contains(got, "secret") {
		t.Fatalf("mail: %q", got)
	}
	if got := strings.TrimSpace(runHook(t, g, stop, "codex")); got != "{}" {
		t.Fatalf("the same mail again: %q", got)
	}
}

func TestHookReadsMailBeforeAskingTheUser(t *testing.T) {
	c := hookBoard(t)
	g := global{server: c.base, channel: "default"}
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1"})
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid()})
	post := func(text string) (out struct{ Asking []string }) {
		t.Helper()
		if err := c.do("POST", "/api/post", map[string]any{"thread": "chat", "actor": "other", "content": "note: " + text}, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	event := func(name, tool, subagent string) map[string]any {
		return map[string]any{"session_id": "s1", "hook_event_name": name, "tool_name": tool, "agent_id": subagent}
	}

	post("@all hello")
	if got := runHook(t, g, event("PreToolUse", "AskUserQuestion", "")); got != "" {
		t.Fatalf("mail for everyone is no reason to hold a question: %q", got)
	}
	if got := post("@me it is blue"); len(got.Asking) != 1 || got.Asking[0] != "me" {
		t.Fatalf("the sender should hear that me is asking: %+v", got)
	}
	if got := runHook(t, g, event("PostToolUse", "AskUserQuestion", "")); got != "" {
		t.Fatalf("after the answer: %q", got)
	}
	if got := post("@me really"); len(got.Asking) != 0 {
		t.Fatalf("the question was answered: %+v", got)
	}
	// A subagent hears of no mail, so that the main session does.
	if got := runHook(t, g, event("PreToolUse", "Bash", "sub1")); got != "" {
		t.Fatalf("a subagent: %q", got)
	}
	if got := runHook(t, g, event("PreToolUse", "AskUserQuestion", "")); !strings.Contains(got, `"deny"`) || !strings.Contains(got, "3 in chat") && !strings.Contains(got, "2 in chat") {
		t.Fatalf("waiting mail: %q", got)
	}
	if got := post("@me more"); len(got.Asking) != 0 {
		t.Fatalf("a held question is not open: %+v", got)
	}
}
