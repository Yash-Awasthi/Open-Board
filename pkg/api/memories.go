package api

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/grammar"
)

const maxMemory = 600 // bytes

var (
	memoryKey = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]{0,39}):\s+`)
	notInKey  = regexp.MustCompile(`[^a-z0-9]+`)
)

// remember carries out remember: and forget: messages and returns the key.
func remember(d *db.DB, project, actor string, p *grammar.ParsedMessage) (string, error) {
	if project == "" {
		return "", badRequest("%s: works only for a session in a git repository", p.Verb)
	}
	text := strings.TrimSpace(p.Argument)
	for _, m := range p.Mentions { // whom the message was sent to
		if strings.HasSuffix(strings.ToLower(text), " "+m) {
			text = strings.TrimSpace(text[:len(text)-len(m)])
		}
	}
	if p.Verb == "forget" {
		key := strings.ToLower(text)
		found, err := d.Forget(project, key)
		if err == nil && !found {
			err = &boardError{code: http.StatusNotFound, msg: "nothing is kept as " + key}
		}
		return key, err
	}
	key := ""
	if m := memoryKey.FindStringSubmatch(text); m != nil {
		key, text = m[1], strings.TrimSpace(text[len(m[0]):])
	} else {
		words := strings.Fields(notInKey.ReplaceAllString(strings.ToLower(text), " "))
		key = strings.Join(words[:min(len(words), 5)], "-")
		key = strings.Trim(key[:min(len(key), 40)], "-")
	}
	switch {
	case key == "":
		return "", badRequest("remember: needs a name in front, as in remember: auth: <fact>")
	case text == "" || len(text) > maxMemory:
		return "", badRequest("a note holds 1 to %d bytes: every session reads it", maxMemory)
	}
	return key, d.Remember(project, db.Memory{Key: key, Text: text, Author: actor})
}

// handleMemories lists what sessions of a project start with.
func (s *Server) handleMemories(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	_, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	list, err := d.Memories(r.URL.Query().Get("project"))
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"memories": list})
}
