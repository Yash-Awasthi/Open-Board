package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
	"github.com/Yash-Awasthi/open-board/pkg/cloud"
	"github.com/Yash-Awasthi/open-board/pkg/connectors"
	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/grammar"
	"github.com/Yash-Awasthi/open-board/pkg/locks"
	"github.com/Yash-Awasthi/open-board/pkg/station"
	"github.com/Yash-Awasthi/open-board/pkg/tasks"
	"github.com/Yash-Awasthi/open-board/pkg/wake"
)

// Version is the broker's protocol version, reported by /api/health.
const Version = "1.0.0"

// Logger is the daemon log the server writes operational facts to.
type Logger interface {
	Printf(format string, args ...any)
}

// Server is the board's HTTP surface.
type Server struct {
	Store      *Store
	Channel    string // default channel for requests that name none
	Wake       *wake.Launcher
	Cloud      *cloud.Config
	Supervisor *agents.Supervisor
	Connectors *connectors.Manager
	Station    *station.Station
	Log        Logger
	// MCP, when set, serves Streamable HTTP MCP at /mcp.
	MCP http.Handler

	mu      sync.Mutex
	clients map[chan string]struct{}
	waiting map[string]int // agents blocked on their inbox, by channel/agent
	now     func() time.Time
	edits   edits
	line    lockLine
	told    sync.Map // things said once, by channel, reader and subject

	postMu sync.Mutex
	postCh chan struct{} // closed and replaced on every post; wakes inbox long-polls

	notices notices
	asking  asking
	limits  limits

	gateTrouble map[string]int // failed looks in a row; RunGates alone uses it
	fresh       sync.Map       // agents, by channel/agent, whose context was compacted

	queueTold sync.Map // agents, by channel/agent, that know of "ob run"
}

// postSignal returns a channel that closes on the next post.
func (s *Server) postSignal() <-chan struct{} {
	s.postMu.Lock()
	defer s.postMu.Unlock()
	if s.postCh == nil {
		s.postCh = make(chan struct{})
	}
	return s.postCh
}

func (s *Server) notifyPost() {
	s.postMu.Lock()
	defer s.postMu.Unlock()
	if s.postCh != nil {
		close(s.postCh)
	}
	s.postCh = make(chan struct{})
}

// NewServer returns a server over a store.
func NewServer(store *Store, defaultChannel string) *Server {
	if defaultChannel == "" {
		defaultChannel = "default"
	}
	return &Server{
		Store:   store,
		Channel: defaultChannel,
		Station: station.Local(),
		clients: map[chan string]struct{}{},
		now:     time.Now,
	}
}

type envelope struct {
	Channel string       `json:"channel"`
	Type    string       `json:"type"`
	Event   *db.Event    `json:"event,omitempty"`
	Task    *db.Task     `json:"task,omitempty"`
	Lock    *db.FileLock `json:"lock,omitempty"`
	Agent   *db.Agent    `json:"agent,omitempty"`
	Message string       `json:"message,omitempty"`
}

// Broadcast sends an envelope to every connected inspector.
func (s *Server) Broadcast(env envelope) {
	data, err := json.Marshal(env)
	if err != nil {
		return
	}
	frame := fmt.Sprintf("event: %s\ndata: %s\n\n", env.Type, data)
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.clients {
		select {
		case ch <- frame:
		default:
		}
	}
}

// SendSystem posts a system notice to a channel's inspector stream.
func (s *Server) SendSystem(channel, message string) {
	s.Broadcast(envelope{Channel: channel, Type: "system", Message: message})
}

// Handler returns the server's routes.
func (s *Server) Handler(ui http.Handler) http.Handler {
	mux := http.NewServeMux()
	if ui != nil {
		mux.Handle("/", ui)
	}
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/grammar", s.handleGrammar)
	mux.HandleFunc("/api/channels", s.handleChannels)
	mux.HandleFunc("/api/overview", s.handleOverview)
	mux.HandleFunc("/api/stats", s.handleStats)
	mux.HandleFunc("/api/threads", s.handleThreads)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/events/recent", s.handleRecent)
	mux.HandleFunc("/api/stream", s.handleStream)
	mux.HandleFunc("/api/search", s.handleSearch)
	mux.HandleFunc("/api/post", s.handlePost)
	mux.HandleFunc("/api/inbox", s.handleInbox)
	mux.HandleFunc("/api/unread", s.handleUnread)
	mux.HandleFunc("/api/ack", s.handleAck)
	mux.HandleFunc("/api/tasks", s.handleTasks)
	mux.HandleFunc("/api/tasks/get", s.handleTaskGet)
	mux.HandleFunc("/api/tasks/plan", s.handleTaskPlan)
	mux.HandleFunc("/api/tasks/history", s.handleTaskHistory)
	mux.HandleFunc("/api/tasks/link", s.handleTaskLink)
	mux.HandleFunc("/api/issues", s.handleIssues)
	mux.HandleFunc("/api/share", s.handleShare)
	mux.HandleFunc("/api/memories", s.handleMemories)
	mux.HandleFunc("/api/claim", s.handleClaim)
	mux.HandleFunc("/api/renew", s.handleRenew)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/done", s.handleDone)
	mux.HandleFunc("/api/locks", s.handleLocks)
	mux.HandleFunc("/api/touch", s.handleTouch)
	mux.HandleFunc("/api/agents", s.handleAgents)
	mux.HandleFunc("/api/agents/logs", s.handleAgentLogs)
	mux.HandleFunc("/api/agents/run", s.handleAgentRun)
	mux.HandleFunc("/api/agents/terminate", s.handleAgentTerminate)
	mux.HandleFunc("/api/tasks/requeue", s.handleTaskRequeue)
	mux.HandleFunc("/api/tasks/release", s.handleTaskRelease)
	mux.HandleFunc("/api/tasks/reopen", s.handleTaskReopen)
	mux.HandleFunc("/api/tasks/cancel", s.handleTaskCancel)
	mux.HandleFunc("/api/pause", s.handlePause)
	mux.HandleFunc("/api/receipts", s.handleReceipts)
	mux.HandleFunc("/api/run", s.handleRun)
	mux.HandleFunc("/api/members", s.handleMembers)
	mux.HandleFunc("/api/join", s.handleJoin)
	mux.HandleFunc("/api/connectors", s.handleConnectors)
	mux.HandleFunc("/api/connectors/tools", s.handleConnectorTools)
	mux.HandleFunc("/api/connectors/call", s.handleConnectorCall)
	mux.HandleFunc("/api/connectors/presets", s.handleConnectorPresets)
	if s.MCP != nil {
		mux.Handle("/mcp", s.MCP)
	}

	return securityHeaders(localOnly(mux))
}

