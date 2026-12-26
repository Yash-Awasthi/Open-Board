package api_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestWorkAndMessagesForAGroup(t *testing.T) {
	ts := newBoard(t)
	join := func(name string, pid int, remote bool) {
		do(t, ts, "POST", "/api/agents", map[string]any{"name": name, "pid": pid, "remote": remote})
	}
	join("chatgpt", 0, true)
	join("gemini", 0, true)
	join("opencode", os.Getpid(), false)
	join("claude", os.Getppid(), false)
	if code, out := do(t, ts, "POST", "/api/members", map[string]any{"op": "role", "name": "opencode", "role": "helper"}); code != 200 {
		t.Fatalf("role: %v", out)
	}
	add := func(title, to string) map[string]any {
		t.Helper()
		code, out := do(t, ts, "POST", "/api/tasks", map[string]any{"thread": "s", "title": title, "for": to, "by": "claude"})
		if code != 201 {
			t.Fatalf("add for %q: %d %v", to, code, out)
		}
		return out
	}
	next := func(agent string) string {
		_, out := do(t, ts, "POST", "/api/claim", map[string]any{"next": true, "agent": agent})
		task, _ := out["task"].(map[string]any)
		if task == nil {
			return fmt.Sprint(out["error"])
		}
		return fmt.Sprint(task["title"])
	}
	add("build it", "")
	add("fix lint", "helper")
	if out := add("find papers", "web"); out["unknown"] != nil {
		t.Errorf("a group with members is known: %v", out)
	}
	if _, out := do(t, ts, "GET", "/api/events?thread=s", nil); !strings.Contains(fmt.Sprint(out), "@chatgpt @gemini") {
		t.Errorf("each of them is told: %v", out)
	}
	for _, step := range [][2]string{
		{"gemini", "find papers"}, {"chatgpt", "not meant for web"}, {"opencode", "fix lint"}, {"claude", "build it"},
	} {
		if got := next(step[0]); !strings.Contains(got, step[1]) {
			t.Errorf("%s got %q, want %q", step[0], got, step[1])
		}
	}

	_, out := do(t, ts, "POST", "/api/post", map[string]any{"thread": "s", "actor": "gemini", "content": "note: @web who has read this?"})
	event, _ := out["event"].(map[string]any)
	if got := fmt.Sprint(event["mentions"]); got != "[@chatgpt]" {
		t.Errorf("a message to one's own group goes to the others: %s", got)
	}

	do(t, ts, "POST", "/api/members", map[string]any{"op": "role", "name": "chatgpt", "role": "lead"})
	join("chatgpt", 0, true)
	if _, out := do(t, ts, "GET", "/api/agents", nil); strings.Count(fmt.Sprint(out), "role:web") != 1 || strings.Count(fmt.Sprint(out), "role:lead") != 1 {
		t.Errorf("joining again keeps the role given: %v", out)
	}
}

func TestWorkForAGroupWithoutMembersWaits(t *testing.T) {
	ts := newBoard(t)
	code, out := do(t, ts, "POST", "/api/tasks", map[string]any{"thread": "s", "title": "x", "for": "helper", "by": "claude"})
	if code != 201 || !strings.Contains(fmt.Sprint(out["unknown"]), "helper") {
		t.Errorf("the author should hear that nobody is there: %d %v", code, out)
	}
}
