package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Tool replies are read by a model and paid for by the token, so they are one
// line per item rather than the broker's JSON.

type taskRow struct {
	ID         string     `json:"id"`
	Title      string     `json:"title"`
	Contract   string     `json:"contract_interface"`
	DependsOn  string     `json:"depends_on"`
	State      string     `json:"state"`
	Owner      string     `json:"owner"`
	LeaseUntil *time.Time `json:"lease_until"`
}

func (t taskRow) line() string {
	s := t.ID + " " + t.State
	if t.Owner != "" {
		s += " @" + t.Owner
	}
	if t.LeaseUntil != nil && t.State != "done" && t.State != "failed" {
		s += " until " + t.LeaseUntil.Local().Format("15:04:05")
	}
	s += ": " + t.Title
	if t.DependsOn != "" {
		s += " (after " + t.DependsOn + ")"
	}
	if t.Contract != "" {
		s += " | contract: " + t.Contract
	}
	return s
}

func formatPost(raw json.RawMessage) (string, error) {
	var out struct {
		Event    event             `json:"event"`
		Warnings []json.RawMessage `json:"warnings"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	s := fmt.Sprintf("sent #%d", out.Event.ID)
	for _, w := range out.Warnings {
		s += "\nwarning: " + strings.Trim(string(w), `"`)
	}
	return s, nil
}

func formatInbox(raw json.RawMessage) (string, error) {
	var out struct {
		Events []event `json:"events"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if len(out.Events) == 0 {
		return "no new messages", nil
	}
	return formatEvents(out.Events), nil
}

func formatThreads(raw json.RawMessage) (string, error) {
	var out struct {
		Threads []struct {
			Thread string `json:"thread"`
			Events int64  `json:"events"`
		} `json:"threads"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if len(out.Threads) == 0 {
		return "no threads", nil
	}
	lines := make([]string, len(out.Threads))
	for i, t := range out.Threads {
		lines[i] = fmt.Sprintf("%s (%d)", t.Thread, t.Events)
	}
	return strings.Join(lines, "\n"), nil
}

func formatTasks(raw json.RawMessage) (string, error) {
	var out struct {
		Tasks []taskRow `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if len(out.Tasks) == 0 {
		return "no tasks", nil
	}
	lines := make([]string, len(out.Tasks))
	for i, t := range out.Tasks {
		lines[i] = t.line()
	}
	return strings.Join(lines, "\n"), nil
}

// formatTask renders the task returned by claim and done.
func formatTask(raw json.RawMessage) (string, error) {
	var out struct {
		Task taskRow `json:"task"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return out.Task.line(), nil
}
