package api

import (
	"slices"
	"sync"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

// lineKept is how long someone who stopped waiting keeps their place: an agent
// waits in several calls, and thinks in between.
const lineKept = time.Minute

// lockLine is who waits for locks, in the order they came.
type lockLine struct {
	mu    sync.Mutex
	waits []*lockWait
}

type lockWait struct {
	channel, key, path, agent string
	calls                     int // waiting right now
	left                      time.Time
	on                        string // who is in the way
}

func overlap(a, b string) bool { return locks.Covers(a, b) || locks.Covers(b, a) }

// join takes a place in the line, or the earlier one of the same agent.
func (l *lockLine) join(channel, key, path, agent string) *lockWait {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waits = slices.DeleteFunc(l.waits, func(w *lockWait) bool { return w.calls == 0 && time.Since(w.left) > lineKept })
	for _, w := range l.waits {
		if w.channel == channel && w.key == key && w.agent == agent {
			w.calls++
			return w
		}
	}
	w := &lockWait{channel: channel, key: key, path: path, agent: agent, calls: 1}
	l.waits = append(l.waits, w)
	return w
}

// leave ends a call. Whoever got the lock is out of the line.
func (l *lockLine) leave(w *lockWait, got bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w.on = ""
	if got {
		l.waits = slices.DeleteFunc(l.waits, func(o *lockWait) bool { return o == w })
		return
	}
	if w.calls--; w.calls <= 0 {
		w.calls, w.left = 0, time.Now()
	}
}

// ahead returns who waits for the same files, came before agent and is not
// waiting for them in turn: that one could never go first.
func (l *lockLine) ahead(channel, key, agent string) *lockWait {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.waits {
		if w.channel != channel || !overlap(w.key, key) {
			continue
		}
		if w.agent == agent {
			return nil
		}
		if w.calls > 0 && !l.leadsTo(channel, w.agent, agent, nil) {
			return w
		}
	}
	return nil
}

// blocked notes who is in the way of w, and returns what that one waits for if
// the chain leads back to w's agent, so that neither would ever get on.
func (l *lockLine) blocked(w *lockWait, by string) (circle string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w.on = by
	for _, o := range l.waits {
		if o.channel == w.channel && o.agent == by && o.on != "" && (o.on == w.agent || l.leadsTo(w.channel, o.on, w.agent, nil)) {
			return o.path
		}
	}
	return ""
}

// leadsTo reports whether from waits for to, directly or through others.
func (l *lockLine) leadsTo(channel, from, to string, seen []string) bool {
	if slices.Contains(seen, from) {
		return false
	}
	for _, w := range l.waits {
		if w.channel == channel && w.agent == from && w.on != "" && (w.on == to || l.leadsTo(channel, w.on, to, append(seen, from))) {
			return true
		}
	}
	return false
}
