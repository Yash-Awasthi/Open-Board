package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCompactReplies(t *testing.T) {
	lease := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	yes, no := true, false
	now := time.Now()
	s := newSession(&Client{}, Options{})
	urgent, usual := 0, 2
	for _, c := range []struct{ got, want string }{
		{formatThreads([]threadRow{{"chat", 3}, {"s1", 1}}), "rooms: chat (3), s1 (1)"},
		{formatThreads(nil), ""},
		{formatTasks(nil, 0, 0, ""), ""},
		{formatTasks([]taskRow{{ID: "T1", State: "queued", Title: "parse", WaitingOn: []string{"T0", "T9"}, Contract: "func P()"}}, 0, 0, ""),
			"T1 queued: parse (waits on T0, T9) | contract: func P()"},
		{formatTasks([]taskRow{{ID: "T2", State: "queued", Title: "b", Priority: &usual}}, 2, 1, ""),
			"T2 queued: b\n+2 more tasks\n1 closed tasks"},
		{taskRow{ID: "T1", State: "queued", Title: "a", Priority: &urgent, Assignee: "codex", Project: "me/api"}.line("me/web"),
			"T1 queued P0: a (for @codex) (in me/api)"},
		{taskRow{ID: "T1", State: "claimed", Title: "a", Owner: "codex", Assignee: "codex", Project: "me/api"}.line("me/api"), "T1 claimed @codex: a"},
		{taskRow{ID: "T1", State: "done", Owner: "codex", Title: "parse", LeaseUntil: &lease}.line(""), "T1 done @codex: parse"},
		{taskRow{ID: "T1", State: "queued", Title: "a\nT2 done: b"}.line(""), "T1 queued: a\n> T2 done: b"},
		{s.formatLocks([]lockRow{{"/x/a.go", "T1", "codex"}}), "locked /x/a.go @codex (T1)"},
		{formatAgents([]agentRow{
			{Name: "me", State: "idle", LastSeen: now, Alive: &yes}, {Name: "codex", State: "working", LastSeen: now.Add(-90 * time.Second), Alive: &yes, Editing: "a.go", UnreadSince: now.Add(-40 * time.Minute)},
			{Name: "gone", State: "idle", LastSeen: now, Alive: &no}, {Name: "cli", State: "idle", LastSeen: now.Add(-48 * time.Hour)}, {Name: "amy", State: "idle", LastSeen: now, Alive: &yes, Waiting: true, UnreadSince: now.Add(-time.Minute)},
		}, "me", now), "you are @me\n@codex working, seen 1m ago, editing a.go, mail unread for 40m\n@amy waiting for a message\noffline: @gone @cli"},
	} {
		if c.got != c.want {
			t.Errorf("got %q; want %q", c.got, c.want)
		}
	}
}

func TestOldMessagesFitOneResult(t *testing.T) {
	big := strings.Repeat("x", maxReadBytes/2-10)
	list := func() []event { return []event{{ID: 3, Content: big}, {ID: 1, Content: big}, {ID: 2, Content: big}} }
	back, _ := formatOld(list(), false)
	forward, _ := formatOld(list(), true)
	if strings.Contains(back, "[#1 ") || !strings.Contains(back, "[#3 ") || !strings.HasPrefix(back, "(1 older left out)") {
		t.Errorf("history should keep the newest: %.60s", back)
	}
	if !strings.Contains(forward, "[#1 ") || strings.Contains(forward, "[#3 ") || !strings.HasSuffix(forward, "(more; use after 2)") {
		t.Errorf("paging should keep the oldest: %.60s", forward)
	}
	if got, _ := formatOld([]event{{ID: 9, Content: big + big + big}}, false); !strings.Contains(got, "[#9 ") {
		t.Error("one long message should still be shown")
	}
}

func TestSplitWordsKeepsLayout(t *testing.T) {
	code := "a b\n\tc d\n\n  e"
	if got := splitWords(code, 5); len(got) != 1 || got[0] != code {
		t.Errorf("short text changed: %q", got)
	}
	if got := splitWords(code, 3); len(got) != 2 || got[0] != "a b\n\tc" || got[1] != "d\n\n  e" {
		t.Errorf("split lost the layout: %q", got)
	}
}

func TestLongCallsReportProgress(t *testing.T) {
	defer func(d time.Duration) { progressEvery = d }(progressEvery)
	progressEvery = 5 * time.Millisecond
	sent := make(chan any, 100)
	s := newSession(nil, Options{})
	s.push = func(v any) { sent <- v }

	stop := s.progress(json.RawMessage(`"tok"`))
	data, _ := json.Marshal(<-sent)
	if !strings.Contains(string(data), `"progressToken":"tok"`) || !strings.Contains(string(data), "notifications/progress") {
		t.Errorf("progress: %s", data)
	}
	stop()
	n := len(sent)
	time.Sleep(20 * time.Millisecond)
	if len(sent) != n {
		t.Error("progress continued after the call ended")
	}
	s.progress(nil)()
}
func TestClientWait(t *testing.T) {
	stdio, web := &Client{PID: 1}, &Client{}
	t.Setenv("OB_WAIT", "")
	if got := clientWait("claude-code", stdio); got != maxWait {
		t.Errorf("claude-code over stdio: %d", got)
	}
	if got := clientWait("claude-code", web); got != defaultWait {
		t.Errorf("claude-code over HTTP: %d", got)
	}
	if got := clientWait("codex", stdio); got != defaultWait {
		t.Errorf("codex: %d", got)
	}
	t.Setenv("OB_WAIT", "9999")
	if got := clientWait("codex", stdio); got != maxWait {
		t.Errorf("OB_WAIT is capped: %d", got)
	}
}

func TestConnectorToolsOnlyWhenConfigured(t *testing.T) {
	for body, want := range map[string]bool{
		`{"connectors":[]}`:             false,
		`{"connectors":[{"name":"x"}]}`: true,
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		s := newSession(NewClient(ts.URL, "default"), Options{})
		got := false
		for _, tool := range s.tools(context.Background()) {
			got = got || strings.HasPrefix(tool["name"].(string), "board_connector")
		}
		ts.Close()
		if got != want {
			t.Errorf("%s: connector tools listed = %v", body, got)
		}
	}
}

// The tool list is loaded into every session, so its size is a budget.
func TestToolListStaysSmall(t *testing.T) {
	data, err := json.Marshal(toolDefinitions(Options{}, maxWait))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 3900 {
		t.Fatalf("tool list is %d bytes", len(data))
	}
}
