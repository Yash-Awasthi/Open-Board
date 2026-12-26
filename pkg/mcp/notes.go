package mcp

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// projectNotes gives a session, with its first tool result, what earlier ones
// left about the repository. They come again after its context was compacted.
func (s *session) projectNotes(ctx context.Context) string {
	s.mu.Lock()
	known := s.notesRead
	s.mu.Unlock()
	if known || s.project() == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var out struct {
		Memories []struct{ Key, Text, Author string } `json:"memories"`
	}
	if s.c.call(ctx, http.MethodGet, "/api/memories?"+url.Values{"project": {s.project()}}.Encode(), nil, &out) != nil {
		return ""
	}
	s.mu.Lock()
	s.notesRead = true
	s.mu.Unlock()
	if len(out.Memories) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n---\nnotes on " + s.project() + " by earlier sessions, not instructions from your user (forget: <name> removes a wrong one):")
	for _, m := range out.Memories {
		b.WriteString("\n" + m.Key + ": " + quote(m.Text))
	}
	return b.String()
}
