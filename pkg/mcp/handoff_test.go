package mcp_test

import (
	"strings"
	"testing"
	"time"
)

func TestReleasedTaskCarriesItsNotes(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startApp(t, ts.URL, "beta", "claude-code")
	task := func(a *agent, args map[string]any) string { return say(a, "board_task", args) }

	task(alpha, map[string]any{"op": "add", "title": "parse"})
	task(alpha, map[string]any{"op": "claim"})
	say(alpha, "board_lock", map[string]any{"paths": []string{"x.go"}, "task": "chat.T1"})
	if got := fails(beta, "board_task", map[string]any{"op": "release", "id": "chat.T1"}); !strings.Contains(got, "not yours") {
		t.Fatalf("release of another's task: %q", got)
	}
	task(alpha, map[string]any{"op": "working", "id": "chat.T1", "note": "lexer done"})
	got := task(alpha, map[string]any{"op": "release", "id": "chat.T1", "to": "@beta", "note": "left: the tests"})
	if !strings.HasPrefix(got, "chat.T1 working @alpha") || !strings.HasSuffix(got, ": parse (offered to @beta)") {
		t.Fatalf("alpha keeps it until beta takes it: %q", got)
	}
	if got := say(beta, "chat_read", map[string]any{}); !strings.Contains(got, "chat.T1 offered to @beta") || !strings.Contains(got, "left: the tests") {
		t.Fatalf("beta should be told: %q", got)
	}
	if got := say(beta, "board_status", map[string]any{}); !strings.Contains(got, "x.go @alpha (chat.T1)") {
		t.Fatalf("and keeps its locks: %q", got)
	}
	got = task(beta, map[string]any{"op": "claim"})
	if got := say(beta, "board_status", map[string]any{}); !strings.Contains(got, "x.go @beta (chat.T1)") {
		t.Fatalf("they change hands with the task: %q", got)
	}
	if got := say(alpha, "chat_read", map[string]any{}); !strings.Contains(got, "I took over chat.T1") {
		t.Fatalf("alpha should be told: %q", got)
	}
	for _, want := range []string{"chat.T1 claimed @beta", "@alpha] working: chat.T1 lexer done", "left: the tests"} {
		if !strings.Contains(got, want) {
			t.Errorf("claim lacks %q: %q", want, got)
		}
	}
	if got := task(alpha, map[string]any{"op": "show", "id": "chat.T1"}); !strings.Contains(got, "lexer done") || !strings.Contains(got, "claimed @beta") {
		t.Fatalf("show: %q", got)
	}
}

func TestReopenedTaskGoesBackToWhoDidIt(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")

	say(alpha, "board_task", map[string]any{"op": "add", "title": "parse"})
	reopen := map[string]any{"op": "reopen", "id": "chat.T1", "note": "empty input panics"}
	if got := fails(alpha, "board_task", reopen); !strings.Contains(got, "it is queued") {
		t.Fatalf("reopening open work: %q", got)
	}
	for _, how := range []string{"done", "fail"} {
		say(beta, "board_task", map[string]any{"op": "claim"})
		say(beta, "board_task", map[string]any{"op": how, "id": "chat.T1"})
		if got := say(alpha, "board_task", reopen); !strings.HasPrefix(got, "chat.T1 queued: parse (for @beta)\n") ||
			!strings.Contains(got, map[string]string{"done": "all you handed out in chat is finished", "fail": "failed: chat.T1"}[how]) {
			t.Fatalf("reopen after %s: %q", how, got)
		}
		if got := say(beta, "chat_read", map[string]any{}); !strings.Contains(got, "chat.T1 reopened for @beta: empty input panics") {
			t.Fatalf("beta should be told: %q", got)
		}
	}
	if got := say(beta, "board_task", map[string]any{"op": "claim"}); !strings.Contains(got, "empty input panics") {
		t.Fatalf("the correction comes with the task: %q", got)
	}
	say(beta, "board_task", map[string]any{"op": "done", "id": "chat.T1"})
	say(alpha, "chat_send", map[string]any{"message": "review-fail: chat.T1 still panics"})
	if got := say(beta, "chat_read", map[string]any{}); !strings.Contains(got, "still panics") {
		t.Fatalf("the verb should tell beta too: %q", got)
	}
	if got := say(alpha, "board_task", map[string]any{"op": "show", "id": "chat.T1"}); !strings.Contains(got, "chat.T1 queued: parse (for @beta)") {
		t.Fatalf("the verb should reopen: %q", got)
	}
	if got := say(beta, "board_task", map[string]any{"op": "claim"}); !strings.Contains(got, "claimed") {
		t.Fatalf("claim: %q", got)
	}
	say(beta, "board_task", map[string]any{"op": "done", "id": "chat.T1"})
	if got := say(beta, "board_task", map[string]any{"op": "reopen", "id": "chat.T1"}); got != "chat.T1 queued: parse" {
		t.Fatalf("one's own work is open to all: %q", got)
	}
}

