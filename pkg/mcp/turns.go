package mcp

import (
	"context"
	"errors"
)

// errTakenOver ends a wait because the session began a newer one.
var errTakenOver = errors.New("a newer wait took over")

// turn is one call's wait for mail. A client may give up on a call without
// saying so, and what that wait then read would reach nobody. So only the
// newest wait on a room reads, and an older one ends with it, sharing what it got.
type turn struct {
	room string // empty for any
	ctx  context.Context
	stop context.CancelFunc
	next *turn // the one that took over; guarded by session.mu
	got  []event
	done chan struct{} // closed when got is complete
}

func (s *session) beginTurn(ctx context.Context, room string) *turn {
	t := &turn{room: room, done: make(chan struct{})}
	t.ctx, t.stop = context.WithCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	for old := range s.turns {
		if old.room == room || old.room == "" || room == "" {
			old.next = t
			old.stop()
			delete(s.turns, old)
		}
	}
	s.turns[t] = true
	return t
}

func (s *session) endTurn(t *turn) {
	s.mu.Lock()
	delete(s.turns, t)
	s.mu.Unlock()
	t.stop()
	close(t.done)
}

// waitTurn is wait for the newest turn. In an older one it blocks until the newer
// has ended, and returns what that read with errTakenOver.
func (s *session) waitTurn(ctx context.Context, t *turn, seconds int) ([]event, string, bool, error) {
	events, room, more, err := s.wait(t.ctx, t.room, seconds)
	if err != nil {
		s.mu.Lock()
		next := t.next
		s.mu.Unlock()
		if next == nil {
			return nil, "", false, err
		}
		select {
		case <-next.done:
			events, err = next.got, errTakenOver
		case <-ctx.Done():
			return nil, "", false, ctx.Err()
		}
	}
	t.got = append(t.got, events...)
	return events, room, more, err
}
