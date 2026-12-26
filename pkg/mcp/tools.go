package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/Yash-Awasthi/open-board/pkg/grammar"
	"github.com/Yash-Awasthi/open-board/pkg/locks"
	"github.com/Yash-Awasthi/open-board/pkg/shellwrites"
	"github.com/Yash-Awasthi/open-board/pkg/slice"
)

// DefaultRoom is the thread chat tools use when none is given.
const DefaultRoom = "chat"

const (
	defaultWait = 50  // seconds; under the common 60s client tool timeout
	maxWait     = 290 // seconds; the broker caps a single long-poll at 300
)

// remoteLease is the seconds a client on HTTP holds a task. The board cannot see
// whether it still runs, so nothing renews the lease between its calls.
const remoteLease = 1800

// maxReadBytes keeps one inbox read under the clients' result limits.
const maxReadBytes = 12000

const moreUnread = "\n(more unread; call again)"

var lineBreaks = strings.NewReplacer("\r\n", "\n> ", "\n", "\n> ", "\r", "\n> ", "\v", "\n> ", "\f", "\n> ",
	"\u0085", "\n> ", "\u2028", "\n> ", "\u2029", "\n> ")

// quote makes stored text safe to show. Later lines are marked so they cannot
// pass for the board's own, and a run of characters that a person would not
// see, but a model would read, becomes one visible mark.
func quote(text string) string {
	text = lineBreaks.Replace(text)
	if !strings.ContainsFunc(text, hidden) {
		return text
	}
	var b strings.Builder
	inRun := false
	for _, r := range text {
		if !hidden(r) {
			b.WriteRune(r)
		} else if !inRun {
			b.WriteString("[hidden]")
		}
		inRun = hidden(r)
	}
	return b.String()
}

func hidden(r rune) bool {
	switch r {
	case '\n', '\t', '\u200c', '\u200d': // the joiners belong to emoji and scripts
		return false
	}
	return unicode.In(r, unicode.Cc, unicode.Cf) || r >= 0xE0100 && r <= 0xE01EF
}

