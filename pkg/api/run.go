package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/station"
)

// runRecheck is how often a waiting run looks again unprompted: memory that
// comes free announces nothing.
const runRecheck = 2 * time.Second

// handleRun gives a heavy command its turn. The answer is a line for each change
// of its place, then one with the cores it got. The turn ends with the connection.
func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req struct {
		Label   string `json:"label"`
		Folder  string `json:"folder"`
		Cores   int    `json:"cores"`
		Started bool   `json:"started"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	run, err := s.Station.Ask(cut(req.Label, 60), cut(req.Folder, 60), req.Cores, req.Started)
	if err != nil {
		writeErr(w, http.StatusTooManyRequests, err.Error())
		return
	}
	defer s.Station.Leave(run)
	w.Header().Set("Content-Type", "application/x-ndjson")
	out, answer := http.NewResponseController(w), json.NewEncoder(w)
	tick := time.NewTicker(runRecheck)
	defer tick.Stop()
	var last station.Place
	for {
		if now := s.Station.Place(run); now != last {
			if answer.Encode(now) != nil || out.Flush() != nil {
				return
			}
			last = now
		}
		if last.Granted > 0 {
			<-r.Context().Done()
			return
		}
		select {
		case <-run.Changed():
		case <-tick.C:
		case <-r.Context().Done():
			return
		}
	}
}

func cut(text string, max int) string {
	if runes := []rune(text); len(runes) > max {
		return string(runes[:max])
	}
	return text
}
