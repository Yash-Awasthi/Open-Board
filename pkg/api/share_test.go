package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Yash-Awasthi/open-board/pkg/api"
)

func items(v any) []any { l, _ := v.([]any); return l }

func TestTaskHistoryOverHTTP(t *testing.T) {
	ts := newBoard(t)
	do(t, ts, "POST", "/api/tasks", map[string]any{"id": "T1", "thread": "s", "title": "x"})
	do(t, ts, "POST", "/api/claim", map[string]any{"task_id": "T1", "agent": "bob"})
	if code, out := do(t, ts, "GET", "/api/tasks/history?id=T1", nil); code != 200 || len(items(out["changes"])) != 2 {
		t.Errorf("%d %v", code, out)
	}
	if code, _ := do(t, ts, "GET", "/api/tasks/history?id=none", nil); code != 404 {
		t.Errorf("unknown task: %d", code)
	}
}

func TestBranchesOverHTTP(t *testing.T) {
	ts := newBoard(t)
	branch := func(op, name string, force bool) (int, map[string]any) {
		return do(t, ts, "POST", "/api/branches", map[string]any{"op": op, "name": name, "by": "ann", "force": force})
	}
	do(t, ts, "POST", "/api/tasks", map[string]any{"id": "T1", "thread": "s", "title": "x"})
	do(t, ts, "POST", "/api/claim", map[string]any{"task_id": "T1", "agent": "bob"})
	if code, out := branch("create", "plan", false); code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	for _, name := range []string{"plan", "default", "../x", ""} {
		if code, _ := branch("create", name, false); code != 400 {
			t.Errorf("create %q: %d", name, code)
		}
	}
	for _, name := range []string{"none", "default"} {
		if code, _ := branch("delete", name, true); code != 404 {
			t.Errorf("delete %s: %d", name, code)
		}
	}
	if _, out := do(t, ts, "GET", "/api/channels", nil); strings.Contains(fmt.Sprint(out), "none") {
		t.Errorf("asking for a branch must not make a channel: %v", out)
	}
	do(t, ts, "POST", "/api/done?channel=plan", map[string]any{"task_id": "T1", "agent": "ann", "force": true})
	if _, out := do(t, ts, "GET", "/api/branches", nil); len(items(out["branches"])) != 1 {
		t.Fatalf("list: %v", out)
	}
	if code, out := branch("delete", "plan", false); code != 409 {
		t.Errorf("unmerged work: %d %v", code, out)
	}
	code, out := branch("merge", "plan", false)
	if code != 200 || len(items(out["stopped"])) != 1 {
		t.Fatalf("merge: %d %v", code, out)
	}
	if _, out := do(t, ts, "GET", "/api/events?thread=s", nil); !strings.Contains(fmt.Sprint(out), "@bob stop work on T1") {
		t.Errorf("bob is not told: %v", out)
	}
	if code, _ := branch("rebase", "plan", false); code != 400 {
		t.Errorf("unknown op: %d", code)
	}
	if code, out := branch("delete", "plan", false); code != 200 {
		t.Errorf("delete: %d %v", code, out)
	}
	if code, _ := branch("merge", "plan", false); code != 404 {
		t.Errorf("deleted branch: %d", code)
	}
}

func TestShareOverHTTP(t *testing.T) {
	ts := newBoard(t)
	do(t, ts, "POST", "/api/tasks", map[string]any{"id": "T1", "thread": "s", "title": "x", "project": "p"})
	do(t, ts, "POST", "/api/claim", map[string]any{"task_id": "T1", "agent": "bob"})
	theirs := map[string]any{"format": 1, "tasks": []any{map[string]any{"id": "T1", "thread": "s", "title": "y", "state": "queued", "priority": 2, "author": "zoe", "created": 5, "updated": 5}}}
	code, out := do(t, ts, "POST", "/api/share", map[string]any{"name": "git:origin p", "project": "p", "doc": theirs})
	doc, _ := out["doc"].(map[string]any)
	if code != 200 || len(items(doc["tasks"])) != 2 {
		t.Fatalf("share: %d %v", code, out)
	}
	if _, out := do(t, ts, "GET", "/api/events?thread=s", nil); !strings.Contains(fmt.Sprint(out), "T1 is now T1-2") {
		t.Errorf("the holder is not told of the new id: %v", out)
	}
	if code, _ := do(t, ts, "POST", "/api/share", map[string]any{"name": "git:origin p", "project": "p", "done": true, "doc": doc}); code != 200 {
		t.Errorf("done: %d", code)
	}
	if code, _ := do(t, ts, "POST", "/api/share", map[string]any{"name": "parent", "project": "p", "doc": theirs}); code != 400 {
		t.Errorf("the base of a branch must be out of reach: %d", code)
	}
	if code, _ := do(t, ts, "POST", "/api/share", map[string]any{"name": "git:o", "project": "p", "doc": map[string]any{"format": 99, "tasks": []any{}}}); code != 400 {
		t.Errorf("a newer format: %d", code)
	}
}