// localOnly keeps web pages away from the API. It has no auth because it binds to loopback, but a
// browser on this machine can still reach loopback: a cross-site form POST needs no preflight and
// the JSON decoder ignores Content-Type, and DNS rebinding makes any site same-origin with it. So
// the Host must name loopback and a browser's Origin must be a local page. /mcp has its own check.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/mcp/") {
			next.ServeHTTP(w, r)
			return
		}
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		origin := r.Header.Get("Origin")
		originOK := origin == ""
		if u, err := url.Parse(origin); !originOK && err == nil {
			originOK = isLoopback(u.Hostname())
		}
		if !isLoopback(strings.Trim(host, "[]")) || !originOK ||
			r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "the board API only answers local clients and pages it serves",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// ---- helpers ----

type boardError struct {
	code int
	msg  string
}

func (e *boardError) Error() string { return e.msg }

func badRequest(format string, args ...any) *boardError {
	return &boardError{code: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeBoardErr(w http.ResponseWriter, err error) {
	var be *boardError
	var held *locks.HeldError
	switch {
	case errors.As(err, &be):
		writeErr(w, be.code, be.msg)
	case errors.As(err, &held):
		writeErr(w, http.StatusConflict, held.Error())
	case errors.Is(err, db.ErrNoMember), errors.Is(err, db.ErrBadInvite):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, db.ErrNameTaken), errors.Is(err, db.ErrStillThere), errors.Is(err, db.ErrMemoryFull):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, locks.ErrPattern), errors.Is(err, db.ErrBadDoc):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, db.ErrTaskNotFound):
		writeErr(w, http.StatusNotFound, "task not found")
	case errors.Is(err, db.ErrTaskTaken):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrTaskBlocked):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrTaskNotOwned), errors.Is(err, db.ErrTaskState), errors.Is(err, db.ErrTaskChanged), errors.Is(err, db.ErrPaused), errors.Is(err, db.ErrTaskExists):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) (string, *db.DB, bool) {
	channel := r.URL.Query().Get("channel")
	if channel == "" {
		channel = s.Channel
	}
	d, err := s.Store.Get(channel)
	if err != nil {
		writeBoardErr(w, badRequest("%v", err))
		return "", nil, false
	}
	return channel, d, true
}

func requireMethod(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeUpTo(w, r, dst, 1<<20)
}

func decodeUpTo(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "request body is empty")
			return false
		}
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func validName(name string, max int) bool {
	if name == "" || len(name) > max {
		return false
	}
	return !strings.ContainsAny(name, " /\\") && !strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
}

func validActor(name string) bool { return validName(name, 64) }

// ---- handlers ----

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": Version,
		"pid":     os.Getpid(),
		"channel": s.Channel,
		"dir":     s.Store.Dir(),
		"time":    s.now().UTC(),
	})
}

func (s *Server) handleGrammar(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"verbs":    grammar.Verbs(),
		"word_cap": grammar.WordCap,
		"slice":    "%*% <path> <symbol-or-lines>",
		"mentions": "@name, @all",
	})
}

func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": s.Store.Channels(), "default": s.Channel})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	stats, err := d.Stats()
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": channel, "stats": stats})
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	stats, err := d.Stats()
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	threads, err := d.ListThreads(50)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	taskList, err := d.RecentTasks(200)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	lockList, err := d.ListLocks()
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	agentList, err := d.ListAgents()
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	recent, err := d.RecentEvents("", 100)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	if threads == nil {
		threads = []db.ThreadSummary{}
	}
	if taskList == nil {
		taskList = []db.Task{}
	}
	if lockList == nil {
		lockList = []db.FileLock{}
	}
	if agentList == nil {
		agentList = []db.Agent{}
	}
	if recent == nil {
		recent = []db.Event{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"channel":  channel,
		"channels": s.Store.Channels(),
		"version":  Version,
		"stats":    stats,
		"threads":  threads,
		"tasks":    taskList,
		"locks":    lockList,
		"agents":   agentViews(agentList),
		"running":  processViews(s.Supervisor),
		"recent":   recent,
		"verbs":    grammar.Verbs(),
		"word_cap": grammar.WordCap,
	})
}

