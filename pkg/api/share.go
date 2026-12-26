package api

import (
	"cmp"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Yash-Awasthi/open-board/pkg/db"
)

// maxShared bounds a board that comes from elsewhere.
const maxShared = 8 << 20

// handleTaskHistory lists how a task came to be what it is.
func (s *Server) handleTaskHistory(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	_, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	t, err := d.GetTask(r.URL.Query().Get("id"))
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	list, err := d.History(t.ID, limit)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": t, "changes": list})
}

// merged tells whom it concerns that the board changed as a whole.
func (s *Server) merged(d *db.DB, channel, from, by string, stopped []db.Held, changes int) {
	for _, h := range stopped {
		_ = d.SetAgentState(h.Owner, "idle")
		s.tell(d, channel, &h.Task, []string{h.Owner}, by, "note",
			fmt.Sprintf("note: @%s stop work on %s: it was closed on %s", h.Owner, h.Task.ID, from), map[string]any{})
	}
	if changes > 0 {
		s.notifyPost()
		s.SendSystem(channel, fmt.Sprintf("%d changes came in from %s", changes, from))
	}
}

// handleShare merges the board with the state that another machine published, and
// records with Done that the result was published in turn.
func (s *Server) handleShare(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var req struct {
		Channel  string `json:"channel"`
		Name     string `json:"name"`
		Project  string `json:"project"`
		By       string `json:"by"`
		Messages bool   `json:"messages"`
		Dry      bool   `json:"dry"`
		Done     bool   `json:"done"`
		Doc      db.Doc `json:"doc"`
	}
	if !decodeUpTo(w, r, &req, maxShared) {
		return
	}
	if req.Project == "" || !strings.HasPrefix(req.Name, "git:") {
		writeErr(w, http.StatusBadRequest, "project and name are required")
		return
	}
	by := cmp.Or(req.By, human)
	if req.Done {
		if err := d.SetBase(req.Name, req.Doc); err != nil {
			writeBoardErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if !req.Dry {
		if err := mayManage(d, by, "share the board"); err != nil {
			writeBoardErr(w, err)
			return
		}
	}
	doc, report, err := d.Merge(channel, db.Share{Name: req.Name, Project: req.Project, Messages: req.Messages, Theirs: req.Doc, Dry: req.Dry})
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	if !req.Dry {
		s.merged(d, channel, strings.Fields(strings.TrimPrefix(req.Name, "git:") + " ?")[0], by, report.Stopped, len(report.Received))
		for from, to := range report.Renamed {
			if t, err := d.GetTask(to); err == nil {
				holder := ""
				if t.Owner != nil {
					holder = *t.Owner
				}
				s.tell(d, channel, t, []string{holder}, by, "note", fmt.Sprintf("note: %s is now %s, as the id was taken on another machine", from, to), map[string]any{})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"doc": doc, "report": report})
}