// toolDefinitions lists the tools. A client pays for this text in every
// session, so related actions share one tool. maxWait is the longest block to
// advertise to this client.
func toolDefinitions(opts Options, maxWait int) []map[string]any {
	tool := func(name, description string, props map[string]any, required ...string) map[string]any {
		write := IsWrite(name)
		if write && opts.Approval != nil {
			props["confirm"] = map[string]any{
				"type":        "string",
				"description": "Token from the first call; omit to preview",
			}
		}
		// Only a connector can destroy something or leave this machine. Clients
		// ask the user before every call of a tool that claims either.
		outside := name == "board_connector_call"
		hints := map[string]any{"readOnlyHint": !write, "openWorldHint": outside}
		if write {
			hints["destructiveHint"] = outside // means nothing on a tool that only reads
		}
		schema := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			schema["required"] = required
		}
		return map[string]any{"name": name, "description": description, "inputSchema": schema, "annotations": hints}
	}
	plain := func(kind string) map[string]any { return map[string]any{"type": kind} }
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	num := func(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }
	room := str("Default chat")

	return []map[string]any{
		tool("chat_send", "Message agents or people. wait blocks for the reply.",
			map[string]any{
				"to":      str("Names, or all. Omit to post to the room"),
				"message": str("Text. Start with summary: or goal: to set the room's"),
				"room":    str("Default: last one read"),
				"wait":    num(fmt.Sprintf("Seconds, max %d", maxWait)),
			}, "message"),
		tool("chat_read", "Read your unread messages. wait blocks until one arrives; after, limit or search show old ones.",
			map[string]any{
				"room":   str("Default: any with mail"),
				"wait":   num(fmt.Sprintf("Seconds, max %d", maxWait)),
				"after":  num("Message id"),
				"limit":  num("Max 200, from the last summary"),
				"search": str("Find in any room"),
			}),
		tool("board_status", "Who is here, open tasks, file locks and rooms.",
			map[string]any{
				"room":  str("Only this room's tasks"),
				"state": str("queued, claimed, working, done or failed"),
			}),
		tool("board_task", "Tasks. claim without id takes a free one, next is done plus claim, reopen returns closed work.",
			map[string]any{
				"op":       map[string]any{"type": "string", "enum": []string{"add", "claim", "show", "working", "done", "next", "fail", "release", "reopen", "cancel"}},
				"id":       str("Task id"),
				"title":    str("For add. Many lines make a plan; [1,2] at the end needs those lines"),
				"room":     room,
				"after":    str("Ids it needs, or pr:12, run:123, until:+6h"),
				"contract": str("Interface to deliver"),
				"priority": num("0 urgent to 3, default 2"),
				"to":       str("Who does it"),
				"due":      num("Minutes allowed"),
				"note":     str("What changed or is left"),
				"wait":     num("For claim: seconds"),
			}, "op"),
		tool("board_lock", "Lock files, folders or a #name before use. release frees them; without paths, all yours.",
			map[string]any{
				"paths":   map[string]any{"type": "array", "items": plain("string")},
				"release": plain("boolean"),
				"wait":    num("Seconds, if held"),
				"task":    str("Task id; done frees its locks"),
			}),
		tool("board_slice", "Read parts of a file by symbol or line range.",
			map[string]any{
				"path":   plain("string"),
				"target": str("Such as Open,10-60"),
			}, "path"),
		tool("board_connectors", "List connectors (local MCP servers) and their tools.",
			map[string]any{
				"connector": str("Name, to list its tools"),
			}),
		tool("board_connector_call", "Call a connector tool.",
			map[string]any{
				"connector": plain("string"),
				"tool":      plain("string"),
				"arguments": plain("object"),
				"thread":    str("Room to note it in"),
			}, "connector", "tool"),
	}
}
func decode(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	// A misspelled argument would otherwise be dropped in silence: a wait that
	// never waits, a filter that never filters.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

func or(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return strings.TrimSpace(v)
}

// showsTask finds the one use of board_task that changes nothing.
func showsTask(name string, raw json.RawMessage) bool {
	var a struct{ Op string }
	return name == "board_task" && json.Unmarshal(raw, &a) == nil && a.Op == "show"
}

func (s *session) callTool(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	c := s.c
	if c == nil {
		return "", fmt.Errorf("no broker configured")
	}
	if err := s.standing(ctx); err != nil {
		return "", err
	}
	if !showsTask(name, raw) {
		if text, stop, err := gateWrite(name, raw, s.opts); stop {
			return text, err
		}
	}
	// confirm belongs to the approval step above, not to any tool.
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) == nil && args["confirm"] != nil {
		delete(args, "confirm")
		raw, _ = json.Marshal(args)
	}
	switch name {
	case "chat_send":
		return s.send(ctx, raw)
	case "chat_read":
		return s.read(ctx, raw)
	case "board_status":
		return s.status(ctx, raw)
	case "board_task":
		return s.task(ctx, raw)
	case "board_lock":
		return s.lock(ctx, raw)
	case "board_slice":
		if s.opts.Remote {
			return "", fmt.Errorf("board_slice works only for apps on the board's own machine")
		}
		var a struct{ Path, Target string }
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		var b strings.Builder
		for _, target := range strings.Split(a.Target, ",") {
			part, err := slice.Extract(shellwrites.Native(a.Path), target)
			if err != nil {
				return "", err
			}
			b.WriteString(part)
		}
		return b.String(), nil
	case "board_connectors":
		var a struct{ Connector string }
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		path := "/api/connectors"
		if a.Connector != "" {
			path += "/tools?" + url.Values{"name": {a.Connector}}.Encode()
		}
		var out json.RawMessage
		err := c.call(ctx, http.MethodGet, path, nil, &out)
		return pretty(out), err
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
		var out json.RawMessage
		err := c.call(ctx, http.MethodPost, "/api/connectors/call", map[string]any{
			"channel": c.Channel, "thread": a.Thread, "connector": a.Connector, "tool": a.Tool, "arguments": a.Arguments,
		}, &out)
		return pretty(out), err
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

func (s *session) send(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		To, Message, Room string
		Wait              float64
	}
	if err := decode(raw, &a); err != nil {
		return "", err
	}
	if code, ok := joinCode(a.Message); ok {
		return s.redeem(ctx, code)
	}
	room := or(a.Room, s.lastRoom())
	names := recipients(a.To)
	if slices.Contains(names, s.me()) {
		// Nobody reads their own mail. A second session of an app is often told
		// to write to the first by the name they share.
		if names = slices.DeleteFunc(names, func(n string) bool { return n == s.me() }); len(names) == 0 {
			return "", fmt.Errorf("you are @%s yourself%s", s.me(), s.whoIsHere(ctx))
		}
	}
	if a.Wait > 0 && len(names) == 0 {
		return "", fmt.Errorf("wait needs to")
	}
	posts, err := s.chatSend(ctx, room, names, a.Message)
	if err != nil {
		if len(posts.ids) > 0 {
			return "", fmt.Errorf("only %s was sent: %w", joinIDs(posts.ids), err)
		}
		return "", err
	}
	sent := "sent " + joinIDs(posts.ids)
	if posts.repeated {
		sent = "already " + sent
	}
	if room != DefaultRoom && a.Room == "" {
		sent += " in " + room
	}
	if posts.kept != "" {
		sent += "; note " + posts.kept
	}
	for _, w := range posts.warnings {
		sent += "\nwarning: " + w
	}
	// The message may mention others in passing; only its recipients matter.
	among := func(list []string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !slices.Contains(list, n) })
	}
	retired := among(posts.retired)
	if len(retired) > 0 {
		sent += "\nretired, so will not answer: @" + strings.Join(retired, " @")
	}
	away, unknown := among(posts.away), among(posts.unknown)
	away = slices.DeleteFunc(away, func(n string) bool { return slices.Contains(retired, n) })
	if quiet := among(posts.quiet); len(quiet) > 0 {
		sent += "\nhas old mail unread, so may be slow: @" + strings.Join(quiet, " @")
	}
	if asking := among(posts.asking); len(asking) > 0 {
		sent += "\nwaiting for its user, so may be slow: @" + strings.Join(asking, " @")
	}
	for _, n := range names {
		if l, ok := posts.limited[n]; ok {
			sent += fmt.Sprintf("\n@%s has used %s, and may stop answering", n, l)
		}
	}
	sent += s.unreached(ctx, away, unknown)
	// Nobody who is away can answer, so waiting for them only burns time.
	if a.Wait <= 0 || len(away)+len(unknown)+len(retired) == len(names) {
		return sent, nil
	}

	deadline := time.Now().Add(time.Duration(clampWait(a.Wait)) * time.Second)
	var got []event
	turn := s.beginTurn(ctx, room)
	defer s.endTurn(turn)
	for {
		left := int(math.Ceil(time.Until(deadline).Seconds()))
		if left <= 0 {
			break
		}
		events, _, more, err := s.waitTurn(ctx, turn, left)
		if errors.Is(err, errTakenOver) {
			// The newer call shows the rest.
			got = append(got, slices.DeleteFunc(slices.Clone(events), func(e event) bool { return !replied([]event{e}, names) })...)
			if len(got) == 0 {
				return sent + "; " + err.Error(), nil
			}
			break
		}
		if err != nil {
			if len(got) > 0 {
				break
			}
			return "", fmt.Errorf("%s, but waiting failed: %w", sent, err)
		}
		if got = append(got, events...); len(got) > 0 {
			s.setRoom(room)
		}
		if replied(events, names) {
			if more {
				return formatEvents(got) + moreUnread, nil
			}
			return formatEvents(got), nil
		}
		if more {
			// Reading on would outgrow one result; the rest stays unread.
			return formatEvents(got) + moreUnread, nil
		}
	}
	if len(got) == 0 {
		return sent + "; no reply yet" + s.seenBy(ctx, room, names, posts.ids), nil
	}
	if replied(got, names) {
		return formatEvents(got), nil
	}
	return formatEvents(got) + "\n(no reply from @" + strings.Join(names, ", @") + " yet)", nil
}

