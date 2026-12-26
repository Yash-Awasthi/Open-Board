package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/ws"
)

// fakeSlack answers the Web API and keeps the socket on which it reports clicks.
type fakeSlack struct {
	mu      sync.Mutex
	posted  []string
	updated []string
	socket  net.Conn
	refuse  bool
}

func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") == "websocket" {
		conn, _, _ := w.(http.Hijacker).Hijack()
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nSec-WebSocket-Accept: %s\r\n\r\n", ws.AcceptKey(r.Header.Get("Sec-WebSocket-Key")))
		f.mu.Lock()
		f.socket = conn
		f.mu.Unlock()
		f.say(`{"type":"hello","connection_info":{"app_id":"A1"}}`)
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.TrimPrefix(r.URL.Path, "/") {
	case "auth.test":
		io.WriteString(w, `{"ok":true,"team_id":"T1"}`)
	case "conversations.open":
		io.WriteString(w, `{"ok":true,"channel":{"id":"D1"}}`)
	case "apps.connections.open":
		io.WriteString(w, `{"ok":true,"url":"wss://socket.test/link?ticket=1"}`)
	case "chat.postMessage":
		if f.refuse {
			io.WriteString(w, `{"ok":false,"error":"not_in_channel"}`)
			return
		}
		f.posted = append(f.posted, string(body))
		fmt.Fprintf(w, `{"ok":true,"ts":"%d.0"}`, len(f.posted))
	case "chat.update":
		f.updated = append(f.updated, string(body))
		io.WriteString(w, `{"ok":true}`)
	}
}

func (f *fakeSlack) say(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	frame := []byte{0x81, 126, byte(len(text) >> 8), byte(len(text))}
	_, _ = f.socket.Write(append(frame, text...))
}

