package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// standing takes over a name that the session was given since its last call, and
// refuses to go on for one that lost its place.
func (s *session) standing(ctx context.Context) error {
	me := s.me()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var now struct {
		Name     string `json:"name"`
		Retired  bool   `json:"retired"`
		Replaced bool   `json:"replaced"`
	}
	q := url.Values{"name": {me}, "pid": {strconv.Itoa(s.c.PID)}}
	if s.c.call(ctx, http.MethodGet, "/api/members?"+q.Encode(), nil, &now) != nil || now.Name == "" {
		return nil // the call itself says what is wrong
	}
	switch {
	case now.Retired:
		return errors.New("you, @" + now.Name + ", have been retired from this board. Stop, and tell your user")
	case now.Replaced:
		return errors.New("another session has taken over as @" + now.Name + ". Stop, and tell your user")
	}
	s.rename(me, now.Name)
	return nil
}

func (s *session) rename(from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent == from || s.agent == "" && from == "agent" && to != from {
		s.agent = to
	}
}

// joinCode finds the code in the message that ob invite tells a chat to send.
func joinCode(message string) (string, bool) {
	message = strings.TrimSpace(message)
	if len(message) < 5 || !strings.EqualFold(message[:5], "join:") {
		return "", false
	}
	return strings.TrimSpace(message[5:]), true
}

// redeem takes the place that a join code is for.
func (s *session) redeem(ctx context.Context, code string) (string, error) {
	var out struct {
		Invite struct{ Name, Role, Room, Note, By string }
		Goals  []goalRow
		Tasks  []string
	}
	me := s.me()
	err := s.c.call(ctx, http.MethodPost, "/api/members", map[string]any{"op": "join", "name": me, "code": code,
		"pid": s.c.PID, "session": s.c.Session, "host_pid": s.c.HostPID, "folder": s.folder()}, &out)
	if err != nil {
		return "", err
	}
	s.rename(me, out.Invite.Name)
	text := "you are @" + out.Invite.Name + " now"
	if out.Invite.Role != "" {
		text += ", " + out.Invite.Role
	}
	if out.Invite.Room != "" {
		s.setRoom(out.Invite.Room)
		text += ", in room " + out.Invite.Room
	}
	if goals := formatGoals(out.Goals, ""); goals != "" {
		text += "\n" + goals
	}
	if len(out.Tasks) > 0 {
		text += "\nyour tasks: " + strings.Join(out.Tasks, ", ")
	}
	if out.Invite.Note != "" {
		text += "\n@" + out.Invite.By + " asks: " + quote(out.Invite.Note)
	}
	return text, nil
}
