package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
)

// GateInterval is how often the broker asks GitHub about gates.
const GateInterval = time.Minute

const (
	maxGateChecks = 20 // a round
	// gatePatience is how many failed looks in a row are worth telling: the
	// network comes and goes.
	gatePatience = 3
)

// runGH asks GitHub as the user, with the gh program they signed in to.
var runGH = func(ctx context.Context, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "gh", args...).Output()
	var exit *exec.ExitError
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return nil, errors.New("the gh program is not installed")
	case errors.As(err, &exit):
		line, _, _ := strings.Cut(strings.TrimSpace(string(exit.Stderr)), "\n")
		return nil, errors.New("gh: " + cut(line, 150))
	}
	return out, err
}

// lookAt reports whether a gate is met, or why it will not be unless something
// changes. With neither it is still open.
func lookAt(ctx context.Context, gate string) (met bool, failed string, err error) {
	kind, repo, number, ok := db.OnGitHub(gate)
	if !ok {
		return false, "", nil
	}
	fields := map[string]string{"pr": "state", "run": "status,conclusion"}[kind]
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := runGH(ctx, kind, "view", number, "--repo", repo, "--json", fields)
	if err != nil {
		return false, "", err
	}
	var now struct{ State, Status, Conclusion string }
	if err := json.Unmarshal(out, &now); err != nil {
		return false, "", errors.New("gh gave no usable answer")
	}
	switch {
	case now.State == "MERGED", now.Conclusion == "success", now.Conclusion == "skipped":
		return true, "", nil
	case now.State == "CLOSED":
		return false, "was closed without a merge", nil
	case now.Status == "completed":
		return false, "ended with " + now.Conclusion, nil
	}
	return false, "", nil
}

// CheckGates looks at what queued tasks wait for off the board, and tells whom it
// concerns when a task can start or a gate has failed. A failed one is looked at
// again, since a run can be repeated.
func (s *Server) CheckGates(ctx context.Context, channel string) error {
	d, err := s.Store.Get(channel)
	if err != nil {
		return err
	}
	list, err := d.ListTasks("", db.StateQueued)
	if err != nil {
		return err
	}
	if err := d.FillWaiting(list); err != nil {
		return err
	}
	var gates []string
	for _, t := range list {
		for _, id := range db.SplitDeps(t.DependsOn) {
			// What came to pass by itself, a time, is no longer in WaitingOn.
			if db.IsGate(id) && !slices.Contains(gates, id) {
				gates = append(gates, id)
			}
		}
	}
	checks, opened := 0, []string{}
	for _, gate := range gates {
		waited := func(t db.Task) bool { return slices.Contains(t.WaitingOn, gate) }
		met, failed := !slices.ContainsFunc(list, waited), ""
		if !met {
			if checks++; checks > maxGateChecks || strings.HasPrefix(gate, "until:") {
				continue
			}
			if met, failed, err = lookAt(ctx, gate); ctx.Err() != nil {
				return ctx.Err()
			}
			if s.gateTrouble == nil {
				s.gateTrouble = map[string]int{}
			}
			if err == nil {
				delete(s.gateTrouble, gate)
			} else if s.gateTrouble[gate]++; s.gateTrouble[gate] >= gatePatience {
				failed = "cannot be checked: " + err.Error()
			}
			if !met && failed == "" {
				continue
			}
		}
		news, err := d.SetGate(gate, met, failed)
		if err != nil {
			return err
		}
		switch {
		case news && met:
			opened = append(opened, gate)
		case news:
			for _, t := range list {
				if waited(t) {
					s.tell(d, channel, &t, []string{strings.ToLower(t.Author)}, "board", "help",
						fmt.Sprintf("help: %s waits on %s, which %s", t.ID, gate, failed), map[string]any{})
				}
			}
			s.notifyPost()
		}
	}
	if len(opened) == 0 {
		return nil
	}
	if err := d.FillWaiting(list); err != nil {
		return err
	}
	for _, t := range list {
		var through []string
		for _, id := range db.SplitDeps(t.DependsOn) {
			if slices.Contains(opened, id) {
				through = append(through, id)
			}
		}
		if len(through) == 0 || len(t.WaitingOn) > 0 {
			continue
		}
		to := t.Assignee
		if to == "" {
			to = strings.ToLower(t.Author)
		}
		s.tell(d, channel, &t, []string{to}, "board", "note",
			fmt.Sprintf("note: %s can start now: %s", t.ID, strings.Join(through, ", ")), map[string]any{})
	}
	s.notifyPost()
	return nil
}

// RunGates checks the gates of every channel until ctx ends.
func (s *Server) RunGates(ctx context.Context) {
	tick := time.NewTicker(GateInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for _, channel := range s.Store.Channels() {
			if err := s.CheckGates(ctx, channel); err != nil && ctx.Err() == nil {
				s.logf("gates of %s: %v", channel, err)
			}
		}
	}
}