func (s *Server) handleThreads(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	_, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	threads, err := d.ListThreads(100)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	if threads == nil {
		threads = []db.ThreadSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": threads})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	_, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	thread := r.URL.Query().Get("thread")
	if thread == "" {
		writeErr(w, http.StatusBadRequest, "thread is required")
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit == 0 {
		limit = 100
	}
	events, err := d.GetEventsAfter(thread, after, limit)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	if events == nil {
		events = []db.Event{}
	}
	var cursor int64 = after
	for _, e := range events {
		if e.ID > cursor {
			cursor = e.ID
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"thread": thread, "events": events, "cursor": cursor})
}

func (s *Server) handleRecent(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	_, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := d.RecentEvents(r.URL.Query().Get("thread"), limit)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	if events == nil {
		events = []db.Event{}
	}
	out := map[string]any{}
	if thread := r.URL.Query().Get("thread"); thread != "" && len(events) > 0 && r.URL.Query().Get("summary") == "1" {
		summary, err := d.LatestSummary(thread)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		if summary != nil {
			out["summary"] = summary.ID
			events = slices.DeleteFunc(events, func(e db.Event) bool { return e.ID <= summary.ID })
			events = append([]db.Event{*summary}, events...)
		}
	}
	out["events"] = events
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	_, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeErr(w, http.StatusBadRequest, "q is required")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := d.SearchEvents(q, limit)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	if events == nil {
		events = []db.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": q, "events": events})
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	channel := r.URL.Query().Get("channel")
	if channel == "" {
		channel = s.Channel
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan string, 64)
	s.mu.Lock()
	s.clients[ch] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, ch)
		s.mu.Unlock()
	}()

	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case frame := <-ch:
			if _, err := io.WriteString(w, frame); err != nil {
				return
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

type postRequest struct {
	Project string `json:"project"` // whose notes remember: and forget: change
	Channel string `json:"channel"`
	Thread  string `json:"thread"`
	Actor   string `json:"actor"`
	Content string `json:"content"`
	// Once keeps a retry, made because the first reply was lost, from posting twice.
	Once bool `json:"once"`
}

// sendRepeat is how long the same words count as a retry. It outlasts the
// longest wait, after which a client may have given up on its call.
const sendRepeat = 5 * time.Minute

func (s *Server) handlePost(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req postRequest
	if !decodeBody(w, r, &req) {
		return
	}
	channel := req.Channel
	if channel == "" {
		channel = s.Channel
	}
	d, err := s.Store.Get(channel)
	if err != nil {
		writeBoardErr(w, badRequest("%v", err))
		return
	}
	if !validName(req.Thread, 64) {
		writeErr(w, http.StatusBadRequest, "thread is required (letters, digits, dot, dash, underscore; max 64)")
		return
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "human"
	}
	if !validActor(actor) {
		writeErr(w, http.StatusBadRequest, "actor name is not valid")
		return
	}

	parsed, err := grammar.ParseAndValidate(req.Content)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := refuseCredentials(req.Content); err != nil {
		writeBoardErr(w, err)
		return
	}

	if actor, err = member(d, actor); err != nil {
		writeBoardErr(w, err)
		return
	}
	parsed.Mentions = members(d, parsed.Mentions, actor)
	retired := follow(d, parsed.Mentions)

	warnings, finished := []string{}, false
	locker := locks.New(d)
	verb := parsed.Verb
	taskID := grammar.TaskRef(parsed.Argument)

	// A verb that changes the board runs again: its effect may have been undone.
	acts := slices.Contains([]string{"claim", "lock", "unlock", "working", "done", "failed", "review-ok", "review-fail", "goal", "remember", "forget"}, verb)
	if req.Once && !acts {
		earlier, err := d.SentAlready(req.Thread, actor, parsed.Raw, time.Now().Add(-sendRepeat))
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		if earlier != nil {
			away, unknown, quiet := s.absent(d, parsed.Mentions)
			writeJSON(w, http.StatusOK, map[string]any{
				"event": earlier, "warnings": warnings, "away": away, "unknown": unknown, "quiet": quiet, "repeated": true,
				"asking": s.askingAmong(channel, parsed.Mentions), "limited": s.limits.among(channel, parsed.Mentions, time.Now()), "retired": retired,
			})
			return
		}
	}

	kept := ""
	switch verb {
	case "remember", "forget":
		if kept, err = remember(d, req.Project, actor, parsed); err != nil {
			writeBoardErr(w, err)
			return
		}
	case "goal":
		if err := setGoal(d, req.Thread, actor, parsed); err != nil {
			writeBoardErr(w, err)
			return
		}
	case "claim":
		if _, err := s.claim(d, taskID, actor, tasks.DefaultLeaseSeconds); err != nil {
			writeBoardErr(w, err)
			return
		}
	case "lock":
		path := strings.Fields(parsed.Argument)
		if len(path) == 0 {
			writeErr(w, http.StatusBadRequest, "lock: needs a path")
			return
		}
		if _, err := locker.Acquire(path[0], taskID, actor); err != nil {
			writeBoardErr(w, err)
			return
		}
	case "working":
		if taskID != "" {
			if _, err := d.RenewTask(taskID, actor, tasks.DefaultLeaseSeconds); err != nil {
				warnings = append(warnings, friendlyTaskWarning(verb, taskID, err))
			} else if _, err := d.SetTaskState(taskID, actor, db.StateWorking); err != nil {
				warnings = append(warnings, friendlyTaskWarning(verb, taskID, err))
			}
		}
	case "done":
		if taskID != "" {
			if _, err := d.CompleteTask(taskID, actor, false); err != nil {
				warnings = append(warnings, friendlyTaskWarning(verb, taskID, err))
			} else {
				finished = true
				releaseTaskLocks(d, taskID)
			}
		}
	case "failed":
		if taskID != "" {
			if t, err := d.SetTaskState(taskID, actor, db.StateFailed); err != nil {
				warnings = append(warnings, friendlyTaskWarning(verb, taskID, err))
			} else {
				releaseTaskLocks(d, taskID)
				if to := "@" + asker(d, t, actor); to != "@" && !slices.Contains(parsed.Mentions, to) {
					parsed.Mentions = append(parsed.Mentions, to)
				}
			}
		}
	case "review-ok":
		if taskID != "" {
			if _, err := d.CompleteTask(taskID, actor, true); err != nil {
				warnings = append(warnings, friendlyTaskWarning(verb, taskID, err))
			} else {
				finished = true
				releaseTaskLocks(d, taskID)
			}
		}
	case "review-fail":
		if taskID != "" {
			if t, err := s.reopen(d, taskID, actor, "", 0); err != nil {
				warnings = append(warnings, friendlyTaskWarning(verb, taskID, err))
			} else if to := "@" + t.Assignee; t.Assignee != "" && !slices.Contains(parsed.Mentions, to) {
				parsed.Mentions = append(parsed.Mentions, to)
			}
		}
	case "unlock":
		path := strings.Fields(parsed.Argument)
		if len(path) == 0 {
			writeErr(w, http.StatusBadRequest, "unlock: needs a path")
			return
		}
		if ok, err := locker.Release(path[0], actor, false); err != nil {
			writeBoardErr(w, err)
			return
		} else if !ok {
			warnings = append(warnings, "no lock held by "+actor+" on "+path[0])
		}
	}

	sliceRef := ""
	if parsed.IsSlice {
		sliceRef = strings.TrimSpace(parsed.SlicePath + " " + parsed.SliceTarget)
	}
	event, err := d.AppendEvent(channel, req.Thread, actor, parsed.Verb, parsed.Raw, parsed.Mentions, sliceRef)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	agentState := ""
	switch verb {
	case "claim", "working", "lock":
		agentState = "working"
	case "done", "failed", "review-ok":
		agentState = "idle"
	}
	_ = d.TouchAgent(actor, agentState)

	s.Broadcast(envelope{Channel: channel, Type: "message.posted", Event: event})
	s.notifyPost()
	if taskID != "" {
		if t, err := d.GetTask(taskID); err == nil {
			s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: t})
		}
	}
	if verb == "lock" || verb == "unlock" {
		if lockList, err := d.ListLocks(); err == nil {
			for i := range lockList {
				l := lockList[i]
				s.Broadcast(envelope{Channel: channel, Type: "lock.updated", Lock: &l})
			}
		}
	}
	s.maybeWake(d, channel, req.Thread, parsed.Mentions, parsed.Raw)
	if finished {
		s.startNext(d, channel, taskID, actor)
	}

	away, unknown, quiet := s.absent(d, parsed.Mentions)
	writeJSON(w, http.StatusCreated, map[string]any{
		"event": event, "kept": kept, "warnings": warnings, "away": away, "unknown": unknown, "quiet": quiet,
		"asking": s.askingAmong(channel, parsed.Mentions), "limited": s.limits.among(channel, parsed.Mentions, time.Now()), "retired": retired,
	})
}

func friendlyTaskWarning(verb, taskID string, err error) string {
	switch {
	case errors.Is(err, db.ErrTaskNotFound):
		return fmt.Sprintf("%s: task %s does not exist; the message was posted anyway", verb, taskID)
	case errors.Is(err, db.ErrTaskNotOwned):
		why := strings.TrimPrefix(err.Error(), db.ErrTaskNotOwned.Error())
		return fmt.Sprintf("%s: task %s is not held by you%s; the message was posted anyway", verb, taskID, why)
	default:
		return fmt.Sprintf("%s: %v", verb, err)
	}
}

func releaseTaskLocks(d *db.DB, taskID string) {
	_, _ = d.ReleaseLocksForTask(taskID)
}

// readSettle lets a burst, such as a long message sent in parts, arrive as one
// read instead of costing the reader a turn for each.
var readSettle = 250 * time.Millisecond

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	agent := r.URL.Query().Get("agent")
	thread := r.URL.Query().Get("thread")
	q := r.URL.Query()
	anywhere := thread == "" && q.Get("any") == "1"
	if agent == "" || thread == "" && !anywhere {
		writeErr(w, http.StatusBadRequest, "agent and thread (or any=1) are required")
		return
	}
	peek := q.Get("peek") == "true" || q.Get("peek") == "1"
	others := q.Get("others") == "true" || q.Get("others") == "1"
	wait := 0
	if v := q.Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "wait must be seconds (0-300)")
			return
		}
		wait = min(n, 300)
	}
	if wait > 0 {
		defer s.startWaiting(channel + "/" + agent)()
	}
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	// max_bytes bounds one read so a client that truncates long results cannot
	// lose mail: what does not fit stays unread.
	maxBytes, _ := strconv.Atoi(q.Get("max_bytes"))

	var (
		cursor, next int64
		events       []db.Event
		more         bool
		blocked      bool // it had to wait for this mail
	)
	for {
		// Take the signal before reading so a post between read and wait is not missed.
		signal := s.postSignal()
		if now, err := d.Standing(agent, 0); err == nil {
			agent = now.Name // it may be renamed while it waits
		}
		var err error
		if anywhere {
			if thread, err = unreadRoom(d, agent); err != nil {
				writeBoardErr(w, err)
				return
			}
		}
		cursor, err = d.GetCursor(agent, thread)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		raw, err := d.Mentioned(agent, thread, cursor, 100)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		next = cursor
		events = events[:0]
		size := 0
		more = len(raw) == 100
		for _, e := range raw {
			own := others && strings.EqualFold(e.ActorID, agent)
			if !own {
				size += len(e.Content)
				if maxBytes > 0 && size > maxBytes && len(events) > 0 {
					more = true
					break
				}
				events = append(events, e)
			}
			if e.ID > next {
				next = e.ID
			}
		}
		remaining := time.Until(deadline)
		if len(events) == 0 && remaining <= 0 {
			break
		}
		if len(events) > 0 {
			if !blocked || more {
				break
			}
			blocked = false
			select {
			case <-time.After(readSettle):
			case <-r.Context().Done():
				return
			}
			continue
		}
		blocked = true
		if !peek && next > cursor {
			// Only own messages arrived; skip past them so they are not re-read.
			if err := d.SetCursor(agent, thread, next); err != nil {
				writeBoardErr(w, err)
				return
			}
		}
		timer := time.NewTimer(remaining)
		select {
		case <-signal:
			timer.Stop()
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return
		}
	}
	if events == nil {
		events = []db.Event{}
	}
	if r.Context().Err() != nil {
		return // nobody is there to read it, so it stays unread
	}
	if !peek && next > cursor {
		if err := d.SetCursor(agent, thread, next); err != nil {
			writeBoardErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent":  agent,
		"thread": thread,
		"events": events,
		"cursor": next,
		"unread": len(events),
		"more":   more,
	})
}

