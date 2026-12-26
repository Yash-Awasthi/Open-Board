package mcp_test

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestARepeatedSendPostsOnce(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	msg := map[string]any{"to": "beta", "message": "please review a.go"}

	if got := say(alpha, "chat_send", msg); !strings.HasPrefix(got, "sent #1") {
		t.Fatalf("first: %q", got)
	}
	if got := say(alpha, "chat_send", msg); !strings.HasPrefix(got, "already sent #1") {
		t.Fatalf("a retry: %q", got)
	}
	if got := say(beta, "chat_read", nil); strings.Count(got, "please review") != 1 {
		t.Fatalf("beta should read it once: %q", got)
	}
	// Once alpha has read an answer, the same words are a new message.
	say(beta, "chat_send", map[string]any{"to": "alpha", "message": "done"})
	if got := say(alpha, "chat_send", msg); !strings.HasPrefix(got, "already sent #1") {
		t.Fatalf("the answer is still unread: %q", got)
	}
	say(alpha, "chat_read", nil)
	if got := say(alpha, "chat_send", msg); !strings.HasPrefix(got, "sent #3") {
		t.Fatalf("after reading the answer: %q", got)
	}
}

func TestRepeatedTextInsideOneMessageIsKept(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	words := strings.TrimSpace(strings.Repeat("word ", 600))
	say(alpha, "chat_send", map[string]any{"to": "beta", "message": words})
	if got := say(beta, "chat_read", nil); strings.Count(got, "word") != 600 {
		t.Fatalf("beta got %d of 600 words", strings.Count(got, "word"))
	}
}

func TestSendingToYourself(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	if got := fails(alpha, "chat_send", map[string]any{"to": "alpha", "message": "hi", "wait": 30}); !strings.Contains(got, "you are @alpha") || !strings.Contains(got, "@beta") {
		t.Fatalf("got %q", got)
	}
	say(alpha, "chat_send", map[string]any{"to": "alpha, beta", "message": "hi both"})
	if got := say(beta, "chat_read", nil); !strings.Contains(got, "hi both") || strings.Contains(got, "@beta @alpha") {
		t.Fatalf("got %q", got)
	}
}

func TestReleaseEverything(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	dir := t.TempDir()
	a, b, c := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go"), filepath.Join(dir, "c.go")
	say(alpha, "board_lock", map[string]any{"paths": []string{a, b}})
	say(beta, "board_lock", map[string]any{"paths": c})

	if got := say(alpha, "board_lock", map[string]any{"release": true}); got != "released 2 locks" {
		t.Fatalf("got %q", got)
	}
	say(beta, "board_lock", map[string]any{"paths": a})
	if got := fails(alpha, "board_lock", map[string]any{"paths": c}); !strings.Contains(got, "beta") {
		t.Fatalf("another agent's lock must stay: %q", got)
	}
	if got := say(alpha, "board_lock", map[string]any{"release": true}); got != "you hold no locks" {
		t.Fatalf("got %q", got)
	}
}

func TestGlobLocksCoverTheFolder(t *testing.T) {
	ts := realBroker(t)
	alpha, beta := startAgent(t, ts.URL, "alpha"), startAgent(t, ts.URL, "beta")
	dir := t.TempDir()
	for _, glob := range []string{"**", "*", "**/*"} {
		say(alpha, "board_lock", map[string]any{"paths": dir + "/" + glob})
		if got := fails(beta, "board_lock", map[string]any{"paths": filepath.Join(dir, "a.go")}); !strings.Contains(got, "alpha") {
			t.Fatalf("%s: %q", glob, got)
		}
		say(alpha, "board_lock", map[string]any{"paths": dir + "/" + glob, "release": true})
	}
	if got := fails(alpha, "board_lock", map[string]any{"paths": dir + "/*.go"}); !strings.Contains(got, "lock the folder") {
		t.Fatalf("got %q", got)
	}
	say(alpha, "board_lock", map[string]any{"paths": filepath.Join(dir, "[slug]", "page.tsx")})
}