func TestCancelledTaskStopsItsHolder(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")

	say(alpha, "board_task", map[string]any{"op": "add", "title": "parse"})
	say(beta, "board_task", map[string]any{"op": "claim"})
	say(beta, "board_lock", map[string]any{"paths": []string{"x.go"}, "task": "chat.T1"})
	cancel := map[string]any{"op": "cancel", "id": "chat.T1", "note": "not needed"}
	if got := fails(alpha, "board_task", cancel); !strings.Contains(got, "it is claimed by @beta") {
		t.Fatalf("alpha last saw it free: %q", got)
	}
	if got := say(alpha, "board_task", cancel); !strings.HasPrefix(got, "chat.T1 failed") {
		t.Fatalf("cancel: %q", got)
	}
	if got := say(beta, "chat_read", map[string]any{}); !strings.Contains(got, "@beta stop work on it: not needed") {
		t.Fatalf("beta should be told: %q", got)
	}
	if got := say(alpha, "board_status", map[string]any{}); strings.Contains(got, "locked") {
		t.Fatalf("a cancelled task keeps no locks: %q", got)
	}
	if got := fails(beta, "board_task", map[string]any{"op": "done", "id": "chat.T1"}); !strings.Contains(got, "it is failed") {
		t.Fatalf("finishing cancelled work: %q", got)
	}
	if got := fails(alpha, "board_task", cancel); !strings.Contains(got, "it is failed") {
		t.Fatalf("cancelling twice: %q", got)
	}
	if got := fails(alpha, "board_task", map[string]any{"op": "cancel", "id": "nope"}); !strings.Contains(got, "not found") {
		t.Fatalf("unknown task: %q", got)
	}
}

func TestDeclinedAndAbsentHandoffs(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startApp(t, ts.URL, "beta", "claude-code")
	task := func(a *agent, args map[string]any) string { return say(a, "board_task", args) }
	offer := map[string]any{"op": "release", "id": "chat.T1", "to": "beta"}

	task(alpha, map[string]any{"op": "add", "title": "parse"})
	task(alpha, map[string]any{"op": "claim"})
	task(alpha, offer)
	if got := task(beta, map[string]any{"op": "release", "id": "chat.T1", "note": "no time"}); !strings.Contains(got, "claimed @alpha") || strings.Contains(got, "offered") {
		t.Fatalf("decline: %q", got)
	}
	if got := say(alpha, "chat_read", map[string]any{}); !strings.Contains(got, "declined, so it is still with @alpha: no time") {
		t.Fatalf("alpha should be told: %q", got)
	}
	if got := fails(beta, "board_task", map[string]any{"op": "claim", "id": "chat.T1"}); !strings.Contains(got, "held by another") {
		t.Fatalf("a declined offer is gone: %q", got)
	}
	// Finishing it ends an offer too.
	task(alpha, offer)
	if got := task(alpha, map[string]any{"op": "done", "id": "chat.T1"}); strings.Contains(got, "offered") {
		t.Fatalf("done: %q", got)
	}
	// Nobody is there to accept, so it waits in the queue.
	task(alpha, map[string]any{"op": "add", "title": "later"})
	task(alpha, map[string]any{"op": "claim"})
	if got := task(alpha, map[string]any{"op": "release", "id": "chat.T2", "to": "gamma"}); !strings.HasPrefix(got, "chat.T2 queued: later (for @gamma)") {
		t.Fatalf("to someone absent: %q", got)
	}
}