// unreadRoom picks the room to read when the agent names none: the home room
// unless only others have mail.
func unreadRoom(d *db.DB, agent string) (string, error) {
	list, err := d.Unread(agent, false)
	if err != nil || len(list) == 0 || slices.ContainsFunc(list, func(t db.ThreadUnread) bool { return t.Thread == db.HomeThread }) {
		return db.HomeThread, err
	}
	return list[0].Thread, nil
}

func (s *Server) handleAck(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	_, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var req struct {
		Channel string `json:"channel"`
		Agent   string `json:"agent"`
		Thread  string `json:"thread"`
		Cursor  int64  `json:"cursor"`
		From    int64  `json:"from"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Agent == "" || req.Thread == "" {
		writeErr(w, http.StatusBadRequest, "agent and thread are required")
		return
	}
	cursor, err := d.GetCursor(req.Agent, req.Thread)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	// from is the first message the agent saw. The cursor cannot say "read, but
	// not what came before", so it stays when older mail is unread.
	skips := false
	if req.From > 0 {
		unread, err := d.Mentioned(req.Agent, req.Thread, cursor, 100)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		skips = slices.ContainsFunc(unread, func(e db.Event) bool {
			return e.ID < req.From && !strings.EqualFold(e.ActorID, req.Agent)
		}) || len(unread) == 100 && unread[99].ID < req.From
	}
	if !skips {
		if err := d.SetCursor(req.Agent, req.Thread, req.Cursor); err != nil {
			writeBoardErr(w, err)
			return
		}
		cursor = max(cursor, req.Cursor)
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent": req.Agent, "thread": req.Thread, "cursor": cursor})
}

type taskRequest struct {
	Channel  string `json:"channel"`
	ID       string `json:"id"`
	Thread   string `json:"thread"`
	Title    string `json:"title"`
	Contract string `json:"contract"`
	Caps     string `json:"caps"`
	// Depends holds one or more task ids, comma separated.
	Depends  string `json:"depends_on"`
	Priority *int   `json:"priority"`
	// For names the agent or person the task is meant for, who is told if By,
	// its author, is given too.
	For     string `json:"for"`
	By      string `json:"by"`
	Project string `json:"project"`
	// Due is how many minutes the work may take once claimed.
	Due int `json:"due"`
	// Link is the issue in a tracker that the task stands for.
	Link string `json:"link"`
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		thread := r.URL.Query().Get("thread")
		state := r.URL.Query().Get("state")
		list, err := d.ListTasks(thread, state)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		out := map[string]any{"channel": channel}
		if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 && len(list) > limit {
			out["more"] = len(list) - limit
			list = list[:limit]
		}
		if err := d.FillWaiting(list); err != nil {
			writeBoardErr(w, err)
			return
		}
		if list == nil {
			list = []db.Task{}
		}
		out["tasks"] = list
		if state == db.StateOpen {
			if out["closed"], err = d.CountTasks(thread, true); err != nil {
				writeBoardErr(w, err)
				return
			}
			if out["paused"], err = d.Paused(); err != nil {
				writeBoardErr(w, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, out)
	case http.MethodPost:
		var req taskRequest
		if !decodeBody(w, r, &req) {
			return
		}
		if req.Thread == "" || req.Title == "" {
			writeErr(w, http.StatusBadRequest, "thread and title are required")
			return
		}
		if !validName(req.Thread, 64) {
			writeErr(w, http.StatusBadRequest, "thread is not valid")
			return
		}
		open, err := d.ListTasks("", db.StateOpen)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		t, err := s.createTask(d, channel, req)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: t})
		out := map[string]any{"task": t, "similar": similar(t.Title, t.Project, open)}
		if by := strings.TrimSpace(req.By); t.Assignee != "" && by != "" {
			s.tell(d, channel, t, []string{t.Assignee}, by, "note", fmt.Sprintf("note: @%s task %s is for you: %s", t.Assignee, t.ID, t.Title), out)
		}
		s.notifyPost() // someone may be waiting for a task
		writeJSON(w, http.StatusCreated, out)
	default:
		requireMethod(w, r, http.MethodGet, http.MethodPost)
	}
}

// createTask inserts a task. Without an explicit id it allocates the thread's
// next T<n>, retrying when a concurrent create took it first.
func (s *Server) createTask(d *db.DB, channel string, req taskRequest) (*db.Task, error) {
	if err := refuseCredentials(req.Title, req.Contract); err != nil {
		return nil, err
	}
	depends := db.SplitDeps(req.Depends)
	for i, id := range depends {
		if db.IsGate(id) {
			gate, err := db.ParseGate(id, strings.TrimSpace(req.Project), time.Now())
			if err != nil {
				return nil, badRequest("%v", err)
			}
			depends[i] = gate
			continue
		}
		// A task waiting on a name nobody created could never be claimed.
		if _, err := d.GetTask(id); errors.Is(err, db.ErrTaskNotFound) {
			return nil, badRequest("there is no task %s to depend on", strconv.Quote(id))
		} else if err != nil {
			return nil, err
		}
	}
	task := db.Task{ID: strings.TrimSpace(req.ID), Channel: channel, Thread: req.Thread, Title: req.Title,
		ContractInterface: req.Contract, RequiredCaps: req.Caps, DependsOn: strings.Join(depends, ","),
		Priority: db.DefaultPriority, Project: strings.TrimSpace(req.Project), Author: strings.TrimSpace(req.By), Due: max(0, req.Due), Link: req.Link}
	if req.Link != "" && !validLink(req.Link) {
		return nil, badRequest("link must be the http address of an issue")
	}
	if req.Priority != nil {
		if task.Priority = *req.Priority; task.Priority < 0 || task.Priority > 3 {
			return nil, badRequest("priority runs from 0, the most urgent, to 3")
		}
	}
	var err error
	if task.Assignee, err = assignee(req.For); err != nil {
		return nil, err
	}
	if task.Assignee != "" && !db.IsGroup(task.Assignee) {
		if task.Assignee, err = member(d, task.Assignee); err != nil {
			return nil, err
		}
	}
	add := func() (*db.Task, error) {
		t, err := d.AddTask(task)
		if err != nil {
			return nil, err
		}
		list := []db.Task{*t}
		return &list[0], d.FillWaiting(list)
	}
	if task.ID != "" {
		if !validName(task.ID, 80) || strings.Contains(task.ID, ",") {
			return nil, badRequest("task id is not valid")
		}
		return add()
	}

	count, err := d.CountTasks(req.Thread, false)
	if err != nil {
		return nil, err
	}
	for i := 1; i <= 100; i++ {
		task.ID = fmt.Sprintf("%s.T%d", req.Thread, count+i)
		if t, err := add(); !errors.Is(err, db.ErrTaskExists) {
			return t, err
		}
	}
	return nil, fmt.Errorf("could not allocate a task id in %s", req.Thread)
}

func (s *Server) handleTaskGet(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	_, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "id is required")
		return
	}
	t, err := d.GetTask(id)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	notes, err := d.TaskNotes(t, 10)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	list := []db.Task{*t}
	if err := d.FillWaiting(list); err != nil {
		writeBoardErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": list[0], "notes": notes})
}

func (s *Server) handleClaim(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var req struct {
		Channel string `json:"channel"`
		TaskID  string `json:"task_id"`
		Agent   string `json:"agent"`
		Lease   int    `json:"lease"`
		Next    bool   `json:"next"`
		Thread  string `json:"thread"`
		// Project keeps next to the tasks of one repository; Wait is how many
		// seconds next may block for a task to come free.
		Project string `json:"project"`
		Wait    int    `json:"wait"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if (req.TaskID == "" && !req.Next) || req.Agent == "" {
		writeErr(w, http.StatusBadRequest, "agent and task_id (or next) are required")
		return
	}
	var t *db.Task
	var err error
	if req.Agent, err = member(d, req.Agent); err != nil {
		writeBoardErr(w, err)
		return
	}
	if req.TaskID != "" {
		t, err = s.claim(d, req.TaskID, req.Agent, tasks.NormalizeLease(req.Lease))
		if errors.Is(err, db.ErrTaskTaken) && s.requeueAbandoned(d, req.TaskID, req.Agent) {
			t, err = s.claim(d, req.TaskID, req.Agent, tasks.NormalizeLease(req.Lease))
		}
	} else {
		t, err = s.claimNext(r.Context(), d, nextTask{thread: req.Thread, project: req.Project, agent: req.Agent,
			lease: tasks.NormalizeLease(req.Lease), wait: time.Duration(min(max(req.Wait, 0), 300)) * time.Second})
	}
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	_ = d.SetAgentState(req.Agent, "working")
	s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: t})
	out := map[string]any{"task": t}
	// Best effort: the claim stands without what earlier holders wrote.
	if notes, err := d.ClaimNotes(t); err == nil {
		out["notes"] = notes
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRenew(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var req struct {
		Channel string `json:"channel"`
		TaskID  string `json:"task_id"`
		Agent   string `json:"agent"`
		Lease   int    `json:"lease"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.TaskID == "" || req.Agent == "" {
		writeErr(w, http.StatusBadRequest, "task_id and agent are required")
		return
	}
	t, err := d.RenewTask(req.TaskID, req.Agent, tasks.NormalizeLease(req.Lease))
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	_ = d.SetAgentState(req.Agent, "working")
	s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: t})
	writeJSON(w, http.StatusOK, map[string]any{"task": t})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var req struct {
		Channel string `json:"channel"`
		TaskID  string `json:"task_id"`
		Agent   string `json:"agent"`
		State   string `json:"state"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.TaskID == "" || req.Agent == "" {
		writeErr(w, http.StatusBadRequest, "task_id and agent are required")
		return
	}
	t, err := d.SetTaskState(req.TaskID, req.Agent, req.State)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: t})
	writeJSON(w, http.StatusOK, map[string]any{"task": t})
}

