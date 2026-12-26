package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/grammar"
	"github.com/Yash-Awasthi/open-board/pkg/slice"
)

// DefaultRoom is the thread chat tools use when none is given.
const DefaultRoom = "chat"

const (
	defaultWait = 50  // seconds; under the common 60s client tool timeout
	maxWait     = 290 // seconds; the broker caps a single long-poll at 300
)

// maxReadBytes keeps one inbox read under the clients' result limits.
const maxReadBytes = 12000

const moreUnread = "\n(more unread; call again)"

var quoteLines = strings.NewReplacer("\r\n", "\n> ", "\n", "\n> ", "\r", "\n> ", "\u2028", "\n> ", "\u2029", "\n> ")

func toolDefinitions(opts Options) []map[string]any {
	tool := func(name, description string, readOnly bool, props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		write := IsWrite(name)
		if write && opts.Approval != nil {
			props["confirm"] = map[string]any{
				"type":        "string",
				"description": "Token from the first call; omit to preview",
			}
		}
		return map[string]any{
			"name":        name,
			"description": description,
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": props,
				"required":   required,
			},
			"annotations": map[string]any{"readOnlyHint": readOnly && !write, "destructiveHint": write, "openWorldHint": name == "board_connector_call"},
		}
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	num := func(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }
	boolean := func(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
	room := str("default \"chat\"")

	return []map[string]any{
		tool("chat_who", "List who is on the board, and your own name.",
			true, map[string]any{}),
		tool("chat_send", "Message agents or people.",
			false, map[string]any{
				"to":      str("Name(s), comma separated, or all"),
				"message": str("Text"),
				"room":    room,
			}, "to", "message"),
		tool("chat_wait", "Block until someone mentions you. Use only when asked to listen.",
			false, map[string]any{
				"room":    room,
				"timeout": num(fmt.Sprintf("Seconds, max %d", maxWait)),
			}),
		tool("chat_ask", "Message one agent and wait for the reply.",
			false, map[string]any{
				"to":      str("Name"),
				"message": str("Question"),
				"room":    room,
				"timeout": num(fmt.Sprintf("Seconds, max %d", maxWait)),
			}, "to", "message"),
		tool("chat_history", "Read a room without marking it read.",
			true, map[string]any{
				"room":  room,
				"after": num("Only messages newer than this id"),
				"limit": num("Default 30, max 200"),
			}),
		tool("board_post", "Post to a thread, optionally starting with a status verb (working:, done:, stuck:, help:, review-ok:, review-fail:). 200-word cap.",
			false, map[string]any{
				"thread":  str("Thread"),
				"message": str("Text"),
			}, "thread", "message"),
		tool("board_inbox", "Read your unread mentions in a thread without waiting.",
			false, map[string]any{
				"thread": str("Thread"),
				"peek":   boolean("Keep them unread"),
			}, "thread"),
		tool("board_threads", "List threads.",
			true, map[string]any{}),
		tool("board_tasks", "List tasks.",
			true, map[string]any{
				"thread": str("Thread"),
				"state":  str("queued, claimed, working, done or failed"),
			}),
		tool("board_claim", "Claim a task under a lease.",
			false, map[string]any{
				"task_id": str("Task id"),
				"lease":   num("Seconds, 30-3600, default 300"),
			}, "task_id"),
		tool("board_done", "Complete a task you hold.",
			false, map[string]any{
				"task_id": str("Task id"),
				"summary": str("What changed"),
			}, "task_id"),
		tool("board_lock", "Lock a file before editing it.",
			false, map[string]any{
				"path": str("File path"),
				"task": str("Task id"),
			}, "path"),
		tool("board_unlock", "Release your file lock.",
			false, map[string]any{
				"path":  str("File path"),
				"force": boolean("Release anyone's lock; only if a human asks"),
			}, "path"),
		tool("board_slice", "Read part of a file by symbol or line range.",
			true, map[string]any{
				"path":   str("File path"),
				"target": str("Symbol, or lines such as 10-60"),
			}, "path"),
		tool("board_connectors", "List connectors (local MCP servers) and their tools.",
			true, map[string]any{
				"connector": str("Name, to list its tools"),
			}),
		tool("board_connector_call", "Call a connector tool.",
			false, map[string]any{
				"connector": str("Connector"),
				"tool":      str("Tool"),
				"arguments": map[string]any{"type": "object"},
				"thread":    str("Thread to note the call on"),
			}, "connector", "tool"),
	}
}

func decode(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func or(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return strings.TrimSpace(v)
}

func (s *session) callTool(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	c := s.c
	if c == nil {
		return "", fmt.Errorf("no broker configured")
	}
	if text, stop, err := gateWrite(name, raw, s.opts); stop {
		return text, err
	}
	me := s.me()
	q := url.Values{}
	get := func(path string) (string, error) {
		var out json.RawMessage
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		err := c.call(ctx, http.MethodGet, path, nil, &out)
		return pretty(out), err
	}
	send := func(method, path string, body map[string]any) (string, error) {
		body["channel"] = c.Channel
		var out json.RawMessage
		err := c.call(ctx, method, path, body, &out)
		return pretty(out), err
	}
	// render turns a broker reply into the short text the model reads.
	render := func(format func(json.RawMessage) (string, error), method, path string, body map[string]any) (string, error) {
		if body != nil {
			body["channel"] = c.Channel
		} else if len(q) > 0 {
			path += "?" + q.Encode()
		}
		var out json.RawMessage
		var payload any
		if body != nil {
			payload = body
		}
		if err := c.call(ctx, method, path, payload, &out); err != nil {
			return "", err
		}
		return format(out)
	}

	switch name {
	case "chat_who":
		return s.who(ctx)
	case "chat_send":
		var a struct{ To, Message, Room string }
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		ids, err := s.chatSend(ctx, or(a.Room, DefaultRoom), a.To, a.Message)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("sent as @%s to %s in %s (message %s)", me, a.To, or(a.Room, DefaultRoom), joinIDs(ids)), nil
	case "chat_wait":
		var a struct {
			Room    string
			Timeout float64
		}
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		room := or(a.Room, DefaultRoom)
		events, more, err := s.wait(ctx, room, s.waitSeconds(a.Timeout))
		if err != nil {
			return "", err
		}
		if len(events) == 0 {
			return fmt.Sprintf("no new messages for @%s in %s", me, room), nil
		}
		if more {
			return formatEvents(events) + moreUnread, nil
		}
		return formatEvents(events), nil
	case "chat_ask":
		var a struct {
			To, Message, Room string
			Timeout           float64
		}
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		room := or(a.Room, DefaultRoom)
		to := SanitizeName(a.To)
		if to == "" {
			return "", fmt.Errorf("to is required")
		}
		if _, err := s.chatSend(ctx, room, to, a.Message); err != nil {
			return "", err
		}
		deadline := time.Now().Add(time.Duration(s.waitSeconds(a.Timeout)) * time.Second)
		var got []event
		for {
			left := int(time.Until(deadline).Seconds())
			if left <= 0 {
				break
			}
			events, _, err := s.wait(ctx, room, left)
			if err != nil {
				if len(got) > 0 {
					break
				}
				return "", err
			}
			got = append(got, events...)
			if replied(events, to) {
				return formatEvents(got), nil
			}
		}
		if len(got) == 0 {
			return fmt.Sprintf("sent; no reply from @%s yet", to), nil
		}
		return formatEvents(got) + fmt.Sprintf("\n(no reply from @%s yet)", to), nil
	case "chat_history":
		var a struct {
			Room  string
			After int64
			Limit int
		}
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		if a.Limit <= 0 || a.Limit > 200 {
			a.Limit = 30
		}
		q.Set("thread", or(a.Room, DefaultRoom))
		q.Set("limit", fmt.Sprint(a.Limit))
		path := "/api/events/recent?"
		if a.After > 0 {
			path = "/api/events?"
			q.Set("after", fmt.Sprint(a.After))
		}
		var out struct {
			Events []event `json:"events"`
		}
		if err := c.call(ctx, http.MethodGet, path+q.Encode(), nil, &out); err != nil {
			return "", err
		}
		events := out.Events
		sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })
		if len(events) == 0 {
			return "the room is empty", nil
		}
		return formatEvents(events), nil

	case "board_post":
		var a struct{ Thread, Message, Actor string }
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		return render(formatPost, http.MethodPost, "/api/post", map[string]any{
			"thread": a.Thread, "actor": or(a.Actor, me), "content": a.Message,
		})
	case "board_inbox":
		var a struct {
			Agent, Thread string
			Peek          bool
		}
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		q.Set("agent", or(a.Agent, me))
		q.Set("thread", a.Thread)
		q.Set("peek", fmt.Sprint(a.Peek))
		q.Set("max_bytes", fmt.Sprint(maxReadBytes))
		return render(formatInbox, http.MethodGet, "/api/inbox", nil)
	case "board_threads":
		return render(formatThreads, http.MethodGet, "/api/threads", nil)
	case "board_tasks":
		var a struct{ Thread, State string }
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		if a.Thread != "" {
			q.Set("thread", a.Thread)
		}
		if a.State != "" {
			q.Set("state", a.State)
		}
		return render(formatTasks, http.MethodGet, "/api/tasks", nil)
	case "board_claim":
		var a struct {
			TaskID string `json:"task_id"`
			Agent  string
			Lease  int
		}
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		return render(formatTask, http.MethodPost, "/api/claim", map[string]any{
			"task_id": a.TaskID, "agent": or(a.Agent, me), "lease": a.Lease,
		})
	case "board_done":
		var a struct {
			TaskID  string `json:"task_id"`
			Agent   string
			Summary string
		}
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		return render(formatTask, http.MethodPost, "/api/done", map[string]any{
			"task_id": a.TaskID, "agent": or(a.Agent, me), "summary": a.Summary,
		})
	case "board_lock":
		var a struct{ Path, Task, Agent string }
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		if _, err := send(http.MethodPost, "/api/locks", map[string]any{
			"path": a.Path, "task": a.Task, "agent": or(a.Agent, me),
		}); err != nil {
			return "", err
		}
		return "locked " + a.Path, nil
	case "board_unlock":
		var a struct {
			Path, Agent string
			Force       bool
		}
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		q.Set("path", a.Path)
		q.Set("agent", or(a.Agent, me))
		q.Set("force", fmt.Sprint(a.Force))
		if err := c.call(ctx, http.MethodDelete, "/api/locks?"+q.Encode(), nil, nil); err != nil {
			return "", err
		}
		return "unlocked " + a.Path, nil
	case "board_slice":
		var a struct{ Path, Target string }
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		return slice.Extract(a.Path, a.Target)
	case "board_connectors":
		var a struct{ Connector string }
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		if a.Connector != "" {
			q.Set("name", a.Connector)
			return get("/api/connectors/tools")
		}
		return get("/api/connectors")
	case "board_connector_call":
		var a struct {
			Connector string
			Tool      string
			Arguments map[string]any
			Thread    string
		}
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		return send(http.MethodPost, "/api/connectors/call", map[string]any{
			"thread": a.Thread, "connector": a.Connector, "tool": a.Tool, "arguments": a.Arguments,
		})
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

type event struct {
	ID        int64     `json:"id"`
	Thread    string    `json:"thread"`
	ActorID   string    `json:"actor_id"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *session) who(ctx context.Context) (string, error) {
	var out struct {
		Agents []struct {
			Name     string    `json:"name"`
			State    string    `json:"state"`
			LastSeen time.Time `json:"last_seen"`
			Alive    *bool     `json:"alive,omitempty"`
		} `json:"agents"`
	}
	if err := s.c.call(ctx, http.MethodGet, "/api/agents", nil, &out); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "you are @%s\n", s.me())
	if len(out.Agents) == 0 {
		b.WriteString("nobody else has joined yet")
		return b.String(), nil
	}
	for _, a := range out.Agents {
		seen := "never"
		if !a.LastSeen.IsZero() {
			seen = time.Since(a.LastSeen).Round(time.Second).String() + " ago"
		}
		fmt.Fprintf(&b, "@%s  %s  last seen %s\n", a.Name, a.State, seen)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// chatSend posts message to recipients, splitting it under the word cap.
func (s *session) chatSend(ctx context.Context, room, to, message string) ([]int64, error) {
	var mentions []string
	for _, n := range strings.FieldsFunc(to, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		if n = SanitizeName(n); n != "" {
			mentions = append(mentions, "@"+n)
		}
	}
	if len(mentions) == 0 {
		return nil, fmt.Errorf("to is required: a name, several names, or all")
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return nil, fmt.Errorf("message is required")
	}
	var ids []int64
	for _, part := range splitWords(message, grammar.WordCap-len(mentions)-10) {
		var out struct {
			Event event `json:"event"`
		}
		err := s.c.call(ctx, http.MethodPost, "/api/post", map[string]any{
			"channel": s.c.Channel, "thread": room, "actor": s.me(), "content": addressed(part, mentions),
		}, &out)
		if err != nil {
			return ids, err
		}
		ids = append(ids, out.Event.ID)
	}
	return ids, nil
}

// addressed puts mentions where they keep the message valid: after a status
// verb, otherwise in front so a stray "word:" reads as prose.
func addressed(text string, mentions []string) string {
	var missing []string
	lower := strings.ToLower(text)
	for _, m := range mentions {
		if !strings.Contains(lower, m) {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 {
		return text
	}
	tag := strings.Join(missing, " ")
	if p, err := grammar.ParseAndValidate(text); err == nil && p.Verb != "note" {
		return text + " " + tag
	}
	return tag + " " + text
}

func splitWords(text string, max int) []string {
	words := strings.Fields(text)
	if len(words) <= max {
		return []string{text}
	}
	var parts []string
	for len(words) > 0 {
		n := min(max, len(words))
		parts = append(parts, strings.Join(words[:n], " "))
		words = words[n:]
	}
	return parts
}

// wait long-polls the inbox for messages from others, in slices the broker accepts.
func (s *session) wait(ctx context.Context, room string, seconds int) ([]event, bool, error) {
	q := url.Values{}
	q.Set("max_bytes", fmt.Sprint(maxReadBytes))
	q.Set("agent", s.me())
	q.Set("thread", room)
	q.Set("others", "1")
	q.Set("wait", fmt.Sprint(seconds))
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second+callTimeout)
	defer cancel()
	var out struct {
		Events []event `json:"events"`
		More   bool    `json:"more"`
	}
	if err := s.c.call(callCtx, http.MethodGet, "/api/inbox?"+q.Encode(), nil, &out); err != nil {
		return nil, false, err
	}
	return out.Events, out.More, nil
}

// unreadNotice tells a busy agent about mail without it having to check. It
// carries a count only, never message text.
func (s *session) unreadNotice(ctx context.Context) string {
	q := url.Values{"agent": {s.me()}, "thread": {DefaultRoom}, "others": {"1"}, "peek": {"1"}}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var out struct {
		Events []event `json:"events"`
	}
	if err := s.c.call(ctx, http.MethodGet, "/api/inbox?"+q.Encode(), nil, &out); err != nil || len(out.Events) == 0 {
		return ""
	}
	return fmt.Sprintf("\n---\nUnread: %d in %s. Call chat_wait to read.", len(out.Events), DefaultRoom)
}

func (s *session) waitSeconds(v float64) int {
	n := int(v)
	if n <= 0 {
		s.mu.Lock()
		n = s.defaultWait
		s.mu.Unlock()
	}
	if n <= 0 {
		n = defaultWait
	}
	return min(n, maxWait)
}

func replied(events []event, from string) bool {
	for _, e := range events {
		if from == "all" || strings.EqualFold(e.ActorID, from) {
			return true
		}
	}
	return false
}

func formatEvents(events []event) string {
	var b strings.Builder
	for i, e := range events {
		if i > 0 {
			b.WriteByte('\n')
		}
		// Continuation lines are quoted so a message cannot forge a header line.
		content := quoteLines.Replace(e.Content)
		fmt.Fprintf(&b, "[#%d %s @%s] %s", e.ID, e.CreatedAt.Local().Format("15:04:05"), e.ActorID, content)
	}
	return b.String()
}

func joinIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf("#%d", id)
	}
	return strings.Join(parts, ", ")
}

func pretty(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "ok"
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(data)
}
