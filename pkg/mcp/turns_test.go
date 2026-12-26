package mcp_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// answers reads n responses and returns their texts by request id.
func answers(t *testing.T, a *agent, n int) map[string]string {
	t.Helper()
	out := map[string]string{}
	for range n {
		resp := a.read()
		out[fmt.Sprint(resp["id"])] = toolText(t, resp)
	}
	return out
}

func (a *agent) begin(tool string, args map[string]any) string {
	id := a.send("tools/call", map[string]any{"name": tool, "arguments": args})
	time.Sleep(150 * time.Millisecond) // until it waits
	return fmt.Sprint(id)
}

func TestAnAbandonedWaitTakesNoMail(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")

	left := alpha.begin("chat_read", map[string]any{"wait": 60})
	alpha.begin("chat_read", map[string]any{"wait": 60, "room": "chat"})
	last := alpha.begin("chat_read", map[string]any{"wait": 60})
	say(beta, "chat_send", map[string]any{"to": "alpha", "message": "first"})
	got := answers(t, alpha, 3)
	if !strings.Contains(got[last], "first") {
		t.Fatalf("the newest wait should get it: %v", got)
	}
	if got[left] != "no new messages; a newer wait took over" {
		t.Fatalf("the oldest wait: %q", got[left])
	}
	say(beta, "chat_send", map[string]any{"to": "alpha", "message": "second"})
	if got := say(alpha, "chat_read", map[string]any{}); !strings.Contains(got, "second") {
		t.Fatalf("an old wait took the mail: %q", got)
	}
}

func TestParallelQuestionsBothGetTheirAnswer(t *testing.T) {
	ts := realBroker(t)
	alpha, beta, gamma := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta"), startAgent(t, ts.URL, "gamma")

	toBeta := alpha.begin("chat_send", map[string]any{"to": "beta", "message": "one?", "wait": 20})
	toGamma := alpha.begin("chat_send", map[string]any{"to": "gamma", "message": "two?", "wait": 20})
	say(beta, "chat_send", map[string]any{"to": "alpha", "message": "answer one"})
	say(gamma, "chat_send", map[string]any{"to": "alpha", "message": "answer two"})
	got := answers(t, alpha, 2)
	if !strings.Contains(got[toBeta], "answer one") || strings.Contains(got[toBeta], "answer two") || strings.Contains(got[toBeta], "no reply") {
		t.Errorf("the first question: %q", got[toBeta])
	}
	if !strings.Contains(got[toGamma], "answer two") {
		t.Errorf("the second question: %q", got[toGamma])
	}
}

func TestWaitsInDifferentRoomsDoNotMeet(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")

	one := alpha.begin("chat_read", map[string]any{"wait": 20, "room": "one"})
	two := alpha.begin("chat_read", map[string]any{"wait": 20, "room": "two"})
	for _, room := range []string{"one", "two"} {
		say(beta, "chat_send", map[string]any{"to": "alpha", "message": "in " + room, "room": room})
	}
	got := answers(t, alpha, 2)
	if !strings.Contains(got[one], "in one") || !strings.Contains(got[two], "in two") {
		t.Fatalf("each room's wait should get its own mail: %v", got)
	}
}
