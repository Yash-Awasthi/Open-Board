package mcp

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

// Tool replies are read by a model and paid for by the token, so they are one
// line per item rather than the broker's JSON.

const (
	maxTaskLines  = 30
	maxOffline    = 10
	maxThreads    = 20
	recentlyAlive = 24 * time.Hour
	staleMail     = 10 * time.Minute
)

type agentRow struct {
	Name     string    `json:"name"`
	State    string    `json:"state"`
	LastSeen time.Time `json:"last_seen"`
	Alive    *bool     `json:"alive,omitempty"`
	Waiting  bool      `json:"waiting"`
	Folder   string    `json:"folder"`
	Editing  string    `json:"editing"`
	Asking   bool      `json:"asking"`

	UnreadSince time.Time `json:"unread_since"`

	Limit *usageLimit `json:"limit"`

	Role    string `json:"role"`
	Retired bool   `json:"retired"`
}

type goalRow struct {
	Thread string `json:"thread"`
	Agent  string `json:"agent"`
	Text   string `json:"text"`
	Met    bool   `json:"met"`
}

const maxGoals = 10

// formatGoals lists the goals of room, or of every room.
func formatGoals(goals []goalRow, room string) string {
	var lines []string
	for _, g := range goals {
		if room != "" && g.Thread != room {
			continue
		}
		if len(lines) == maxGoals {
			lines = append(lines, "more goals; name a room")
			break
		}
		line := "goal of " + g.Thread
		if g.Agent != "" {
			line = "goal of @" + g.Agent + " in " + g.Thread
		}
		if g.Met {
			line += " (met)"
		}
		lines = append(lines, line+": "+quote(g.Text))
	}
	return strings.Join(lines, "\n")
}

type usageLimit struct {
	Name   string    `json:"name"`
	Used   int       `json:"used"`
	Resets time.Time `json:"resets"`
}

func (l usageLimit) String() string {
	at := l.Resets.Local()
	layout := "15:04"
	if time.Until(at) > 20*time.Hour {
		layout = "01-02 15:04"
	}
	return fmt.Sprintf("%d%% of its %s limit, until %s", l.Used, quote(l.Name), at.Format(layout))
}

// runRow is a build or test suite that has its share of the machine or waits for it.
type runRow struct {
	Label   string `json:"label"`
	Folder  string `json:"folder"`
	Cores   int    `json:"cores"`
	Waiting bool   `json:"waiting"`
	Seconds int    `json:"seconds"`
}

func formatRuns(runs []runRow) string {
	lines := make([]string, len(runs))
	for i, r := range runs {
		state := fmt.Sprintf("running (cores: %d)", r.Cores)
		if r.Waiting {
			state = "waiting for cores"
		}
		lines[i] = fmt.Sprintf("%s %s for %s in %s", quote(r.Label), state, shortAge(time.Duration(r.Seconds)*time.Second), quote(r.Folder))
	}
	return strings.Join(lines, "\n")
}

// here reports whether the agent is running, or was seen lately if that is all
// the board knows.
func (a agentRow) here(now time.Time) bool {
	if a.Alive != nil {
		return *a.Alive
	}
	return now.Sub(a.LastSeen) <= recentlyAlive
}

type taskRow struct {
	ID         string     `json:"id"`
	Thread     string     `json:"thread"`
	Title      string     `json:"title"`
	Contract   string     `json:"contract_interface"`
	State      string     `json:"state"`
	Owner      string     `json:"owner"`
	LeaseUntil *time.Time `json:"lease_until"`
	Priority   *int       `json:"priority"`
	Assignee   string     `json:"assignee"`
	Project    string     `json:"project"`
	WaitingOn  []string   `json:"waiting_on"`
	Offered    string     `json:"offered"`
	Version    int64      `json:"version"`
	DueAt      *time.Time `json:"due_at"`
}

type lockRow struct {
	Path  string `json:"file_path"`
	Task  string `json:"owner_task"`
	Agent string `json:"owner_agent"`
}

type threadRow struct {
	Thread string `json:"thread"`
	Events int64  `json:"events"`
}

