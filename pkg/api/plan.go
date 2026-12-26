package api

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/Yash-Awasthi/open-board/pkg/db"
)

const maxPlan = 50

// alike is the similarity, from 0 to 1, at which two titles probably mean one thing.
const alike = 0.7

var fillers = strings.Fields("a an and at by for from in into is it of on or so that the this to when with")

func titleWords(title string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(title), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if !slices.Contains(fillers, w) {
			out[w] = true
		}
	}
	return out
}

// similar lists the tasks of the project whose titles say much the same. Two
// sessions that find one bug would each add a task for it.
func similar(title, project string, among []db.Task) []db.Task {
	words := titleWords(title)
	var out []db.Task
	for _, t := range among {
		theirs := titleWords(t.Title)
		if t.Project != project || len(words) < 2 || len(theirs) < 2 || len(out) == 3 {
			continue
		}
		both := 0
		for w := range words {
			if theirs[w] {
				both++
			}
		}
		jaccard := float64(both) / float64(len(words)+len(theirs)-both)
		cosine := float64(both) / math.Sqrt(float64(len(words)*len(theirs)))
		if (jaccard+cosine)/2 >= alike {
			out = append(out, t)
		}
	}
	return out
}

// handleTaskPlan adds several tasks at once. After numbers the ones, from 1, that
// a task needs; only earlier ones, so a plan cannot wait on itself.
func (s *Server) handleTaskPlan(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var req struct {
		taskRequest
		Tasks []struct {
			Title string `json:"title"`
			After []int  `json:"after"`
		} `json:"tasks"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if !validName(req.Thread, 64) || len(req.Tasks) == 0 || len(req.Tasks) > maxPlan {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("thread and 1 to %d tasks are required", maxPlan))
		return
	}
	// All of it is checked before any of it is added.
	for i, t := range req.Tasks {
		err := refuseCredentials(t.Title)
		if strings.TrimSpace(t.Title) == "" {
			err = badRequest("task %d has no title", i+1)
		}
		for _, n := range t.After {
			if n < 1 || n > i {
				err = badRequest("task %d can only need tasks above it, not %d", i+1, n)
			}
		}
		if err != nil {
			writeBoardErr(w, err)
			return
		}
	}
	var added []db.Task
	for _, t := range req.Tasks {
		one := req.taskRequest
		one.ID, one.Title = "", t.Title
		if len(t.After) > 0 {
			var ids []string
			for _, n := range t.After {
				ids = append(ids, added[n-1].ID)
			}
			one.Depends = strings.Join(ids, ",") // what the plan waits on, these wait on already
		}
		task, err := s.createTask(d, channel, one)
		if err != nil {
			if len(added) > 0 {
				s.notifyPost()
				err = fmt.Errorf("only %d tasks were added, up to %s: %w", len(added), added[len(added)-1].ID, err)
			}
			writeBoardErr(w, err)
			return
		}
		added = append(added, *task)
		s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: task})
	}
	out := map[string]any{"tasks": added}
	if by := strings.TrimSpace(req.By); added[0].Assignee != "" && by != "" {
		first := &added[0]
		s.tell(d, channel, first, []string{first.Assignee}, by, "note",
			fmt.Sprintf("note: @%s %d tasks are for you, %s to %s", first.Assignee, len(added), first.ID, added[len(added)-1].ID), out)
	}
	s.notifyPost()
	writeJSON(w, http.StatusCreated, out)
}
