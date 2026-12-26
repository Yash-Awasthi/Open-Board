package main

import (
	"context"
	"encoding/json"
	"github.com/Yash-Awasthi/open-board/pkg/api"
	"github.com/Yash-Awasthi/open-board/pkg/slack"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHooksOfOtherApps(t *testing.T) {
	// How each app describes a write to a file and a shell command, and answers.
	apps := map[string]struct {
		write, shell map[string]any
		refused      string // in the answer, empty for an exit code of 2
		news         string
		stop         string
	}{
		"gemini": {
			write:   map[string]any{"session_id": "x", "tool_name": "write_file", "tool_input": map[string]any{"file_path": "a.go"}},
			shell:   map[string]any{"session_id": "x", "tool_name": "run_shell_command", "tool_input": map[string]any{"command": "echo x > a.go"}},
			refused: `"decision":"deny"`, news: `"additionalContext":`, stop: `"decision":"deny"`,
		},
		"cursor": {
			write:   map[string]any{"conversation_id": "x", "tool_name": "Write", "tool_input": map[string]any{"file_path": "a.go"}},
			shell:   map[string]any{"conversation_id": "x", "tool_name": "Shell", "tool_input": map[string]any{"command": "echo x > a.go", "working_directory": "."}},
			refused: `"permission":"deny"`, news: `"additional_context":`, stop: `"followup_message":`,
		},
		"copilot-cli": {
			write:   map[string]any{"sessionId": "x", "toolName": "edit", "toolArgs": map[string]any{"path": "a.go"}},
			shell:   map[string]any{"sessionId": "x", "toolName": "powershell", "toolArgs": `{"command":"Set-Content a.go x"}`},
			refused: `"permissionDecision":"deny"`, news: `"additionalContext":`, stop: `"decision":"block"`,
		},
		"kiro": {
			write: map[string]any{"session_id": "x", "tool_name": "fs_write", "tool_input": map[string]any{"path": "a.go"}},
			shell: map[string]any{"session_id": "x", "tool_name": "shell", "tool_input": map[string]any{"command": "echo x > a.go"}},
			news:  "Open-Board",
		},
		"cline": {
			write:   map[string]any{"taskId": "x", "preToolUse": map[string]any{"toolName": "write_to_file", "parameters": map[string]any{"path": "a.go"}}},
			shell:   map[string]any{"taskId": "x", "preToolUse": map[string]any{"toolName": "execute_command", "parameters": map[string]any{"command": "echo x > a.go"}}},
			refused: `"contextModification":"a.go is locked by @other`, news: `"contextModification":`,
		},
	}
	if len(apps) != len(hookApps) {
		t.Fatalf("%d apps, %d tested", len(hookApps), len(apps))
	}
	for name, app := range apps {
		t.Run(name, func(t *testing.T) {
			c := hookBoard(t)
			g, dir := global{server: c.base, channel: "default"}, t.TempDir()
			must(t, c, "/api/agents", map[string]any{"name": name, "pid": os.Getpid(), "host_pid": os.Getppid()})
			must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid(), "session": "s2"})
			must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, "a.go"), "agent": "other"})
			hook := func(event string, in map[string]any) (string, int) {
				t.Helper()
				in["workspace_roots"] = []string{dir}
				return hookOutput(t, g, in, name, event)
			}
			for _, in := range []map[string]any{app.write, app.shell} {
				out, code := hook("PreToolUse", in)
				if app.refused == "" && code != 2 || app.refused != "" && (code != 0 || !strings.Contains(out, app.refused) || !strings.Contains(out, "@other")) {
					t.Fatalf("a locked file: exit %d, %q", code, out)
				}
			}

			must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, "b.go"), "agent": name})
			must(t, c, "/api/post", map[string]any{"thread": "chat", "actor": "other", "content": "note: @" + name + " secret"})
			free := strings.NewReplacer("a.go", "b.go")
			data, _ := json.Marshal(app.write)
			var own map[string]any
			if err := json.Unmarshal([]byte(free.Replace(string(data))), &own); err != nil {
				t.Fatal(err)
			}
			before, code := hook("PreToolUse", own)
			after := ""
			if !hookApps[name].early {
				if strings.Contains(before, "Unread") {
					t.Fatalf("news where the app would drop it: %q", before)
				}
				after, _ = hook("PostToolUse", own)
			}
			if got := before + after; code != 0 || !strings.Contains(got, app.news) || !strings.Contains(got, "Unread: 1 in chat") || strings.Contains(got, "secret") {
				t.Fatalf("news: exit %d, %q", code, got)
			}

			must(t, c, "/api/post", map[string]any{"thread": "chat", "actor": "other", "content": "note: @" + name + " more"})
			if got, _ := hook("Stop", map[string]any{"session_id": "x", "status": "aborted"}); app.stop != "" && strings.Contains(got, app.stop) && name == "cursor" {
				t.Fatalf("its user stopped it: %q", got)
			}
			got, code := hook("Stop", map[string]any{"session_id": "x"})
			if code != 0 || app.stop != "" && name != "cursor" && !strings.Contains(got, app.stop) && !strings.Contains(got, "{}") {
				t.Fatalf("the end of a turn: exit %d, %q", code, got)
			}
			if out, code := hook("PreToolUse", map[string]any{"tool_input": 7}); code != 0 || strings.Contains(out, "deny") {
				t.Fatalf("nonsense: exit %d, %q", code, out)
			}
		})
	}
}

