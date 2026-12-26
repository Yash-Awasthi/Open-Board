package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

type receipt struct{ Read, Told int64 }

func (s *session) receipts(ctx context.Context, room string) map[string]receipt {
	var out struct{ Receipts map[string]receipt }
	if s.c.call(ctx, http.MethodGet, "/api/receipts?"+url.Values{"thread": {room}}.Encode(), nil, &out) != nil {
		return nil
	}
	return out.Receipts
}

// seenBy tells how far each recipient got with the messages of ids.
func (s *session) seenBy(ctx context.Context, room string, names []string, ids []int64) (text string) {
	all := s.receipts(ctx, room)
	for _, name := range names {
		r, ok := all[name]
		if !ok || len(ids) == 0 {
			continue
		}
		last := slices.Max(ids)
		switch {
		case r.Read >= last:
			text += "; @" + name + " has read it"
		case r.Told >= last:
			text += "; @" + name + " knows it has mail"
		default:
			text += "; @" + name + " has not seen it yet"
		}
	}
	return text
}

// notReadYet lists which of this agent's own messages are still unread, and by whom.
func (s *session) notReadYet(ctx context.Context, room string, shown []event) string {
	mine := slices.DeleteFunc(slices.Clone(shown), func(e event) bool { return e.ActorID != s.me() || len(e.Mentions) == 0 })
	if len(mine) == 0 {
		return ""
	}
	all := s.receipts(ctx, room)
	var parts []string
	for _, e := range mine {
		for _, m := range e.Mentions {
			name := strings.TrimPrefix(m, "@")
			if r, ok := all[name]; ok && name != s.me() && r.Read < e.ID {
				parts = append(parts, fmt.Sprintf("#%d by @%s", e.ID, name))
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	if n := len(parts); n > 5 {
		parts = append(parts[n-5:], fmt.Sprintf("%d more", n-5))
	}
	return "\n(not read yet: " + strings.Join(parts, ", ") + ")"
}
