package mcp_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestReadingAndAnsweringFollowTheRoom(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")

	// A listener that names no room must hear mail in any of them.
	start := time.Now()
	beta.send("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"wait": 20}})
	time.Sleep(200 * time.Millisecond)
	say(alpha, "chat_send", map[string]any{"to": "beta", "message": "which port?", "room": "api"})
	if got := toolText(t, beta.read()); !strings.HasPrefix(got, "in api:\n") || !strings.Contains(got, "which port?") || time.Since(start) > 5*time.Second {
		t.Fatalf("after %s: %q", time.Since(start), got)
	}
	if got := say(beta, "chat_send", map[string]any{"to": "alpha", "message": "4100"}); got != "sent #2 in api" {
		t.Fatalf("the answer belongs in the room of the question: %q", got)
	}
	if got := say(alpha, "chat_read", map[string]any{"room": "api"}); !strings.Contains(got, "4100") {
		t.Fatalf("got %q", got)
	}
	// Mail at home goes first, and home needs no heading.
	say(alpha, "chat_send", map[string]any{"to": "beta", "message": "in the api", "room": "api"})
	say(alpha, "chat_send", map[string]any{"to": "beta", "message": "at home", "room": "chat"})
	if got := say(beta, "chat_read", nil); !strings.HasPrefix(got, "[#") || !strings.Contains(got, "at home") || !strings.Contains(got, "1 in api") {
		t.Fatalf("got %q", got)
	}
	if got := say(beta, "chat_send", map[string]any{"message": "hello all"}); !strings.HasPrefix(got, "sent #5") || strings.Contains(got, "in api\n") {
		t.Fatalf("got %q", got)
	}
}

func TestHistoryStartsAtTheLastSummary(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	post := func(text string) { say(alpha, "chat_send", map[string]any{"message": text}) }
	post("old talk")
	post("Summary of nothing in particular")
	post("summary: we chose SQLite")
	for i := range 5 {
		post(fmt.Sprintf("later %d", i))
	}
	got := say(beta, "chat_read", map[string]any{"limit": 30})
	if strings.Contains(got, "old talk") || strings.Contains(got, "in particular") || !strings.Contains(got, "chose SQLite") || !strings.Contains(got, "later 0") {
		t.Fatalf("got %q", got)
	}
	// A summary older than the messages asked for still comes first.
	got = say(beta, "chat_read", map[string]any{"limit": 2})
	if !strings.Contains(got, "chose SQLite") || strings.Contains(got, "later 2") || !strings.Contains(got, "later 4") {
		t.Fatalf("got %q", got)
	}
	if got = say(beta, "chat_read", map[string]any{"after": 1}); !strings.Contains(got, "in particular") {
		t.Fatalf("after should reach behind it: %q", got)
	}
}

func TestMailSkippedByASummaryStaysUnread(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startApp(t, ts.URL, "beta", "claude-code")
	say(alpha, "chat_send", map[string]any{"message": "summary: nothing yet"})
	say(alpha, "chat_send", map[string]any{"to": "beta", "message": "please answer"})
	for i := range 4 {
		say(alpha, "chat_send", map[string]any{"message": fmt.Sprintf("chatter %d", i)})
	}
	say(beta, "chat_read", map[string]any{"limit": 2})
	if got := say(beta, "chat_read", nil); !strings.Contains(got, "please answer") {
		t.Fatalf("a message that was not shown was marked read: %q", got)
	}
}

func TestRepeatedEmptyReadsAreDiscouraged(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	if got := say(beta, "chat_read", nil); got != "no new messages" {
		t.Fatalf("got %q", got)
	}
	if got := say(beta, "chat_read", nil); !strings.Contains(got, "stop checking") {
		t.Fatalf("got %q", got)
	}
	say(alpha, "chat_send", map[string]any{"to": "beta", "message": "hi"})
	say(beta, "chat_read", nil)
	if got := say(beta, "chat_read", nil); got != "no new messages" {
		t.Fatalf("got %q", got)
	}
}

func TestWritingToAClosedSessionNamesTheLiveOne(t *testing.T) {
	ts := realBroker(t)
	alpha := startAgent(t, ts.URL, "alpha")
	for _, body := range []string{`{"name":"codex","pid":2147483646}`, `{"name":"codex-2"}`, `{"name":"codex-cam"}`} {
		resp, err := http.Post(ts.URL+"/api/agents", "application/json", strings.NewReader(body))
		if err != nil || resp.StatusCode != http.StatusCreated {
			t.Fatalf("%v %v", resp, err)
		}
		resp.Body.Close()
	}
	if got := say(alpha, "chat_send", map[string]any{"to": "codex", "message": "hi"}); !strings.Contains(got, "@codex; running now: @codex-2") || strings.Contains(got, "cam") {
		t.Fatalf("got %q", got)
	}
}