func TestStopHooksOfOtherApps(t *testing.T) {
	for name, want := range map[string]string{
		"gemini": `{"decision":"deny","reason":"Open-Board. Unread: 1 in chat`, "copilot-cli": `{"decision":"block","reason":"Open-Board. Unread: 1 in chat`,
		"cursor": `{"followup_message":"Open-Board. Unread: 1 in chat`,
	} {
		c := hookBoard(t)
		g := global{server: c.base, channel: "default"}
		must(t, c, "/api/agents", map[string]any{"name": name, "pid": os.Getpid(), "host_pid": os.Getppid()})
		must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid()})
		stop := func(in map[string]any) string {
			out, _ := hookOutput(t, g, in, name, "Stop")
			return strings.TrimSpace(out)
		}
		if got := stop(map[string]any{}); got != "{}" {
			t.Errorf("%s without mail: %q", name, got)
		}
		must(t, c, "/api/post", map[string]any{"thread": "chat", "actor": "other", "content": "note: @" + name + " hi"})
		for _, in := range []map[string]any{{"stop_hook_active": true}, {"loop_count": 1}, {"status": "aborted"}} {
			if got := stop(in); got != "{}" {
				t.Errorf("%s with %v: %q", name, in, got)
			}
		}
		if got := stop(map[string]any{"status": "completed"}); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestSendersHearOfAPermissionPrompt(t *testing.T) {
	c := hookBoard(t)
	g := global{server: c.base, channel: "default"}
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1", "host_pid": os.Getppid()})
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid()})
	asking := func() bool {
		t.Helper()
		var out struct {
			Agents []struct {
				Name   string
				Asking bool
			}
		}
		if err := c.do("GET", "/api/agents", nil, &out); err != nil {
			t.Fatal(err)
		}
		for _, a := range out.Agents {
			if a.Name == "me" {
				return a.Asking
			}
		}
		return false
	}
	event := func(name string) map[string]any { return map[string]any{"session_id": "s1", "hook_event_name": name} }
	for _, step := range []struct {
		event  string
		client []string
		want   bool
	}{
		{"Notification", nil, true}, {"PostToolUse", nil, false},
		{"PermissionRequest", []string{"codex"}, true}, {"Stop", []string{"codex"}, false},
		{"", []string{"gemini", "Notification"}, true}, {"", []string{"gemini", "Stop"}, false},
	} {
		if _, code := hookOutput(t, g, event(step.event), step.client...); code != 0 || asking() != step.want {
			t.Errorf("after %s %v: exit %d, waiting %v", step.event, step.client, code, !step.want)
		}
	}
}

type fixedAnswer struct {
	decision string
	asked    []slack.Request
}

func (f *fixedAnswer) Ask(_ context.Context, r slack.Request) string {
	f.asked = append(f.asked, r)
	return f.decision
}

func TestPermissionPromptsCanBeAnsweredElsewhere(t *testing.T) {
	store, err := api.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(store, "default")
	ts := httptest.NewServer(srv.Handler(nil))
	t.Cleanup(func() { ts.Close(); store.Close() })
	g, dir := global{server: ts.URL, channel: "default"}, t.TempDir()
	event := func(tool string, input map[string]any) map[string]any {
		return map[string]any{"session_id": "s1", "hook_event_name": "PermissionRequest", "cwd": dir, "tool_name": tool, "tool_input": input}
	}
	plain := map[string]any{"command": "make", "description": "build", "timeout": 1000}
	if out, code := hookOutput(t, g, event("Bash", plain)); out != "" || code != 0 {
		t.Fatalf("without Slack: %q %d", out, code)
	}
	desk := &fixedAnswer{decision: "allow"}
	srv.Approver = desk
	if out, _ := hookOutput(t, g, event("Bash", plain)); !strings.Contains(out, `"behavior":"allow"`) || !strings.Contains(out, `"hookEventName":"PermissionRequest"`) {
		t.Fatalf("allowed: %q", out)
	}
	if len(desk.asked) != 1 || desk.asked[0].Command != "make" || desk.asked[0].App != "Claude Code" || desk.asked[0].Folder != dir {
		t.Fatalf("asked: %+v", desk.asked)
	}
	for name, in := range map[string]map[string]any{
		"another tool":     event("Write", map[string]any{"file_path": "x"}),
		"other capitals":   event("Bash", map[string]any{"command": "make", "COMMAND": "ls"}),
		"no sandbox":       event("Bash", map[string]any{"command": "make", "dangerouslyDisableSandbox": true}),
		"holds a key":      event("Bash", map[string]any{"command": "curl -H ghp_" + strings.Repeat("a1", 20)}),
		"without a string": event("Bash", map[string]any{"command": []string{"make"}}),
	} {
		if out, code := hookOutput(t, g, in); out != "" || code != 0 || len(desk.asked) != 1 {
			t.Errorf("%s: %q %d, asked %d times", name, out, code, len(desk.asked))
		}
	}
	desk.decision = "deny"
	if out, _ := hookOutput(t, g, event("Bash", plain), "codex"); !strings.Contains(out, `"behavior":"deny"`) || desk.asked[1].App != "Codex" {
		t.Fatalf("denied: %q", out)
	}
	desk.decision = ""
	if out, _ := hookOutput(t, g, event("Bash", plain)); out != "" {
		t.Fatalf("left to the app: %q", out)
	}
}
