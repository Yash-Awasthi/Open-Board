package mcp_test

import (
	"strings"
	"testing"
)

func TestSenderLearnsWhetherAMessageWasRead(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startApp(t, ts.URL, "beta", "claude-code")
	ask := func(text string) string {
		return say(alpha, "chat_send", map[string]any{"to": "beta", "message": text, "wait": 1})
	}

	if got := ask("one"); !strings.HasSuffix(got, "no reply yet; @beta has not seen it yet") {
		t.Fatalf("unseen: %q", got)
	}
	say(beta, "board_status", map[string]any{}) // carries the count
	history := map[string]any{"limit": 5}
	if got := say(alpha, "chat_read", history); !strings.Contains(got, "(not read yet: #1 by @beta)") {
		t.Fatalf("history: %q", got)
	}
	waiting := alpha.begin("chat_send", map[string]any{"to": "beta", "message": "two", "wait": 2})
	say(beta, "board_status", map[string]any{})
	if got := answers(t, alpha, 1)[waiting]; !strings.HasSuffix(got, "@beta knows it has mail") {
		t.Fatalf("told: %q", got)
	}
	waiting = alpha.begin("chat_send", map[string]any{"to": "beta", "message": "three", "wait": 2})
	say(beta, "chat_read", map[string]any{})
	if got := answers(t, alpha, 1)[waiting]; !strings.HasSuffix(got, "@beta has read it") {
		t.Fatalf("read: %q", got)
	}
	if got := say(alpha, "chat_read", history); strings.Contains(got, "not read yet") {
		t.Fatalf("all is read: %q", got)
	}
}
