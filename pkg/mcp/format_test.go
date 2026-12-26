package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompactReplies(t *testing.T) {
	for _, c := range []struct {
		format func(json.RawMessage) (string, error)
		in     string
		want   string
	}{
		{formatPost, `{"event":{"id":11},"warnings":[]}`, "sent #11"},
		{formatPost, `{"event":{"id":2},"warnings":["long"]}`, "sent #2\nwarning: long"},
		{formatInbox, `{"events":[]}`, "no new messages"},
		{formatThreads, `{"threads":[{"thread":"chat","events":3}]}`, "chat (3)"},
		{formatThreads, `{"threads":[]}`, "no threads"},
		{formatTasks, `{"tasks":[]}`, "no tasks"},
		{formatTasks, `{"tasks":[{"id":"T1","state":"queued","title":"parse","depends_on":"T0","contract_interface":"func P()"}]}`,
			"T1 queued: parse (after T0) | contract: func P()"},
		{formatTask, `{"task":{"id":"T1","state":"done","owner":"codex","title":"parse","lease_until":"2026-01-01T00:00:00Z"}}`,
			"T1 done @codex: parse"},
	} {
		got, err := c.format(json.RawMessage(c.in))
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.in, got, err, c.want)
		}
	}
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
	data, err := json.Marshal(toolDefinitions(Options{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 6000 {
		t.Fatalf("tool list is %d bytes", len(data))
	}
}