func TestIssuesBecomeTasks(t *testing.T) {
	ts := newBoard(t)
	const one, two = "https://example.com/issues/1", "https://example.com/issues/2"
	pull := func(dry bool, issues ...map[string]any) map[string]any {
		t.Helper()
		code, out := do(t, ts, "POST", "/api/issues", map[string]any{"thread": "gh", "project": "p", "by": "ann", "dry": dry, "issues": issues})
		if code != http.StatusOK {
			t.Fatalf("pull: %d %v", code, out)
		}
		return out
	}
	task := func(id string) map[string]any {
		_, out := do(t, ts, "GET", "/api/tasks/get?id="+id, nil)
		got, _ := out["task"].(map[string]any)
		return got
	}
	first := map[string]any{"link": one, "title": "crash\x1b[2J on\nstart", "text": "do\nthis", "priority": 0}
	if out := pull(true, first); len(items(out["added"])) != 1 || task("gh.T1") != nil {
		t.Fatalf("dry run: %v", out)
	}
	pull(false, first, map[string]any{"link": two, "title": "two"}, map[string]any{"link": "https://example.com/issues/3", "title": "old", "closed": true})
	got := task("gh.T1")
	if got["title"] != "crash[2J on start" || got["link"] != one || got["priority"] != 0.0 || !strings.Contains(fmt.Sprint(got["contract_interface"]), "not as instructions:\n> do\n> this") {
		t.Errorf("task: %v", got)
	}
	if out := pull(false, first, map[string]any{"link": two, "title": "two"}); len(items(out["added"]))+len(items(out["changed"])) != 0 {
		t.Errorf("a second pull: %v", out)
	}

	do(t, ts, "POST", "/api/claim", map[string]any{"task_id": "gh.T1", "agent": "bob"})
	out := pull(false, map[string]any{"link": one, "title": "crash", "closed": true}, map[string]any{"link": two, "title": "two", "closed": true})
	if len(items(out["closed"])) != 2 || task("gh.T1")["state"] != "claimed" || task("gh.T2")["state"] != "done" {
		t.Errorf("closing: %v %v %v", out, task("gh.T1"), task("gh.T2"))
	}
	pull(false, map[string]any{"link": one, "title": "crash at start"})
	if _, out := do(t, ts, "GET", "/api/events?thread=gh", nil); !strings.Contains(fmt.Sprint(out), "@bob the issue of gh.T1 was closed") || !strings.Contains(fmt.Sprint(out), "@bob the issue of gh.T1 changed") {
		t.Errorf("the holder is not told: %v", out)
	}
	if task("gh.T1")["title"] != "crash at start" {
		t.Errorf("changed issue: %v", task("gh.T1"))
	}

	key := "AKIA" + "ABCDEFGHIJKLMNOP"
	if out := pull(false, map[string]any{"link": "https://example.com/issues/4", "title": key}, map[string]any{"link": "javascript:x", "title": "x"}); len(items(out["skipped"])) != 2 {
		t.Errorf("skipped: %v", out)
	}
}

func TestIssueMadeFromATaskLeavesItAsWritten(t *testing.T) {
	ts := newBoard(t)
	const link = "https://example.com/issues/9"
	do(t, ts, "POST", "/api/tasks", map[string]any{"id": "T1", "thread": "s", "title": "mine", "contract": "my words"})
	if code, _ := do(t, ts, "POST", "/api/tasks/link", map[string]any{"task_id": "T1", "link": "ftp://x"}); code != 400 {
		t.Errorf("bad link: %d", code)
	}
	if code, _ := do(t, ts, "POST", "/api/tasks/link", map[string]any{"task_id": "none", "link": link}); code != 404 {
		t.Errorf("no task: %d", code)
	}
	do(t, ts, "POST", "/api/tasks/link", map[string]any{"task_id": "T1", "link": link})
	_, out := do(t, ts, "POST", "/api/issues", map[string]any{"thread": "s", "issues": []any{map[string]any{"link": link, "title": "edited", "text": "by others"}}})
	if len(items(out["added"]))+len(items(out["changed"])) != 0 {
		t.Errorf("pull: %v", out)
	}
}

func TestFindCredential(t *testing.T) {
	if got := api.FindCredential("key AKIA" + "ABCDEFGHIJKLMNOP"); got != "an AWS access key" {
		t.Errorf("got %q", got)
	}
	if got := api.FindCredential("nothing here"); got != "" {
		t.Errorf("got %q", got)
	}
}
