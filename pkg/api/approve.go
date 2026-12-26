package api

import (
	"context"
	"net/http"
	"path/filepath"

	"github.com/Yash-Awasthi/open-board/pkg/slack"
)

// Approver asks the user elsewhere than in the app whether a command may run.
type Approver interface {
	Ask(ctx context.Context, r slack.Request) string
}

// handleApprove answers an app that is about to ask its user for permission. An
// empty decision leaves the question to the app. The caller hangs up once the
// user has answered there.
func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req slack.Request
	if !decodeBody(w, r, &req) {
		return
	}
	decision := ""
	// A command with a key in it must not leave this machine.
	if s.Approver != nil && filepath.IsAbs(req.Folder) && refuseCredentials(req.Command) == nil {
		decision = s.Approver.Ask(r.Context(), req)
	}
	writeJSON(w, http.StatusOK, map[string]any{"decision": decision})
}
