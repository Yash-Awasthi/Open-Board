package api

import (
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

// editRecent is how long after an edit a file counts as being worked on.
const editRecent = 15 * time.Minute

// edits remembers who lately changed which file. It lives in memory: after a
// restart an overlap goes unmentioned until the next edit.
type edits struct {
	mu    sync.Mutex
	files map[string]*fileEdits // by channel/key
}

type fileEdits struct {
	path string
	by   map[string]time.Time
	told map[[2]string]bool // reader and editor
}

// record notes that agent changes path, and returns those among running who did
// lately too and whom agent has not heard about.
func (e *edits) record(channel, path, key, agent string, running map[string]bool, now time.Time) map[string]time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.files == nil {
		e.files = map[string]*fileEdits{}
	}
	for k, f := range e.files {
		for name, at := range f.by {
			if now.Sub(at) > editRecent {
				delete(f.by, name)
			}
		}
		if len(f.by) == 0 {
			delete(e.files, k)
		}
	}
	f := e.files[channel+"/"+key]
	if f == nil {
		f = &fileEdits{path: path, by: map[string]time.Time{}, told: map[[2]string]bool{}}
		e.files[channel+"/"+key] = f
	}
	f.by[agent] = now
	news := map[string]time.Time{}
	for name, at := range f.by {
		if pair := [2]string{agent, name}; name != agent && running[name] && !f.told[pair] {
			f.told[pair] = true
			news[name] = at
		}
	}
	return news
}

// latest names the file each agent changed last.
func (e *edits) latest(channel string, now time.Time) map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	names, when := map[string]string{}, map[string]time.Time{}
	for k, f := range e.files {
		if !strings.HasPrefix(k, channel+"/") {
			continue
		}
		for name, at := range f.by {
			if now.Sub(at) <= editRecent && at.After(when[name]) {
				names[name], when[name] = filepath.Base(f.path), at
			}
		}
	}
	return names
}

type touched struct {
	Path  string `json:"path"`
	Agent string `json:"agent"`
	Ago   int    `json:"ago,omitempty"` // seconds
}

// handleTouch answers a session that is about to change files: who has locked
// them, or else who is changing them too, and what mail is new. One request does
// all this because the session waits for it before every edit.
func (s *Server) handleTouch(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var req struct {
		Channel string   `json:"channel"`
		Session string   `json:"session"`
		HostPID int      `json:"host_pid"`
		Hosts   []int    `json:"host_pids"`
		Paths   []string `json:"paths"`
		Quiet   bool     `json:"quiet"`  // leave the mail for someone else to hear of
		Asking  bool     `json:"asking"` // about to ask its user something
		// LocksOnly leaves out the news, for a hook that could not pass it on.
		LocksOnly bool `json:"locks_only"`
		// App is the client's name, if its hooks run in a process of their own.
		App string `json:"app"`
		// Heavy says that a build or a test suite is about to start.
		Heavy bool   `json:"heavy"`
		Limit *Limit `json:"limit"`
		// Fresh says that its context was compacted, so it has lost the project's notes.
		Fresh bool `json:"fresh"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	list, err := d.ListAgents()
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	running := map[string]bool{}
	var sessions []agents.Session
	for _, a := range list {
		if a.PID > 0 && agents.Alive(a.PID) {
			running[a.Name] = true
			sessions = append(sessions, agents.Session{Name: a.Name, ID: a.Session, HostPID: a.HostPID})
		}
	}
	if req.HostPID > 0 {
		req.Hosts = append(req.Hosts, req.HostPID)
	}
	self := agents.FindSession(sessions, req.Session, req.Hosts, req.App)
	if self == "" {
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	// An app that keeps its session id from its MCP servers tells it to its hooks.
	for _, a := range list {
		if a.Name == self && a.Session == "" && req.Session != "" {
			_ = d.BindAgent(self, req.Session, a.HostPID, a.Folder)
		}
	}

	if req.Fresh {
		s.fresh.Store(channel+"/"+self, true)
	}
	if req.Limit != nil {
		s.limits.set(channel+"/"+self, *req.Limit)
	}
	held, err := d.ListLocks()
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	held = slices.DeleteFunc(held, func(l db.FileLock) bool {
		return l.OwnerAgent == self || !running[l.OwnerAgent] && s.abandoned(d, l.OwnerAgent)
	})
	var locked, also []touched
	type file struct{ path, key string }
	var files []file
	for _, p := range req.Paths {
		path, key, err := locks.CanonicalPath(p)
		if err != nil {
			continue
		}
		files = append(files, file{path, key})
		for _, l := range held {
			if locks.Covers(l.Key, key) || locks.Covers(key, l.Key) {
				locked = append(locked, touched{Path: l.FilePath, Agent: l.OwnerAgent})
				break
			}
		}
	}
	out := map[string]any{"agent": self, "locked": locked}
	if len(locked) == 0 && !req.LocksOnly {
		now := time.Now()
		for _, f := range files {
			for name, at := range s.edits.record(channel, f.path, f.key, self, running, now) {
				also = append(also, touched{Path: f.path, Agent: name, Ago: int(now.Sub(at).Seconds())})
			}
		}
		out["also"] = also
		if req.Heavy && len(running) > 1 {
			_, told := s.queueTold.LoadOrStore(channel+"/"+self, true)
			out["queue"] = !told
		}
	}
	asks := req.Asking
	if !req.Quiet && !req.LocksOnly {
		if threads, err := d.Unread(self, req.Asking); err == nil && len(threads) > 0 &&
			s.notices.tell(channel+"/"+self, threads[0].LastID, time.Now()) {
			out["threads"] = threads
			asks = false // it reads that first
		}
	}
	s.asking.set(channel+"/"+self, asks, time.Now())
	_ = d.TouchAgent(self, "")
	writeJSON(w, http.StatusOK, out)
}