// unreached warns about recipients who are not running or never joined.
func (s *session) unreached(ctx context.Context, away, unknown []string) (text string) {
	if len(away) > 0 {
		text += "\nnot here now, will read it later: @" + strings.Join(away, " @") + s.namesakes(ctx, away)
	}
	if len(unknown) > 0 {
		text += "\nnobody called @" + strings.Join(unknown, " or @") + " has joined" + s.whoIsHere(ctx)
	}
	return text
}

func (s *session) read(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Room  string
		Wait  float64
		After int64
		Limit int

		Search string
	}
	if err := decode(raw, &a); err != nil {
		return "", err
	}
	if a.Search != "" {
		return s.search(ctx, a.Search, a.Limit)
	}
	if a.After > 0 || a.Limit > 0 {
		return s.history(ctx, or(a.Room, s.lastRoom()), a.After, a.Limit)
	}
	wait := s.wait
	if a.Wait > 0 {
		turn := s.beginTurn(ctx, strings.TrimSpace(a.Room))
		defer s.endTurn(turn)
		wait = func(ctx context.Context, _ string, seconds int) ([]event, string, bool, error) {
			return s.waitTurn(ctx, turn, seconds)
		}
	}
	events, room, more, err := wait(ctx, strings.TrimSpace(a.Room), clampWait(a.Wait))
	if errors.Is(err, errTakenOver) {
		return "no new messages; " + err.Error(), nil
	}
	if err != nil {
		return "", err
	}
	if len(events) == 0 {
		text := "no new messages"
		if a.Room != "" {
			text += " in " + room
		}
		if a.Wait > 0 {
			text += s.othersWaiting(ctx)
		} else if s.emptyReads(1) > 1 {
			text += "; you will be told when mail comes, so stop checking"
		}
		return text, nil
	}
	s.emptyReads(0)
	s.setRoom(room)
	text := formatEvents(events)
	if a.Room == "" && room != DefaultRoom {
		text = "in " + room + ":\n" + text
	}
	if more {
		text += moreUnread
	}
	return text, nil
}