// wait returns the n-th message of a list once it is there.
func (f *fakeSlack) wait(t *testing.T, list *[]string, n int) string {
	t.Helper()
	for range 300 {
		f.mu.Lock()
		if len(*list) >= n {
			defer f.mu.Unlock()
			return (*list)[n-1]
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("message %d did not come", n)
	return ""
}

func ref(t *testing.T, message string) string {
	t.Helper()
	_, after, ok := strings.Cut(message, `"value":"`)
	if !ok {
		t.Fatalf("no buttons in %s", message)
	}
	value, _, _ := strings.Cut(after, `"`)
	return value
}

// click is a press as Slack reports it; change makes it a wrong one.
func (f *fakeSlack) click(action, value, ts string, change ...string) {
	text := fmt.Sprintf(`{"type":"interactive","envelope_id":"e","payload":{"type":"block_actions","api_app_id":"A1","team":{"id":"T1"},`+
		`"user":{"id":"U0123"},"container":{"channel_id":"D1","message_ts":"%s"},"actions":[{"action_id":"%s","value":"%s"}]}}`, ts, action, value)
	f.say(strings.NewReplacer(change...).Replace(text))
}

func newDesk(t *testing.T) (*Desk, *fakeSlack, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "slack.json")
	data, _ := json.Marshal(Config{AppToken: "xapp-1", BotToken: "xoxb-1", User: "U0123", Projects: []string{dir}, HoldSeconds: 10})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := NewDesk(path, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeSlack{}
	ts := httptest.NewServer(fake)
	d.c.base = ts.URL + "/"
	d.c.dial = func(context.Context, string) (net.Conn, error) { return net.Dial("tcp", ts.Listener.Addr().String()) }
	d.logf = func(string, ...any) {}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-stopped; ts.CloseClientConnections(); ts.Close() })
	for range 300 {
		d.mu.Lock()
		ready := d.app != ""
		d.mu.Unlock()
		if ready {
			return d, fake, dir
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the desk did not connect")
	return nil, nil, ""
}

func ask(ctx context.Context, d *Desk, dir string) <-chan string {
	out := make(chan string, 1)
	go func() { out <- d.Ask(ctx, Request{App: "Codex", Folder: dir, Command: "go test ./..."}) }()
	return out
}

func TestOnlyTheRightClickDecides(t *testing.T) {
	d, fake, dir := newDesk(t)
	for n, tc := range []struct{ press, want, says string }{
		{pressAllow, Allow, "Allowed once"}, {pressDeny, Deny, "Denied"}, {pressApp, "", "Answer in Codex"},
	} {
		got := ask(context.Background(), d, dir)
		message := fake.wait(t, &fake.posted, n+1)
		if !strings.Contains(message, "go test ./...") || !strings.Contains(message, `"text":"`+preview+`"`) {
			t.Fatalf("message: %s", message)
		}
		value, ts := ref(t, message), fmt.Sprintf("%d.0", n+1)
		time.Sleep(50 * time.Millisecond) // until the answer of the post is read
		fake.click(pressAllow, value, ts, "U0123", "U9999")
		fake.click(pressAllow, value, ts, `"T1"`, `"T2"`)
		fake.click(pressAllow, value, ts, `"A1"`, `"A2"`)
		fake.click(pressAllow, value, ts, `"D1"`, `"D2"`)
		fake.click(pressAllow, value, "9.9")
		fake.click("something_else", value, ts)
		select {
		case answer := <-got:
			t.Fatalf("a wrong click decided: %q", answer)
		case <-time.After(100 * time.Millisecond):
		}
		fake.click(tc.press, value, ts)
		if answer := <-got; answer != tc.want {
			t.Fatalf("%s gave %q", tc.press, answer)
		}
		if last := fake.wait(t, &fake.updated, n+1); !strings.Contains(last, tc.says) || strings.Contains(last, "action_id") {
			t.Fatalf("afterwards: %s", last)
		}
	}
	fake.click(pressAllow, "from-an-earlier-broker", "7.0")
	if last := fake.wait(t, &fake.updated, 4); !strings.Contains(last, "no longer waits") {
		t.Fatalf("left over: %s", last)
	}
}

func TestTheAppAsksWhenSlackDoesNot(t *testing.T) {
	d, fake, dir := newDesk(t)
	for name, r := range map[string]Request{
		"another folder":    {Folder: filepath.Dir(dir), Command: "ls"},
		"hidden characters": {Folder: dir, Command: "ls \u202e"},
		"control":           {Folder: dir, Command: "ls\r"},
		"too long":          {Folder: dir, Command: strings.Repeat("x", maxCommand+1)},
		"empty":             {Folder: dir},
	} {
		if got := d.Ask(context.Background(), r); got != "" || len(fake.posted) != 0 {
			t.Errorf("%s: %q, %d messages", name, got, len(fake.posted))
		}
	}

	ctx, answeredInApp := context.WithCancel(context.Background())
	got := ask(ctx, d, dir)
	message := fake.wait(t, &fake.posted, 1)
	answeredInApp()
	if answer := <-got; answer != "" {
		t.Fatalf("after the app hung up: %q", answer)
	}
	fake.wait(t, &fake.updated, 1)
	fake.click(pressAllow, ref(t, message), "1.0") // must not reach the next question
	got = ask(context.Background(), d, dir)
	fake.wait(t, &fake.posted, 2)
	d.mu.Lock()
	d.now = func() time.Time { return time.Now().Add(time.Hour) }
	d.mu.Unlock()
	if answer := <-got; answer != "" {
		t.Fatalf("after it expired: %q", answer)
	}

	fake.mu.Lock()
	fake.refuse = true
	fake.mu.Unlock()
	if answer := <-ask(context.Background(), d, dir); answer != "" {
		t.Fatalf("when Slack refuses the message: %q", answer)
	}
	if err := os.Remove(d.path); err != nil {
		t.Fatal(err)
	}
	if d.current() {
		t.Fatal("deleting the file must end the approvals")
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "slack.json")
	if c, err := Load(path); c != nil || err != nil {
		t.Fatalf("without a file: %v %v", c, err)
	}
	good := map[string]any{"app_token": "xapp-1", "bot_token": "xoxb-secret", "user": "U0123", "projects": []string{dir}}
	for name, change := range map[string]map[string]any{
		"":         {},
		"app":      {"app_token": "xoxb-secret"},
		"user":     {"user": "someone"},
		"projects": {"projects": []string{}},
		"relative": {"projects": []string{"."}},
		"hold":     {"hold_seconds": 5},
		"typo":     {"usr": "xoxb-secret"},
	} {
		c := map[string]any{}
		for k, v := range good {
			c[k] = v
		}
		for k, v := range change {
			c[k] = v
		}
		data, _ := json.Marshal(c)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if (err == nil) != (name == "") || err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckSendsATestMessage(t *testing.T) {
	fake := &fakeSlack{}
	ts := httptest.NewServer(fake)
	defer ts.Close()
	defer ts.CloseClientConnections()
	c := newClient(&Config{User: "U0123"})
	c.base = ts.URL + "/"
	c.dial = func(context.Context, string) (net.Conn, error) { return net.Dial("tcp", ts.Listener.Addr().String()) }
	if err := check(context.Background(), c); err != nil || len(fake.posted) != 1 {
		t.Fatalf("%v, %d messages", err, len(fake.posted))
	}
	fake.refuse = true
	if err := check(context.Background(), c); err == nil || !strings.Contains(err.Error(), "not_in_channel") {
		t.Fatalf("refused: %v", err)
	}
}