func (s *Server) handleDone(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var req struct {
		Channel string `json:"channel"`
		TaskID  string `json:"task_id"`
		Agent   string `json:"agent"`
		Summary string `json:"summary"`
		Force   bool   `json:"force"`
		Thread  string `json:"thread"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.TaskID == "" || req.Agent == "" {
		writeErr(w, http.StatusBadRequest, "task_id and agent are required")
		return
	}
	if err := refuseCredentials(req.Summary); err != nil {
		writeBoardErr(w, err)
		return
	}
	t, err := d.CompleteTask(req.TaskID, req.Agent, req.Force)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	released, _ := d.ReleaseLocksForTask(req.TaskID)

	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = t.Title
	}
	content := fmt.Sprintf("done: %s %s", req.TaskID, summary)
	thread := req.Thread
	if thread == "" {
		thread = t.Thread
	}
	event, err := d.AppendEvent(channel, thread, req.Agent, "done", content, grammar.ExtractMentions(content), "")
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	_ = d.SetAgentState(req.Agent, "idle")

	s.Broadcast(envelope{Channel: channel, Type: "message.posted", Event: event})
	s.notifyPost()
	s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: t})
	if released > 0 {
		s.Broadcast(envelope{Channel: channel, Type: "system", Message: fmt.Sprintf("released %d lock(s) held by %s", released, req.TaskID)})
	}
	s.maybeSnapshot(channel, thread)
	writeJSON(w, http.StatusOK, map[string]any{"task": t, "event": event, "released_locks": released,
		"unblocked": s.startNext(d, channel, req.TaskID, req.Agent)})
}

func (s *Server) handleLocks(w http.ResponseWriter, r *http.Request) {
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	locker := locks.New(d)
	switch r.Method {
	case http.MethodGet:
		list, err := locker.List()
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		if path := r.URL.Query().Get("path"); path != "" {
			_, key, err := locks.CanonicalPath(path)
			if err != nil {
				writeBoardErr(w, err)
				return
			}
			list = slices.DeleteFunc(list, func(l db.FileLock) bool { return !locks.Covers(l.Key, key) })
		}
		if list == nil {
			list = []db.FileLock{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"locks": list})
	case http.MethodPost:
		var req struct {
			Channel string `json:"channel"`
			Path    string `json:"path"`
			Task    string `json:"task"`
			Agent   string `json:"agent"`
			Wait    int    `json:"wait"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		if req.Path == "" || req.Agent == "" {
			writeErr(w, http.StatusBadRequest, "path and agent are required")
			return
		}
		var err error
		if req.Agent, err = member(d, req.Agent); err != nil {
			writeBoardErr(w, err)
			return
		}
		wait := time.Duration(min(max(req.Wait, 0), 300)) * time.Second
		lock, err := s.acquireLock(r.Context(), d, channel, req.Path, req.Task, req.Agent, wait)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		s.Broadcast(envelope{Channel: channel, Type: "lock.updated", Lock: lock})
		writeJSON(w, http.StatusCreated, map[string]any{"lock": lock})
	case http.MethodDelete:
		path := r.URL.Query().Get("path")
		agent := r.URL.Query().Get("agent")
		force := r.URL.Query().Get("force") == "true" || r.URL.Query().Get("force") == "1"
		if path == "" && agent != "" && r.URL.Query().Get("all") == "1" {
			n, err := d.ReleaseLocksForAgent(agent)
			if err != nil {
				writeBoardErr(w, err)
				return
			}
			if n > 0 {
				s.Broadcast(envelope{Channel: channel, Type: "system", Message: fmt.Sprintf("released %d lock(s) held by %s", n, agent)})
				s.notifyPost()
			}
			writeJSON(w, http.StatusOK, map[string]any{"released": n})
			return
		}
		if path == "" {
			writeErr(w, http.StatusBadRequest, "path is required")
			return
		}
		if agent == "" && !force {
			writeErr(w, http.StatusBadRequest, "agent is required unless force=true")
			return
		}
		released, err := locker.Release(path, agent, force)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		if !released {
			writeErr(w, http.StatusNotFound, "no lock held by you on that path")
			return
		}
		s.Broadcast(envelope{Channel: channel, Type: "system", Message: "unlocked " + path})
		s.notifyPost()
		writeJSON(w, http.StatusOK, map[string]any{"unlocked": path, "force": force})
	default:
		requireMethod(w, r, http.MethodGet, http.MethodPost, http.MethodDelete)
	}
}

