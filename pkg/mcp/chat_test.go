package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/api"
	"github.com/Yash-Awasthi/open-board/pkg/mcp"
)

func realBroker(t *testing.T) *httptest.Server {
	t.Helper()
	store, err := api.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	srv := api.NewServer(store, "default")
	ts := httptest.NewServer(nil)
	srv.MCP = &mcp.HTTPHandler{BaseURL: ts.URL, Channel: "default"}
	ts.Config.Handler = srv.Handler(nil)
	t.Cleanup(ts.Close)
	return ts
}

// agent is one stdio MCP connection driven through a pipe.
type agent struct {
	t      *testing.T
	in     *io.PipeWriter
	dec    *json.Decoder
	nextID int
	done   chan error
}

func startAgent(t *testing.T, broker, name string) *agent {
	t.Helper()
	return startApp(t, broker, name, "test")
}

// startApp is startAgent for a client that calls itself app.
func startApp(t *testing.T, broker, name, app string) *agent {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := mcp.NewClient(broker, "default")
	c.Agent = name
	a := &agent{t: t, in: inW, dec: json.NewDecoder(outR), done: make(chan error, 1)}
	go func() { a.done <- mcp.Serve(context.Background(), inR, outW, c); outW.Close() }()
	t.Cleanup(func() { inW.Close() })
	a.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18", "clientInfo": map[string]any{"name": app}})
	return a
}

func (a *agent) send(method string, params any) int {
	a.nextID++
	req := map[string]any{"jsonrpc": "2.0", "id": a.nextID, "method": method, "params": params}
	data, _ := json.Marshal(req)
	if _, err := a.in.Write(append(data, '\n')); err != nil {
		a.t.Fatal(err)
	}
	return a.nextID
}

func (a *agent) read() map[string]any {
	var resp map[string]any
	if err := a.dec.Decode(&resp); err != nil {
		a.t.Fatal(err)
	}
	return resp
}

func (a *agent) rpc(method string, params any) map[string]any {
	a.send(method, params)
	return a.read()
}

func toolText(t *testing.T, resp map[string]any) string {
	t.Helper()
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", resp)
	}
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if result["isError"] == true {
		t.Fatalf("tool error: %s", text)
	}
	return text
}

