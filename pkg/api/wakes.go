package api

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
	"github.com/Yash-Awasthi/open-board/pkg/db"
)

// wakeRetry is how often mail that could not start its agent is looked at again.
const wakeRetry = 20 * time.Second

type wakeCall struct{ channel, thread, name string }

// lateWakes holds the mail that arrived while its agent was open, still running
// or not to be started yet. The agent may close without having read it.
type lateWakes struct {
	mu    sync.Mutex
	calls map[wakeCall]string // the message, for rules that pass it on
	from  map[wakeCall]string // who wrote last, to tell when the start fails
}

func (l *lateWakes) writer(c wakeCall, by string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if by != "" {
		if l.from == nil {
			l.from = map[wakeCall]string{}
		}
		l.from[c] = by
	}
	return l.from[c]
}

func (l *lateWakes) add(c wakeCall, message string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.calls == nil {
		l.calls = map[wakeCall]string{}
	}
	l.calls[c] = message
}

// take empties the list.
func (l *lateWakes) take() map[wakeCall]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	calls := l.calls
	l.calls = nil
	return calls
}

// maybeWake starts a listed agent for each mention, at once or when it can be.
// @all is never allowed to spawn every agent.
func (s *Server) maybeWake(d *db.DB, channel, thread string, mentions []string, message, by string) {
	if s.Wake == nil || !s.Wake.Enabled() {
		return
	}
	for _, mention := range mentions {
		call := wakeCall{channel, thread, strings.ToLower(strings.TrimPrefix(mention, "@"))}
		if call.name != "all" && s.Wake.Starts(call.name) {
			s.late.writer(call, by)
			go s.wake(d, call, message)
		}
	}
}

func (s *Server) wake(d *db.DB, call wakeCall, message string) {
	if now, err := d.Standing(call.name, 0); err == nil && now.Retired {
		return
	}
	// A session that is open gets its mail itself; a second one would have another name.
	if agent, err := d.GetAgent(call.name); err == nil &&
		(agent.PID > 0 && agents.Alive(agent.PID) || agent.PID <= 0 && agent.State == "working") {
		s.late.add(call, message)
		return
	}
	started, err := s.Wake.Wake(call.name, call.channel, call.thread, message)
	switch {
	case err != nil:
		s.WakeFailed(call.name, call.channel, call.thread, err)
	case started:
		s.logf("woke %s for %s/%s", call.name, call.channel, call.thread)
	default:
		s.late.add(call, message)
	}
}

// WakeFailed tells who wrote to an agent that it did not run. It starts nobody,
// or two agents that cannot run would go on starting each other.
func (s *Server) WakeFailed(name, channel, thread string, err error) {
	s.logf("wake %s failed: %v", name, err)
	d, openErr := s.Store.Get(channel)
	if openErr != nil {
		return
	}
	text, mentions := fmt.Sprintf("help: %s was started for its mail but failed (%v); its log is %s-wake.log", name, err, name), []string(nil)
	if by := s.late.writer(wakeCall{channel, thread, name}, ""); by != "" && by != "board" {
		text, mentions = text+" @"+by, []string{"@" + strings.ToLower(by)}
	}
	event, err := d.AppendEvent(channel, thread, "board", "help", text, mentions, "")
	if err != nil {
		s.logf("wake note failed: %v", err)
		return
	}
	s.Broadcast(envelope{Channel: channel, Type: "message.posted", Event: event})
	s.notifyPost()
}

// RunWakes starts agents for mail that had to wait and is still unread, until
// ctx ends.
func (s *Server) RunWakes(ctx context.Context) {
	tick := time.NewTicker(wakeRetry)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for call, message := range s.late.take() {
			d, err := s.Store.Get(call.channel)
			if err != nil || !s.Wake.Starts(call.name) {
				continue
			}
			unread, err := d.Unread(call.name, true)
			if err == nil && slices.ContainsFunc(unread, func(u db.ThreadUnread) bool { return u.Thread == call.thread }) {
				s.wake(d, call, message)
			}
		}
	}
}
