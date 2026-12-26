package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
)

const (
	// noticeRepeat is how long the same unread mail goes unmentioned after a notice.
	noticeRepeat = 10 * time.Minute
	// maxWakes per agent and hour stops two agents from waking each other forever.
	maxWakes = 12
)

// wakeSettle gives a chat_read already in progress time to take new mail, and
// gathers a burst into one wake.
var wakeSettle = 1500 * time.Millisecond

type notice struct {
	id int64
	at time.Time
}

// notices remembers what each agent was already told. It lives in memory: after
// a restart an agent is told once more, which is harmless.
type notices struct {
	mu        sync.Mutex
	told      map[string]notice
	woken     map[string]int64
	wakes     map[string][]time.Time
	listeners map[string]*context.CancelFunc
}

// tell reports whether mail up to id is news for key, and records it.
func (n *notices) tell(key string, id int64, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if last, ok := n.told[key]; ok && id <= last.id && now.Sub(last.at) < noticeRepeat {
		return false
	}
	if n.told == nil {
		n.told = map[string]notice{}
	}
	n.told[key] = notice{id, now}
	return true
}

// wake is tell for listeners: once per message, and at most maxWakes an hour.
func (n *notices) wake(key string, id int64, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id <= n.woken[key] {
		return false
	}
	recent := n.wakes[key][:0]
	for _, at := range n.wakes[key] {
		if now.Sub(at) < time.Hour {
			recent = append(recent, at)
		}
	}
	if n.wakes == nil {
		n.wakes, n.woken = map[string][]time.Time{}, map[string]int64{}
	}
	n.wakes[key] = recent
	if len(recent) >= maxWakes {
		return false
	}
	n.wakes[key] = append(recent, now)
	n.woken[key] = id
	return true
}

// listen makes the caller key's only listener, ending an earlier one.
func (n *notices) listen(ctx context.Context, key string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	n.mu.Lock()
	defer n.mu.Unlock()
	if old := n.listeners[key]; old != nil {
		(*old)()
	}
	if n.listeners == nil {
		n.listeners = map[string]*context.CancelFunc{}
	}
	n.listeners[key] = &cancel
	return ctx, func() {
		cancel()
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.listeners[key] == &cancel {
			delete(n.listeners, key)
		}
	}
}

// handleUnread counts an agent's unread mail per thread, without its text.
//
// once=1 stays quiet about mail it already reported, and direct=1 leaves out
// @all. wait=N blocks until
// someone names the agent directly; a newer waiter replaces an older one, which
// is told so with "replaced".
func (s *Server) handleUnread(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	agent := q.Get("agent")
	if agent == "" {
		writeErr(w, http.StatusBadRequest, "agent is required")
		return
	}
	key := channel + "/" + agent
	reply := func(threads []db.ThreadUnread, replaced bool) {
		writeJSON(w, http.StatusOK, map[string]any{"agent": agent, "threads": threads, "replaced": replaced})
	}

	wait, _ := strconv.Atoi(q.Get("wait"))
	if wait <= 0 {
		s.asking.set(key, false, time.Now()) // it is at work
		threads, err := d.Unread(agent, q.Get("direct") == "1")
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		if q.Get("once") == "1" && len(threads) > 0 && !s.notices.tell(key, threads[0].LastID, time.Now()) {
			threads = []db.ThreadUnread{}
		}
		_, fresh := s.fresh.LoadAndDelete(key)
		writeJSON(w, http.StatusOK, map[string]any{"agent": agent, "threads": threads, "replaced": false, "fresh": fresh})
		return
	}

	ctx, done := s.notices.listen(r.Context(), key)
	defer done()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(min(wait, 300))*time.Second)
	defer cancel()
	for {
		signal := s.postSignal()
		if now, err := d.Standing(agent, 0); err == nil && now.Name != agent {
			agent, key = now.Name, channel+"/"+now.Name
		}
		threads, err := d.Unread(agent, true)
		if err == nil && len(threads) > 0 {
			select {
			case <-time.After(wakeSettle):
				threads, err = d.Unread(agent, true)
			case <-ctx.Done():
			}
		}
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		if ctx.Err() == nil && len(threads) > 0 && s.notices.wake(key, threads[0].LastID, time.Now()) {
			reply(threads, false)
			return
		}
		select {
		case <-signal:
		case <-ctx.Done():
			reply([]db.ThreadUnread{}, errors.Is(ctx.Err(), context.Canceled))
			return
		}
	}
}

// receipt says how far an agent has read a thread, and up to which message it
// knows that it has mail.
type receipt struct {
	Read int64 `json:"read"`
	Told int64 `json:"told"`
}

// handleReceipts reports what each agent has seen of a thread.
func (s *Server) handleReceipts(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	thread := r.URL.Query().Get("thread")
	if thread == "" {
		writeErr(w, http.StatusBadRequest, "thread is required")
		return
	}
	cursors, err := d.Cursors(thread)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	list, err := d.ListAgents()
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	out := map[string]receipt{}
	s.notices.mu.Lock()
	for _, a := range list {
		key := channel + "/" + a.Name
		out[a.Name] = receipt{Read: cursors[a.Name], Told: max(s.notices.told[key].id, s.notices.woken[key])}
	}
	s.notices.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"receipts": out})
}