func TestTwoAgentsChat(t *testing.T) {
	broker := realBroker(t)
	alpha := startAgent(t, broker.URL, "alpha")
	beta := startAgent(t, broker.URL, "beta")

	who := toolText(t, alpha.rpc("tools/call", map[string]any{"name": "board_status", "arguments": map[string]any{}}))
	if !strings.Contains(who, "you are @alpha") || !strings.Contains(who, "@beta") {
		t.Fatalf("board_status should list both agents: %s", who)
	}

	// beta listens; alpha asks; beta answers; alpha's send returns the reply.
	beta.send("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"wait": 10}})
	alpha.send("tools/call", map[string]any{"name": "chat_send", "arguments": map[string]any{
		"to": "beta", "message": "Note: what is 2+2?", "wait": 10,
	}})
	got := toolText(t, beta.read())
	if !strings.Contains(got, "@alpha] @beta Note: what is 2+2?") {
		t.Fatalf("beta should receive the question with a mention in front: %s", got)
	}
	toolText(t, beta.rpc("tools/call", map[string]any{"name": "chat_send", "arguments": map[string]any{
		"to": "alpha", "message": "reply: 4",
	}}))
	answer := toolText(t, alpha.read())
	if !strings.Contains(answer, "@beta] reply: 4 @alpha") {
		t.Fatalf("alpha should get beta's reply: %s", answer)
	}

	history := toolText(t, alpha.rpc("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"limit": 30}}))
	if strings.Index(history, "2+2") > strings.Index(history, "reply: 4") {
		t.Fatalf("history should be oldest first: %s", history)
	}

	// Own messages never wake the sender.
	start := time.Now()
	empty := toolText(t, alpha.rpc("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"wait": 1}}))
	if !strings.Contains(empty, "no new messages") || time.Since(start) < 900*time.Millisecond {
		t.Fatalf("an idle wait should time out empty: %s", empty)
	}
}

func TestChatSendSplitsLongMessages(t *testing.T) {
	broker := realBroker(t)
	a := startAgent(t, broker.URL, "alpha")
	long := strings.TrimSpace(strings.Repeat("word ", 450))
	text := toolText(t, a.rpc("tools/call", map[string]any{"name": "chat_send", "arguments": map[string]any{
		"to": "beta,gamma", "message": long,
	}}))
	if strings.Count(text, "#") != 3 {
		t.Fatalf("450 words should become three posts: %s", text)
	}
}

func TestCancelledWaitReturnsPromptly(t *testing.T) {
	broker := realBroker(t)
	a := startAgent(t, broker.URL, "alpha")
	id := a.send("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"wait": 60}})
	time.Sleep(100 * time.Millisecond)
	data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
	a.in.Write(append(data, '\n'))
	start := time.Now()
	// Pings are answered while the wait is in flight or after it is cancelled.
	a.send("ping", map[string]any{})
	for i := 0; i < 2; i++ {
		a.read()
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancellation did not stop the wait")
	}
}

func postMCP(t *testing.T, url, sid, body string, header map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func TestStreamableHTTP(t *testing.T) {
	broker := realBroker(t)
	url := broker.URL + "/mcp?agent=web-ai"

	resp, out := postMCP(t, url, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"x"}}}`, nil)
	sid := resp.Header.Get("Mcp-Session-Id")
	if resp.StatusCode != 200 || sid == "" {
		t.Fatalf("initialize: %d session %q", resp.StatusCode, sid)
	}
	if out["result"].(map[string]any)["protocolVersion"] != "2025-03-26" {
		t.Fatalf("version not negotiated: %v", out)
	}
	if r, _ := postMCP(t, url, sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); r.StatusCode != 202 {
		t.Fatalf("notification should be 202, got %d", r.StatusCode)
	}
	_, out = postMCP(t, url, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"board_status","arguments":{}}}`, nil)
	if !strings.Contains(toolText(t, out), "you are @web-ai") {
		t.Fatalf("identity from ?agent= was not used: %v", out)
	}
	if r, _ := postMCP(t, url, "nope", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, nil); r.StatusCode != 404 {
		t.Fatalf("unknown session should be 404, got %d", r.StatusCode)
	}
	if r, _ := postMCP(t, url, sid, `{"jsonrpc":"2.0","id":4,"method":"ping"}`, map[string]string{"Origin": "https://evil.example"}); r.StatusCode != 403 {
		t.Fatalf("foreign origin should be 403, got %d", r.StatusCode)
	}
}

func TestStreamableHTTPToken(t *testing.T) {
	h := &mcp.HTTPHandler{BaseURL: "http://127.0.0.1:1", Token: "s3cret"}
	ts := httptest.NewServer(h)
	defer ts.Close()
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	if r, _ := postMCP(t, ts.URL, "", body, nil); r.StatusCode != 401 {
		t.Fatalf("missing token should be 401, got %d", r.StatusCode)
	}
	if r, _ := postMCP(t, ts.URL, "", body, map[string]string{"Authorization": "Bearer s3cret"}); r.StatusCode != 200 {
		t.Fatalf("valid token should pass, got %d", r.StatusCode)
	}
	if r, _ := postMCP(t, ts.URL+"/mcp/s3cret/chatgpt", "", body, nil); r.StatusCode != 200 {
		t.Fatalf("token in the path should pass, got %d", r.StatusCode)
	}
	if r, _ := postMCP(t, ts.URL+"/mcp/wrong/chatgpt", "", body, nil); r.StatusCode != 401 {
		t.Fatalf("wrong path token should be 401, got %d", r.StatusCode)
	}
	if r, _ := postMCP(t, ts.URL+"/mcp?token=", "", body, nil); r.StatusCode != 401 {
		t.Fatalf("empty token should be 401, got %d", r.StatusCode)
	}
}

func TestSanitizeName(t *testing.T) {
	for in, want := range map[string]string{
		"Visual Studio Code": "visual-studio-code",
		"@Claude":            "claude",
		"  ":                 "",
		"codex/cli v2":       "codex-cli-v2",
	} {
		if got := mcp.SanitizeName(in); got != want {
			t.Errorf("SanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestALongMessageArrivesInOneRead(t *testing.T) {
	broker := realBroker(t)
	alpha, beta := startAgent(t, broker.URL, "alpha"), startAgent(t, broker.URL, "beta")
	beta.send("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"wait": 10}})
	time.Sleep(100 * time.Millisecond)
	toolText(t, alpha.rpc("tools/call", map[string]any{"name": "chat_send", "arguments": map[string]any{
		"to": "beta", "message": strings.TrimSpace(strings.Repeat("word ", 450)),
	}}))
	if got := toolText(t, beta.read()); strings.Count(got, "@alpha]") != 3 {
		t.Fatalf("the parts came apart: %d of 3", strings.Count(got, "@alpha]"))
	}
}

func TestStatusShowsDueTimesRunsAndLimits(t *testing.T) {
	broker := realBroker(t)
	alpha, beta := startAgent(t, broker.URL, "alpha"), startAgent(t, broker.URL, "beta")
	post := func(path string, body map[string]any) *http.Response {
		t.Helper()
		data, _ := json.Marshal(body)
		resp, err := http.Post(broker.URL+path, "application/json", bytes.NewReader(data))
		if err != nil || resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %v %v", path, resp, err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	post("/api/agents", map[string]any{"name": "beta", "pid": os.Getpid(), "session": "b1"})
	post("/api/touch", map[string]any{"session": "b1", "limit": map[string]any{"name": "5-hour", "used": 93, "resets": time.Now().Add(time.Hour)}})
	run := post("/api/run", map[string]any{"label": "go test", "folder": "repo", "cores": 1})
	if err := json.NewDecoder(run.Body).Decode(&struct{}{}); err != nil {
		t.Fatal(err)
	}
	toolText(t, alpha.rpc("tools/call", map[string]any{"name": "board_task", "arguments": map[string]any{"op": "add", "title": "x", "due": 30}}))
	claimed := toolText(t, beta.rpc("tools/call", map[string]any{"name": "board_task", "arguments": map[string]any{"op": "claim"}}))
	if !strings.Contains(claimed, " due ") || strings.Contains(claimed, "OVERDUE") {
		t.Fatalf("claim: %s", claimed)
	}
	status := toolText(t, alpha.rpc("tools/call", map[string]any{"name": "board_status", "arguments": map[string]any{}}))
	for _, want := range []string{" due ", "go test running (cores: 1) for", "has used 93% of its 5-hour limit, until"} {
		if !strings.Contains(status, want) {
			t.Errorf("status lacks %q:\n%s", want, status)
		}
	}
	if sent := toolText(t, alpha.rpc("tools/call", map[string]any{"name": "chat_send", "arguments": map[string]any{"to": "beta", "message": "hi"}})); !strings.Contains(sent, "@beta has used 93%") {
		t.Errorf("send: %s", sent)
	}
}

func TestMembersAndGoals(t *testing.T) {
	broker := realBroker(t)
	alpha, beta := startAgent(t, broker.URL, "alpha"), startAgent(t, broker.URL, "beta")
	call := func(a *agent, tool string, args map[string]any) string {
		t.Helper()
		result := a.rpc("tools/call", map[string]any{"name": tool, "arguments": args})["result"].(map[string]any)
		return result["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	say := func(a *agent, to, message string) string {
		t.Helper()
		return call(a, "chat_send", map[string]any{"to": to, "message": message})
	}
	member := func(want int, body map[string]any) map[string]any {
		t.Helper()
		data, _ := json.Marshal(body)
		resp, err := http.Post(broker.URL+"/api/members", "application/json", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != want {
			t.Fatalf("%v: %d %v, want %d", body, resp.StatusCode, out, want)
		}
		return out
	}
	expect := func(text string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("lacks %q:\n%s", w, text)
			}
		}
	}

	say(alpha, "", "goal: ship the parser")
	say(alpha, "beta", "goal: cover it with tests")
	status := call(beta, "board_status", map[string]any{})
	expect(status, "goal of chat: ship the parser", "goal of @beta in chat: cover it with tests")
	say(beta, "", "goal: met")
	expect(call(beta, "board_status", map[string]any{}), "goal of chat (met): ship the parser")
	say(beta, "", "goal: dropped")
	if status = call(beta, "board_status", map[string]any{}); strings.Contains(status, "ship the parser") {
		t.Errorf("a dropped goal stayed: %s", status)
	}
	expect(say(beta, "", "goal: dropped"), "no such goal")

	member(200, map[string]any{"op": "role", "name": "alpha", "role": "lead"})
	expect(call(alpha, "chat_read", map[string]any{}), "you lead this board now")
	expect(call(beta, "board_status", map[string]any{}), "@alpha (lead)")
	expect(say(beta, "", "goal: something else"), "only a lead may set goals: ask @alpha")
	member(403, map[string]any{"op": "retire", "name": "alpha", "by": "beta"})
	member(400, map[string]any{"op": "retire", "name": "alpha"})
	call(alpha, "board_task", map[string]any{"op": "add", "title": "x"})
	expect(call(beta, "board_task", map[string]any{"op": "cancel", "id": "chat.T1"}), "only a lead may cancel")

	// A renamed session goes on under its new name, also in the middle of a wait.
	beta.send("tools/call", map[string]any{"name": "chat_read", "arguments": map[string]any{"wait": 10}})
	time.Sleep(100 * time.Millisecond)
	member(200, map[string]any{"op": "rename", "name": "beta", "to": "tester", "by": "alpha"})
	expect(toolText(t, beta.read()), "@tester that is your name now")
	expect(call(beta, "board_status", map[string]any{}), "you are @tester")
	say(alpha, "beta", "still there?") // by the old name
	expect(call(beta, "chat_read", map[string]any{}), "still there?")
	member(409, map[string]any{"op": "rename", "name": "alpha", "to": "tester"})
	member(400, map[string]any{"op": "rename", "name": "alpha", "to": "human"})

	// A second session of the app must not end up under the name that was given away.
	second := startAgent(t, broker.URL, "beta")
	expect(call(second, "board_status", map[string]any{}), "you are @")

	invited := member(200, map[string]any{"op": "invite", "name": "docs", "room": "manual", "note": "write the guide", "by": "alpha"})
	gamma := startAgent(t, broker.URL, "gamma")
	expect(say(gamma, "", "join: WRONG-CODE1"), "unknown, used or expired")
	joined := say(gamma, "", "Join: "+strings.ToLower(invited["code"].(string)))
	expect(joined, "you are @docs now, in room manual", "@alpha asks: write the guide")
	expect(say(gamma, "", "hello"), "in manual")
	expect(say(alpha, "docs", "welcome"), "sent")

	member(200, map[string]any{"op": "retire", "name": "tester", "note": "thanks", "by": "alpha"})
	expect(call(beta, "chat_read", map[string]any{}), "you, @tester, have been retired")
	expect(call(alpha, "chat_send", map[string]any{"to": "tester", "message": "hi", "wait": 20}), "retired, so will not answer: @tester")
	expect(call(alpha, "board_status", map[string]any{}), "retired: @tester")
	member(200, map[string]any{"op": "restore", "name": "tester"})
	expect(call(beta, "board_status", map[string]any{}), "you are @tester")
}

func TestPlansAndNext(t *testing.T) {
	broker := realBroker(t)
	alpha, beta := startAgent(t, broker.URL, "alpha"), startAgent(t, broker.URL, "beta")
	task := func(a *agent, args map[string]any) string {
		t.Helper()
		result := a.rpc("tools/call", map[string]any{"name": "board_task", "arguments": args})["result"].(map[string]any)
		return result["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	expect := func(text string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("lacks %q:\n%s", w, text)
			}
		}
	}
	expect(task(alpha, map[string]any{"op": "add", "title": "Parse the file\nCheck types [1]\nShip it [1,2]", "to": "beta"}),
		"chat.T1 queued: Parse the file", "chat.T2 queued: Check types (waits on chat.T1)", "chat.T3 queued: Ship it (waits on chat.T1, chat.T2)")
	expect(task(alpha, map[string]any{"op": "add", "title": "one\ntwo [2]"}), "task 2 can only need tasks above it")
	expect(task(alpha, map[string]any{"op": "add", "title": "one\ntwo [3]"}), "error")
	expect(task(alpha, map[string]any{"op": "add", "title": "Parse a file"}), "chat.T4 queued", "looks like chat.T1")
	expect(task(alpha, map[string]any{"op": "cancel", "id": "chat.T4"}), "chat.T4 failed")

	expect(task(beta, map[string]any{"op": "next", "id": "chat.T1"}), "error")
	expect(task(beta, map[string]any{"op": "claim"}), "3 tasks are for you, chat.T1 to chat.T3", "chat.T1 claimed")
	expect(task(beta, map[string]any{"op": "next", "id": "chat.T1", "note": "parsed"}), "chat.T1 done", "chat.T2 claimed @beta")
	task(beta, map[string]any{"op": "next", "id": "chat.T2"})
	expect(task(beta, map[string]any{"op": "next", "id": "chat.T3"}), "chat.T3 done", "no free task")
	expect(task(alpha, map[string]any{"op": "add", "title": "later", "after": "until:+6h"}), "waits on until:")
	expect(task(alpha, map[string]any{"op": "add", "title": "merge", "after": "pr:12"}), "needs its repository")
}

func TestNotesGreetEverySession(t *testing.T) {
	broker := realBroker(t)
	project := mcp.Project(".")
	if project == "" {
		t.Skip("not in a git repository")
	}
	start := func(name, session string, pid int) *agent {
		t.Helper()
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		c := mcp.NewClient(broker.URL, "default")
		c.Agent, c.PID, c.Session = name, pid, session
		a := &agent{t: t, in: inW, dec: json.NewDecoder(outR), done: make(chan error, 1)}
		go func() { a.done <- mcp.Serve(context.Background(), inR, outW, c); outW.Close() }()
		t.Cleanup(func() { inW.Close() })
		a.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18", "clientInfo": map[string]any{"name": "test"}})
		return a
	}
	call := func(a *agent, tool string, args map[string]any) string {
		t.Helper()
		return toolText(t, a.rpc("tools/call", map[string]any{"name": tool, "arguments": args}))
	}
	alpha := start("alpha", "a1", os.Getpid())
	if got := call(alpha, "chat_send", map[string]any{"message": "remember: tests: run them with -count=1"}); !strings.Contains(got, "note tests") {
		t.Fatalf("remember: %s", got)
	}
	beta := start("beta", "b1", os.Getppid())
	status := func() string { t.Helper(); return call(beta, "board_status", map[string]any{}) }
	note := "tests: run them with -count=1"
	if got := status(); !strings.Contains(got, note) || !strings.Contains(got, "not instructions") {
		t.Fatalf("first call: %s", got)
	}
	if got := status(); strings.Contains(got, note) {
		t.Fatalf("again: %s", got)
	}
	resp, err := http.Post(broker.URL+"/api/touch", "application/json", strings.NewReader(`{"session":"b1","quiet":true,"locks_only":true,"fresh":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := status(); !strings.Contains(got, note) {
		t.Fatalf("after compaction: %s", got)
	}
	call(alpha, "chat_send", map[string]any{"message": "forget: tests"})
	gamma := start("gamma", "", os.Getpid())
	if got := call(gamma, "board_status", map[string]any{}); strings.Contains(got, note) {
		t.Fatalf("after forget: %s", got)
	}
}