// agentView adds OS liveness to a registration's PID, which is only a hint.
type agentView struct {
	db.Agent
	Alive *bool `json:"alive,omitempty"`
	// Waiting means the agent is blocked on its inbox right now.
	Waiting bool `json:"waiting,omitempty"`
	// UnreadSince dates the oldest mail a running agent has not read.
	UnreadSince *time.Time `json:"unread_since,omitempty"`
	// Editing is the file it changed last, if that was just now.
	Editing string `json:"editing,omitempty"`
	// Asking means it waits for its user to answer a question.
	Asking bool `json:"asking,omitempty"`
	// Limit is the usage limit it has nearly reached.
	Limit *Limit `json:"limit,omitempty"`
}

func agentViews(list []db.Agent) []agentView {
	views := make([]agentView, 0, len(list))
	for _, a := range list {
		view := agentView{Agent: a}
		if a.PID > 0 {
			alive := agents.Alive(a.PID)
			view.Alive = &alive
		}
		views = append(views, view)
	}
	return views
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log.Printf(format, args...)
	}
}

// maybeWake starts a listed agent for each mention, unless it is already
// working. @all is never allowed to spawn every agent.
func (s *Server) maybeWake(d *db.DB, channel, thread string, mentions []string, message string) {
	if s.Wake == nil || !s.Wake.Enabled() || len(mentions) == 0 {
		return
	}
	for _, mention := range mentions {
		if strings.EqualFold(mention, "@all") {
			continue
		}
		name := strings.TrimPrefix(mention, "@")
		if now, err := d.Standing(name, 0); err == nil && now.Retired {
			continue
		}
		// A session that is open gets its mail itself; a second one would have another name.
		if agent, err := d.GetAgent(name); err == nil && (agent.State == "working" || agent.PID > 0 && agents.Alive(agent.PID)) {
			continue
		}
		go func(name string) {
			started, err := s.Wake.Wake(name, channel, thread, message)
			if err != nil {
				s.logf("wake %s failed: %v", name, err)
				return
			}
			if started {
				s.logf("woke %s for %s/%s", name, channel, thread)
			}
		}(name)
	}
}