func (s *session) lastRoom() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return or(s.room, DefaultRoom)
}

func (s *session) setRoom(room string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.room = room
}

// emptyReads adds n to the count of fruitless reads, or with 0 starts it afresh.
func (s *session) emptyReads(n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.empty += n; n == 0 {
		s.empty = 0
	}
	return s.empty
}

func (s *session) history(ctx context.Context, room string, after int64, limit int) (string, error) {
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	q := url.Values{"thread": {room}, "limit": {fmt.Sprint(limit)}}
	path := "/api/events/recent?"
	if after > 0 {
		path = "/api/events?"
		q.Set("after", fmt.Sprint(after))
	} else {
		q.Set("summary", "1")
	}
	var out struct {
		Events  []event `json:"events"`
		Summary int64   `json:"summary"`
	}
	if err := s.c.call(ctx, http.MethodGet, path+q.Encode(), nil, &out); err != nil {
		return "", err
	}
	if len(out.Events) == 0 {
		return "nothing in " + room, nil
	}
	text, shown := formatOld(out.Events, after > 0)
	text += s.notReadYet(ctx, room, shown)
	s.setRoom(room)
	from := shown[0].ID
	if from == out.Summary && len(shown) > 1 {
		from = shown[1].ID // messages may be missing between the two
	}
	if out.Summary > 0 {
		text += "\n(from the last summary; after 1 shows older)"
	}
	// Best effort: at worst the agent is shown these again.
	_ = s.c.call(ctx, http.MethodPost, "/api/ack", map[string]any{
		"channel": s.c.Channel, "agent": s.me(), "thread": room, "from": from, "cursor": shown[len(shown)-1].ID,
	}, nil)
	return text, nil
}

func (s *session) search(ctx context.Context, text string, limit int) (string, error) {
	if limit <= 0 || limit > 200 {
		limit = 10
	}
	var out struct {
		Events []event `json:"events"`
	}
	q := url.Values{"q": {text}, "limit": {fmt.Sprint(limit)}}
	if err := s.c.call(ctx, http.MethodGet, "/api/search?"+q.Encode(), nil, &out); err != nil {
		return "", err
	}
	if len(out.Events) == 0 {
		return "nothing found", nil
	}
	for i := range out.Events {
		out.Events[i].ActorID += " in " + out.Events[i].Thread
	}
	found, _ := formatOld(out.Events, false)
	return found, nil
}

// formatOld shows past messages oldest first, dropping what would outgrow one
// result: the latest when paging forward, otherwise the oldest. It also returns
// the messages it kept.
func formatOld(events []event, forward bool) (string, []event) {
	sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })
	size, n := 0, len(events)
	for i := range events {
		e := events[i]
		if !forward {
			e = events[len(events)-1-i]
		}
		if size += len(e.Content); size > maxReadBytes && i > 0 {
			n = i
			break
		}
	}
	switch {
	case n == len(events):
		return formatEvents(events), events
	case forward:
		return formatEvents(events[:n]) + fmt.Sprintf("\n(more; use after %d)", events[n-1].ID), events[:n]
	}
	kept := events[len(events)-n:]
	return fmt.Sprintf("(%d older left out)\n", len(events)-n) + formatEvents(kept), kept
}

