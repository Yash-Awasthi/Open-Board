package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/grammar"
	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

// lockRecheck is how often a waiter looks again without a release to prompt it,
// since a holder that crashes announces nothing.
const lockRecheck = 5 * time.Second

// acquireLock takes a lock, waiting up to wait for a holder to let go. A lock
// whose holder's session has closed is taken over at once.
func (s *Server) acquireLock(ctx context.Context, d *db.DB, channel, path, task, agent string, wait time.Duration) (*db.FileLock, error) {
	locker := locks.New(d)
	deadline := time.Now().Add(wait)
	for waited := false; ; waited = true {
		signal := s.postSignal()
		lock, err := locker.Acquire(path, task, agent)
		if err == nil && waited && ctx.Err() != nil {
			_, _ = locker.Release(path, agent, false) // nobody is left to hold it
			return nil, ctx.Err()
		}
		var held *locks.HeldError
		if err == nil || !errors.As(err, &held) || held.Holder == nil {
			return lock, err
		}
		if s.abandoned(d, held.Holder.OwnerAgent) {
			if ok, rerr := locker.Release(held.Holder.FilePath, held.Holder.OwnerAgent, false); rerr != nil {
				return nil, rerr
			} else if ok {
				s.announce(d, channel, fmt.Sprintf("@%s your lock on %s passed to @%s because your session had closed",
					held.Holder.OwnerAgent, held.Holder.FilePath, agent))
			}
			continue
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, err
		}
		timer := time.NewTimer(min(remaining, lockRecheck))
		select {
		case <-signal:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		timer.Stop()
	}
}

// abandoned reports whether agent was an MCP session whose process is gone. A
// name without a known process may be a CLI user, so it never counts.
func (s *Server) abandoned(d *db.DB, agent string) bool {
	list, err := d.ListAgents()
	if err != nil {
		return false
	}
	for _, a := range list {
		if a.Name == agent {
			return a.HostPID > 0 && a.PID > 0 && !agents.Alive(a.PID)
		}
	}
	return false
}

// dropOldLocks frees what a closed session locked before a different one takes
// its name. Otherwise the files would stay locked by someone who does not know.
func (s *Server) dropOldLocks(d *db.DB, name, session string, pid int) error {
	list, err := d.ListAgents()
	if err != nil {
		return err
	}
	for _, a := range list {
		if a.Name != name || a.PID == pid || session != "" && a.Session == session || !s.abandoned(d, name) {
			continue
		}
		if n, err := d.ReleaseLocksForAgent(name); err != nil {
			return err
		} else if n > 0 {
			s.notifyPost()
		}
	}
	return nil
}

// announce posts a note from the board itself.
func (s *Server) announce(d *db.DB, channel, text string) {
	event, err := d.AppendEvent(channel, db.HomeThread, "open-board", "note", text, grammar.ExtractMentions(text), "")
	if err != nil {
		s.logf("announce failed: %v", err)
		return
	}
	s.Broadcast(envelope{Channel: channel, Type: "message.posted", Event: event})
	s.notifyPost()
}

// quietAfter is how long mail may lie unread before its reader counts as busy.
var quietAfter = 10 * time.Minute

// absent lists the mentioned agents nobody is running, those that never joined,
// and those running but not reading their mail, unless this board starts agents
// on a mention. People come and go unseen, so "human" never counts.
func (s *Server) absent(d *db.DB, mentions []string) (away, unknown, quiet []string) {
	if len(mentions) == 0 || s.Wake != nil && s.Wake.Enabled() {
		return nil, nil, nil
	}
	list, err := d.ListAgents()
	if err != nil {
		return nil, nil, nil
	}
	here := map[string]bool{"all": true, "human": true}
	running := map[string]string{}
	for _, a := range list {
		name := strings.ToLower(a.Name)
		alive := a.PID > 0 && agents.Alive(a.PID)
		here[name] = here[name] || a.PID == 0 || alive
		if alive {
			running[name] = a.Name
		}
	}
	for _, m := range mentions {
		name := strings.TrimPrefix(m, "@")
		switch alive, known := here[name]; {
		case !known:
			unknown = append(unknown, name)
		case !alive:
			away = append(away, name)
		case running[name] != "":
			if since, err := d.UnreadSince(running[name]); err == nil && !since.IsZero() && time.Since(since) > quietAfter {
				quiet = append(quiet, name)
			}
		}
	}
	return away, unknown, quiet
}

// startWaiting marks agent as blocked on its inbox until the returned func runs.
func (s *Server) startWaiting(key string) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting == nil {
		s.waiting = map[string]int{}
	}
	s.waiting[key]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.waiting[key]--; s.waiting[key] <= 0 {
			delete(s.waiting, key)
		}
	}
}

// unblockedBy lists the queued tasks that were waiting for a finished one.
func unblockedBy(d *db.DB, taskID string) []string {
	list, err := d.ListTasks("", db.StateQueued)
	if err != nil {
		return nil
	}
	var ids []string
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].DependsOn == taskID {
			ids = append(ids, list[i].ID)
		}
	}
	return ids
}