// line describes a task to someone working in the repository here.
func (t taskRow) line(here string) string {
	open := t.State != "done" && t.State != "failed"
	s := t.ID + " " + t.State
	if t.Priority != nil && *t.Priority != 2 && open {
		s += fmt.Sprintf(" P%d", *t.Priority)
	}
	if t.Owner != "" {
		s += " @" + t.Owner
	}
	if t.LeaseUntil != nil && open {
		s += " until " + t.LeaseUntil.Local().Format("15:04")
	}
	if t.DueAt != nil && (t.State == "claimed" || t.State == "working") {
		if s += " due " + t.DueAt.Local().Format("15:04"); t.DueAt.Before(time.Now()) {
			s += " OVERDUE"
		}
	}
	s += ": " + quote(t.Title)
	if len(t.WaitingOn) > 0 {
		s += " (waits on " + strings.Join(t.WaitingOn, ", ") + ")"
	}
	if t.Offered != "" {
		s += " (offered to @" + t.Offered + ")"
	} else if t.Assignee != "" && t.Assignee != t.Owner && open {
		s += " (for @" + t.Assignee + ")"
	}
	if t.Project != "" && t.Project != here && open {
		s += " (in " + quote(t.Project) + ")"
	}
	if t.Contract != "" && open {
		s += " | contract: " + quote(t.Contract)
	}
	return s
}

// formatAgents gives reachable agents a line each and the rest only a name:
// a board keeps every name it ever saw.
func formatAgents(agents []agentRow, me string, now time.Time) string {
	lines := []string{"you are @" + me}
	var offline, retired []string
	for _, a := range agents {
		if a.Name == me {
			if a.Role != "" {
				lines[0] += ", " + a.Role
			}
			continue
		}
		if a.Retired {
			retired = append(retired, "@"+a.Name)
			continue
		}
		idle := now.Sub(a.LastSeen)
		if !a.here(now) {
			offline = append(offline, "@"+a.Name)
			continue
		}
		if a.Role != "" {
			a.Name += " (" + a.Role + ")"
		}
		line := "@" + a.Name + " waiting for a message"
		if !a.Waiting {
			line = fmt.Sprintf("@%s %s, seen %s ago", a.Name, a.State, shortAge(idle))
		}
		if a.Asking {
			line += ", waiting for its user"
		}
		if a.Limit != nil {
			line += ", has used " + a.Limit.String()
		}
		if a.Folder != "" {
			line += ", in " + quote(a.Folder)
		}
		if a.Editing != "" {
			line += ", editing " + quote(a.Editing)
		}
		if unread := now.Sub(a.UnreadSince); !a.UnreadSince.IsZero() && unread > staleMail {
			line += ", mail unread for " + shortAge(unread)
		}
		lines = append(lines, line)
	}
	if n := len(offline); n > 0 {
		if n > maxOffline {
			offline = append(offline[:maxOffline], fmt.Sprintf("+%d more", n-maxOffline))
		}
		lines = append(lines, "offline: "+strings.Join(offline, " "))
	}
	if n := len(retired); n > 0 {
		if n > maxOffline {
			retired = append(retired[:maxOffline], fmt.Sprintf("+%d more", n-maxOffline))
		}
		lines = append(lines, "retired: "+strings.Join(retired, " "))
	}
	return strings.Join(lines, "\n")
}

func shortAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh", int(d.Hours()))
}

// formatTasks lists tasks, then how many more and how many closed ones there are.
func formatTasks(tasks []taskRow, more, closed int, here string) string {
	var lines []string
	for _, t := range tasks {
		lines = append(lines, t.line(here))
	}
	if more > 0 {
		lines = append(lines, fmt.Sprintf("+%d more tasks", more))
	}
	if closed > 0 {
		lines = append(lines, fmt.Sprintf("%d closed tasks", closed))
	}
	return strings.Join(lines, "\n")
}

// formatLocks shortens paths under the client's own folder.
func (s *session) formatLocks(held []lockRow) string {
	lines := make([]string, len(held))
	here := s.absPath(".")
	for i, l := range held {
		path := l.Path
		if rel, err := filepath.Rel(here, path); s.c.PID > 0 && !locks.IsName(path) && err == nil && filepath.IsLocal(rel) {
			path = rel
		}
		lines[i] = "locked " + quote(path) + " @" + l.Agent
		if l.Task != "" {
			lines[i] += " (" + quote(l.Task) + ")"
		}
	}
	return strings.Join(lines, "\n")
}

func formatThreads(threads []threadRow) string {
	if len(threads) == 0 {
		return ""
	}
	var names []string
	for i, t := range threads {
		if i == maxThreads {
			names = append(names, fmt.Sprintf("+%d more", len(threads)-maxThreads))
			break
		}
		names = append(names, fmt.Sprintf("%s (%d)", t.Thread, t.Events))
	}
	return "rooms: " + strings.Join(names, ", ")
}