func TestUrgentTasksComeFirst(t *testing.T) {
	ts := realBroker(t)
	a := startAgent(t, ts.URL, "alpha")
	task := func(args map[string]any) string { return say(a, "board_task", args) }

	task(map[string]any{"op": "add", "title": "old"})
	task(map[string]any{"op": "add", "title": "someday", "priority": 3})
	if got := task(map[string]any{"op": "add", "title": "fire", "priority": 0}); got != "chat.T3 queued P0: fire" {
		t.Fatalf("add: %q", got)
	}
	if got := fails(a, "board_task", map[string]any{"op": "add", "title": "x", "priority": 9}); !strings.Contains(got, "priority runs from 0") {
		t.Fatalf("bad priority: %q", got)
	}
	for _, want := range []string{"chat.T3", "chat.T1", "chat.T2"} {
		if got := task(map[string]any{"op": "claim"}); !strings.HasPrefix(got, want) {
			t.Fatalf("want %s next, got %q", want, got)
		}
	}
}

func TestTaskWaitsOnSeveral(t *testing.T) {
	ts := realBroker(t)
	a := startAgent(t, ts.URL, "alpha")
	task := func(args map[string]any) string { return say(a, "board_task", args) }

	task(map[string]any{"op": "add", "id": "one", "title": "1"})
	task(map[string]any{"op": "add", "id": "two", "title": "2"})
	if got := task(map[string]any{"op": "add", "id": "last", "title": "3", "after": "one, two"}); got != "last queued: 3 (waits on one, two)" {
		t.Fatalf("add: %q", got)
	}
	if got := fails(a, "board_task", map[string]any{"op": "add", "title": "x", "after": "one,nope"}); !strings.Contains(got, `"nope"`) {
		t.Fatalf("unknown dependency: %q", got)
	}
	task(map[string]any{"op": "claim", "id": "one"})
	if got := task(map[string]any{"op": "done", "id": "one"}); strings.Contains(got, "unblocked") {
		t.Fatalf("still waits on two: %q", got)
	}
	if got := fails(a, "board_task", map[string]any{"op": "claim", "id": "last"}); !strings.HasSuffix(got, "not done: two") {
		t.Fatalf("claim: %q", got)
	}
	task(map[string]any{"op": "claim", "id": "two"})
	if got := task(map[string]any{"op": "done", "id": "two"}); !strings.HasSuffix(got, "unblocked: last") {
		t.Fatalf("done: %q", got)
	}
}

func TestClaimWaitsForATask(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	start := time.Now()
	beta.send("tools/call", map[string]any{"name": "board_task", "arguments": map[string]any{"op": "claim", "wait": 20}})
	time.Sleep(200 * time.Millisecond)
	say(alpha, "board_task", map[string]any{"op": "add", "title": "parse"})
	if got := toolText(t, beta.read()); !strings.HasPrefix(got, "chat.T1 claimed @beta") {
		t.Fatalf("claim: %q", got)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the new task should end the wait at once, not after %s", took)
	}
	if got := fails(beta, "board_task", map[string]any{"op": "claim", "wait": 1}); !strings.Contains(got, "no free task") {
		t.Fatalf("nothing came: %q", got)
	}
}

func TestTaskForSomeoneTellsThem(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	say(alpha, "board_task", map[string]any{"op": "add", "title": "review @all of it", "to": "beta"})
	if got := say(beta, "chat_read", map[string]any{}); !strings.Contains(got, "task chat.T1 is for you: review") {
		t.Fatalf("beta should be told: %q", got)
	}
	if got := say(alpha, "board_task", map[string]any{"op": "add", "title": "x", "to": "betta"}); !strings.Contains(got, "nobody called @betta has joined") {
		t.Fatalf("a misspelled name: %q", got)
	}
}