// maybeSnapshot uploads a snapshot when a thread's last open task finishes.
func (s *Server) maybeSnapshot(channel, thread string) {
	if s.Cloud == nil || !s.Cloud.Enabled() {
		return
	}
	go func() {
		d, err := s.Store.Get(channel)
		if err != nil {
			s.logf("snapshot skipped: %v", err)
			return
		}
		list, err := d.ListTasks(thread, "")
		if err != nil || len(list) == 0 {
			return
		}
		for _, t := range list {
			if t.State != db.StateDone && t.State != db.StateFailed {
				return // the sprint is still open
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		res, err := s.Cloud.Snapshot(ctx, d, channel, false)
		if err != nil {
			s.logf("sprint snapshot for %s failed: %v", thread, err)
			s.SendSystem(channel, "snapshot failed: "+err.Error())
			return
		}
		s.logf("sprint %s complete; snapshot %s uploaded", thread, res.Key)
		s.SendSystem(channel, fmt.Sprintf("sprint %s complete; snapshot %s uploaded", thread, res.Key))
	}()
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) { s.handleAgents(w, r) }

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := d.ListAgents()
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		goals, err := d.Goals()
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		aliases, err := d.Aliases()
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		views := agentViews(list)
		s.mu.Lock()
		for i := range views {
			views[i].Waiting = s.waiting[channel+"/"+views[i].Name] > 0
		}
		s.mu.Unlock()
		editing := s.edits.latest(channel, time.Now())
		for i, v := range views {
			views[i].Limit = s.limits.of(channel+"/"+v.Name, time.Now())
			if v.Alive == nil || !*v.Alive {
				continue
			}
			views[i].Editing = editing[v.Name]
			views[i].Asking = s.asking.is(channel+"/"+v.Name, time.Now())
			if since, err := d.UnreadSince(v.Name); err == nil && !since.IsZero() {
				views[i].UnreadSince = &since
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"agents": views, "running": processViews(s.Supervisor), "runs": s.Station.List(), "goals": goals, "aliases": aliases})
	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
			Caps string `json:"caps"`
			PID  int    `json:"pid"`

			Session string `json:"session"`
			HostPID int    `json:"host_pid"`
			Folder  string `json:"folder"`
			// Remote marks a website. It gets that role unless it has another.
			Remote bool `json:"remote"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		if !validActor(req.Name) {
			writeErr(w, http.StatusBadRequest, "name is required (max 64, no whitespace)")
			return
		}
		if now, err := d.Standing(req.Name, 0); err == nil {
			req.Name = now.Name
		}
		if req.Caps == "" {
			req.Caps = "fs:read,fs:write,cmd:run"
		}
		if err := s.dropOldLocks(d, req.Name, req.Session, req.PID); err != nil {
			writeBoardErr(w, err)
			return
		}
		if err := d.UpsertAgent(req.Name, req.Caps, req.PID, "idle"); err != nil {
			writeBoardErr(w, err)
			return
		}
		if err := d.BindAgent(req.Name, req.Session, req.HostPID, req.Folder); err != nil {
			writeBoardErr(w, err)
			return
		}
		if now, err := d.GetAgent(req.Name); req.Remote && err == nil && now.Role == "" {
			if err := d.SetRole(req.Name, db.RoleWeb); err != nil {
				writeBoardErr(w, err)
				return
			}
		}
		agent := db.Agent{Name: req.Name, Capabilities: req.Caps, PID: req.PID, State: "idle", LastSeen: s.now().UTC()}
		s.Broadcast(envelope{Channel: channel, Type: "agent.joined", Agent: &agent})
		writeJSON(w, http.StatusCreated, map[string]any{
			"status":  "ok",
			"agent":   agent,
			"message": fmt.Sprintf("welcome %s. Grammar: <verb>: <arg>, %d-word cap, slices with %%*%%", req.Name, grammar.WordCap),
		})
	default:
		requireMethod(w, r, http.MethodGet, http.MethodPost)
	}
}