// namesakes points from a closed session to a live one of the same app.
func (s *session) namesakes(ctx context.Context, away []string) string {
	var out struct {
		Agents []agentRow `json:"agents"`
	}
	if s.c.call(ctx, http.MethodGet, "/api/agents", nil, &out) != nil {
		return ""
	}
	base := func(name string) string {
		if i := strings.LastIndexByte(name, '-'); i > 0 && strings.Trim(name[i+1:], "0123456789") == "" {
			return name[:i]
		}
		return name
	}
	var names []string
	for _, a := range out.Agents {
		same := slices.ContainsFunc(away, func(n string) bool { return base(n) == base(a.Name) && n != a.Name })
		if same && a.Name != s.me() && a.here(time.Now()) && len(names) < 10 {
			names = append(names, "@"+a.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "; running now: " + strings.Join(names, " ")
}

// whoIsHere lists the reachable agents, to put a misspelled name right.
func (s *session) whoIsHere(ctx context.Context) string {
	var out struct {
		Agents []agentRow `json:"agents"`
	}
	if s.c.call(ctx, http.MethodGet, "/api/agents", nil, &out) != nil {
		return ""
	}
	var names []string
	for _, a := range out.Agents {
		if a.Name != s.me() && a.here(time.Now()) && len(names) < 10 {
			names = append(names, "@"+a.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "; here: " + strings.Join(names, " ")
}

// othersWaiting points out that silence may last: agents that all wait for each
// other never speak.
func (s *session) othersWaiting(ctx context.Context) string {
	var out struct {
		Agents []agentRow `json:"agents"`
	}
	if s.c.call(ctx, http.MethodGet, "/api/agents", nil, &out) != nil {
		return ""
	}
	var names []string
	for _, a := range out.Agents {
		if a.Waiting && a.Name != s.me() {
			names = append(names, "@"+a.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "; also waiting: " + strings.Join(names, " ")
}

func (s *session) status(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct{ Room, State string }
	if err := decode(raw, &a); err != nil {
		return "", err
	}
	var out struct {
		Agents  []agentRow  `json:"agents"`
		Tasks   []taskRow   `json:"tasks"`
		More    int         `json:"more"`
		Closed  int         `json:"closed"`
		Paused  bool        `json:"paused"`
		Locks   []lockRow   `json:"locks"`
		Threads []threadRow `json:"threads"`
		Runs    []runRow    `json:"runs"`
		Goals   []goalRow   `json:"goals"`
	}
	q := url.Values{"state": {or(a.State, "open")}, "limit": {fmt.Sprint(maxTaskLines)}}
	if a.Room != "" {
		q.Set("thread", a.Room)
	}
	for _, path := range []string{"/api/agents", "/api/tasks?" + q.Encode(), "/api/locks", "/api/threads"} {
		if err := s.c.call(ctx, http.MethodGet, path, nil, &out); err != nil {
			return "", err
		}
	}
	for _, t := range out.Tasks {
		s.saw(t)
	}
	parts := []string{formatAgents(out.Agents, s.me(), time.Now())}
	if out.Paused {
		parts = append(parts, "board paused: no task is handed out")
	}
	for _, part := range []string{formatGoals(out.Goals, a.Room), formatTasks(out.Tasks, out.More, out.Closed, s.project()), s.formatLocks(out.Locks), formatRuns(out.Runs), formatThreads(out.Threads)} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n"), nil
}

type taskReply struct {
	Task      taskRow   `json:"task"`
	Unblocked []string  `json:"unblocked"`
	Notes     []event   `json:"notes"`
	Away      []string  `json:"away"`
	Unknown   []string  `json:"unknown"`
	Similar   []taskRow `json:"similar"`
	Tasks     []taskRow `json:"tasks"`
	Checking  string    `json:"checking"`
}

func (s *session) task(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Op, ID, Title, Room, After, Contract, Note, To string

		Lease    int
		Due      int
		Priority *int
		Wait     float64
	}
	if err := decode(raw, &a); err != nil {
		return "", err
	}
	if a.ID == "" && a.Op != "add" && a.Op != "claim" {
		return "", fmt.Errorf("%s needs id", or(a.Op, "op"))
	}
	var out taskReply
	// reply describes the task that a call returned, and all that came with it.
	reply := func() string {
		s.saw(out.Task)
		text := out.Task.line(s.project())
		for _, t := range out.Similar {
			text += "\nlooks like " + t.line(s.project()) + "; cancel this one if it is the same"
		}
		if out.Checking != "" {
			text += "\ndone once `" + out.Checking + "` passes; you hear if it does not"
		}
		if len(out.Unblocked) > 0 {
			text += "\nunblocked: " + strings.Join(out.Unblocked, ", ")
		}
		if len(out.Notes) > 0 {
			notes, _ := formatOld(out.Notes, false)
			text += "\n" + notes
		}
		return text + s.unreached(ctx, out.Away, out.Unknown)
	}
	post := func(path string, body map[string]any) (string, error) {
		body["channel"] = s.c.Channel
		if err := s.c.call(ctx, http.MethodPost, path, body, &out); err != nil {
			return "", err
		}
		return reply(), nil
	}
	get := func() error {
		return s.c.call(ctx, http.MethodGet, "/api/tasks/get?"+url.Values{"id": {a.ID}}.Encode(), nil, &out)
	}
	claim := func(id string) (string, error) {
		if a.Lease == 0 && s.c.PID == 0 {
			a.Lease = remoteLease
		}
		wait := clampWait(a.Wait)
		callCtx, cancel := context.WithTimeout(ctx, time.Duration(wait)*time.Second+callTimeout)
		defer cancel()
		ctx = callCtx
		return post("/api/claim", map[string]any{
			"task_id": id, "next": id == "", "thread": a.Room, "agent": s.me(), "lease": a.Lease,
			"project": s.project(), "wait": wait,
		})
	}
	switch a.Op {
	case "add":
		if plan := planLines(a.Title); len(plan) > 1 {
			if a.ID != "" || a.Contract != "" {
				return "", fmt.Errorf("a plan takes no id or contract")
			}
			err := s.c.call(ctx, http.MethodPost, "/api/tasks/plan", map[string]any{
				"thread": or(a.Room, DefaultRoom), "depends_on": a.After, "priority": a.Priority, "for": SanitizeName(a.To),
				"by": s.me(), "project": s.project(), "due": a.Due, "tasks": plan,
			}, &out)
			if err != nil {
				return "", err
			}
			for _, t := range out.Tasks {
				s.saw(t)
			}
			return formatTasks(out.Tasks, 0, 0, s.project()) + s.unreached(ctx, out.Away, out.Unknown), nil
		}
		return post("/api/tasks", map[string]any{
			"thread": or(a.Room, DefaultRoom), "id": a.ID, "title": a.Title, "contract": a.Contract, "depends_on": a.After,
			"priority": a.Priority, "for": SanitizeName(a.To), "by": s.me(), "project": s.project(), "due": a.Due,
		})
	case "claim":
		return claim(a.ID)
	case "next":
		finished, err := post("/api/done", map[string]any{"task_id": a.ID, "agent": s.me(), "summary": a.Note})
		if err != nil {
			return "", err
		}
		out = taskReply{}
		next, err := claim("")
		if err != nil {
			next = err.Error()
		}
		return finished + "\n" + next, nil
	case "show":
		if err := get(); err != nil {
			return "", err
		}
		return reply(), nil
	case "release", "reopen", "cancel":
		last := s.forget(a.ID)
		if (a.Op == "reopen") != (last.State == "done" || last.State == "failed") {
			last.Version = 0 // it changed as this one expects, which news in chat may have told
		}
		return post("/api/tasks/"+a.Op, map[string]any{
			"task_id": a.ID, "agent": s.me(), "for": SanitizeName(a.To), "note": a.Note, "version": last.Version,
		})
	case "done":
		return post("/api/done", map[string]any{"task_id": a.ID, "agent": s.me(), "summary": a.Note})
	case "working", "fail":
		s.forget(a.ID)
		if err := get(); err != nil {
			return "", err
		}
		verb := map[string]string{"working": "working", "fail": "failed"}[a.Op]
		reply, err := s.post(ctx, out.Task.Thread, strings.TrimSpace(verb+": "+a.ID+" "+a.Note), false)
		if err != nil {
			return "", err
		}
		if len(reply.Warnings) > 0 {
			return "", fmt.Errorf("%s", strings.Join(reply.Warnings, "; "))
		}
		return a.ID + " " + verb, nil
	default:
		return "", fmt.Errorf("op must be add, claim, show, working, done, next, fail, release, reopen or cancel")
	}
}

func (s *session) saw(t taskRow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[t.ID] = t
}

// forget returns a task as last shown. Deciding on it uses that up, so repeating
// a refused decision goes through.
func (s *session) forget(id string) taskRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.seen[id]
	delete(s.seen, id)
	return t
}

func (s *session) lock(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Paths   pathList
		Release bool
		Task    string
		Wait    float64
	}
	if err := decode(raw, &a); err != nil {
		return "", err
	}
	if len(a.Paths) == 0 && !a.Release {
		return "", fmt.Errorf("paths is required")
	}
	if len(a.Paths) == 0 {
		var out struct{ Released int }
		q := url.Values{"agent": {s.me()}, "all": {"1"}}
		if err := s.c.call(ctx, http.MethodDelete, "/api/locks?"+q.Encode(), nil, &out); err != nil {
			return "", err
		}
		switch out.Released {
		case 0:
			return "you hold no locks", nil
		case 1:
			return "released 1 lock", nil
		}
		return fmt.Sprintf("released %d locks", out.Released), nil
	}
	deadline := time.Now().Add(time.Duration(clampWait(a.Wait)) * time.Second)
	if a.Wait > 0 {
		// Everyone waiting in the same order cannot block each other in a circle.
		slices.Sort(a.Paths)
	}
	var ok, failed []string
	for _, path := range a.Paths {
		full := s.absPath(path)
		var err error
		if a.Release {
			q := url.Values{"path": {full}, "agent": {s.me()}}
			err = s.c.call(ctx, http.MethodDelete, "/api/locks?"+q.Encode(), nil, nil)
		} else {
			left := max(0, time.Until(deadline))
			callCtx, cancel := context.WithTimeout(ctx, left+callTimeout)
			err = s.c.call(callCtx, http.MethodPost, "/api/locks", map[string]any{
				"channel": s.c.Channel, "path": full, "task": a.Task, "agent": s.me(), "wait": int(math.Ceil(left.Seconds())),
			}, nil)
			cancel()
		}
		if err != nil {
			failed = append(failed, path+": "+err.Error())
			continue
		}
		ok = append(ok, path)
	}
	verb := "locked "
	if a.Release {
		verb = "released "
	}
	if len(failed) == 0 {
		return verb + strings.Join(ok, ", "), nil
	}
	text := strings.Join(failed, "\n")
	if len(ok) > 0 {
		text = verb + strings.Join(ok, ", ") + "\nnot " + text
	}
	return "", fmt.Errorf("%s", text)
}

// absPath resolves a path where the client works. The broker runs in another
// folder, so sending it a relative path would lock the wrong file. A remote
// client's folder is unknown; its paths go through as they are.
func (s *session) absPath(path string) string {
	if s.c.PID == 0 || locks.IsName(path) {
		return path
	}
	if abs, err := filepath.Abs(shellwrites.Native(path)); err == nil {
		return abs
	}
	return path
}

// pathList also accepts the bare string models sometimes send for one path.
type pathList []string

func (p *pathList) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*p = pathList{one}
		return nil
	}
	return json.Unmarshal(data, (*[]string)(p))
}

type event struct {
	ID        int64     `json:"id"`
	Thread    string    `json:"thread"`
	ActorID   string    `json:"actor_id"`
	Content   string    `json:"content"`
	Mentions  []string  `json:"mentions"`
	CreatedAt time.Time `json:"created_at"`
}

// recipients turns "codex, @claude" into board names.
func recipients(to string) []string {
	var names []string
	for _, n := range strings.FieldsFunc(to, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		if n = SanitizeName(n); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// chatSend posts message to names, or to the room when there are none,
// splitting it under the word cap.
func (s *session) chatSend(ctx context.Context, room string, names []string, message string) (sent posted, err error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return sent, fmt.Errorf("message is required")
	}
	mentions := make([]string, len(names))
	for i, n := range names {
		mentions[i] = "@" + n
	}
	parts := splitWords(message, grammar.WordCap-len(mentions)-10)
	sent.repeated = true
	for i, part := range parts {
		// Two equal parts of one message are not a retry.
		once := !slices.Contains(parts[:i], part)
		reply, err := s.post(ctx, room, addressed(part, mentions, i == 0), once)
		if err != nil {
			return sent, err
		}
		sent.repeated = sent.repeated && reply.Repeated
		sent.ids, sent.warnings = append(sent.ids, reply.Event.ID), append(sent.warnings, reply.Warnings...)
		sent.away, sent.unknown, sent.quiet, sent.asking = reply.Away, reply.Unknown, reply.Quiet, reply.Asking
		sent.limited, sent.retired, sent.kept = reply.Limited, reply.Retired, reply.Kept
	}
	return sent, nil
}

type posted struct {
	ids      []int64
	warnings []string
	away     []string
	unknown  []string
	quiet    []string
	asking   []string
	limited  map[string]usageLimit
	retired  []string
	kept     string // under which name a note was stored or removed
	repeated bool   // every part had been posted before
}

type postReply struct {
	Repeated bool     `json:"repeated"`
	Kept     string   `json:"kept"`
	Event    event    `json:"event"`
	Warnings []string `json:"warnings"`
	Away     []string `json:"away"`
	Unknown  []string `json:"unknown"`
	Quiet    []string `json:"quiet"`
	Asking   []string `json:"asking"`

	Limited map[string]usageLimit `json:"limited"`
	Retired []string              `json:"retired"`
}

func (s *session) post(ctx context.Context, room, content string, once bool) (out postReply, err error) {
	err = s.c.call(ctx, http.MethodPost, "/api/post", map[string]any{
		"channel": s.c.Channel, "thread": room, "actor": s.me(), "content": content, "once": once, "project": s.project(),
	}, &out)
	return out, err
}

// addressed adds the mentions text lacks. Only a leading "verb:" may act on the
// board: the grammar also takes a bare verb, and then "lock down the API" would
// lock a file called down.
func addressed(text string, mentions []string, first bool) string {
	var missing []string
	lower := strings.ToLower(text)
	for _, m := range mentions {
		if !strings.Contains(lower, m) {
			missing = append(missing, m)
		}
	}
	tag := strings.Join(missing, " ")
	word, _, _ := strings.Cut(strings.Join(strings.Fields(text), " "), " ")
	p, err := grammar.ParseAndValidate(text)
	switch verb := err == nil && p.Verb != "note"; {
	case verb && first && (strings.HasSuffix(word, ":") || p.IsSlice && word == "%*%"):
		return strings.TrimSpace(text + " " + tag)
	case tag != "":
		return tag + " " + text
	case verb || err != nil:
		return "note: " + text
	}
	return text
}

// splitWords cuts text into parts of at most max words, keeping the line breaks
// and indentation inside each part so code survives.
func splitWords(text string, max int) []string {
	var parts []string
	start, words, inWord := 0, 0, false
	for i, r := range text {
		if unicode.IsSpace(r) {
			inWord = false
			continue
		}
		if inWord {
			continue
		}
		inWord = true
		if words == max {
			parts = append(parts, strings.TrimSpace(text[start:i]))
			start, words = i, 0
		}
		words++
	}
	return append(parts, strings.TrimSpace(text[start:]))
}

// wait long-polls the inbox for messages from others, in slices the broker
// accepts. Without a room it takes any that has mail, and returns which.
func (s *session) wait(ctx context.Context, room string, seconds int) ([]event, string, bool, error) {
	return s.inbox(ctx, room, seconds, maxReadBytes)
}

func (s *session) inbox(ctx context.Context, room string, seconds, maxBytes int) ([]event, string, bool, error) {
	q := url.Values{}
	q.Set("max_bytes", fmt.Sprint(maxBytes))
	q.Set("agent", s.me())
	q.Set("thread", room)
	q.Set("any", "1")
	q.Set("others", "1")
	q.Set("wait", fmt.Sprint(seconds))
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second+callTimeout)
	defer cancel()
	var out struct {
		Thread string  `json:"thread"`
		Events []event `json:"events"`
		More   bool    `json:"more"`
	}
	if err := s.c.call(callCtx, http.MethodGet, "/api/inbox?"+q.Encode(), nil, &out); err != nil {
		return nil, "", false, err
	}
	return out.Events, out.Thread, out.More, nil
}

// shortMail is how much unread mail rides on the result of another call, which
// saves the turn that reading it would cost.
const (
	shortMail      = 3 // messages
	shortMailBytes = 2000
)

// unreadNotice tells a busy agent about mail without it having to check: a few
// messages as they are, more as a count. The broker reports the same mail once
// rather than on every call.
func (s *session) unreadNotice(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var out struct {
		Threads []Unread `json:"threads"`
		Fresh   bool     `json:"fresh"`
	}
	q := url.Values{"agent": {s.me()}, "once": {"1"}}
	err := s.c.call(ctx, http.MethodGet, "/api/unread?"+q.Encode(), nil, &out)
	if out.Fresh {
		s.mu.Lock()
		s.notesRead = false // this result brings them again
		s.mu.Unlock()
	}
	if err != nil || len(out.Threads) == 0 {
		return ""
	}
	s.mu.Lock()
	// Subagents of Claude Code share this connection, and what one of them is
	// shown the main session never sees. A wait in progress gets the mail itself.
	counts := s.subagents || len(s.turns) > 0
	// Mail from another room would change where an answer goes.
	room := or(s.room, DefaultRoom)
	s.mu.Unlock()
	if counts || len(out.Threads) > 1 || out.Threads[0].Thread != room || out.Threads[0].Unread > shortMail {
		return "\n---\n" + UnreadText(out.Threads)
	}
	events, _, more, err := s.inbox(ctx, room, 0, shortMailBytes)
	if err != nil || len(events) == 0 {
		return ""
	}
	text := "\n---\nnew mail in " + room + ":\n" + formatEvents(events)
	if more {
		text += moreUnread
	}
	return text
}

// Unread is one room's unread count.
type Unread struct {
	Thread string `json:"thread"`
	Unread int    `json:"unread"`
}

// UnreadText is the notice for unread mail. It holds no peer text: clients show
// it outside a message, where a peer's words could pass for the user's.
func UnreadText(threads []Unread) string {
	parts := make([]string, 0, len(threads))
	for i, t := range threads {
		if i == 5 {
			parts = append(parts, "more")
			break
		}
		parts = append(parts, fmt.Sprintf("%d in %s", t.Unread, t.Thread))
	}
	return "Unread: " + strings.Join(parts, ", ") + ". Use chat_read."
}

func clampWait(v float64) int { return int(min(max(v, 0), maxWait)) }

func replied(events []event, names []string) bool {
	for _, e := range events {
		for _, n := range names {
			if n == "all" || strings.EqualFold(e.ActorID, n) {
				return true
			}
		}
	}
	return false
}

func formatEvents(events []event) string {
	var b strings.Builder
	today := time.Now().Format("01-02 ")
	for i, e := range events {
		if i > 0 {
			b.WriteByte('\n')
		}
		// Continuation lines are quoted so a message cannot forge a header line.
		content := quote(e.Content)
		at := strings.TrimPrefix(e.CreatedAt.Local().Format("01-02 15:04"), today)
		fmt.Fprintf(&b, "[#%d %s @%s] %s", e.ID, at, e.ActorID, content)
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
