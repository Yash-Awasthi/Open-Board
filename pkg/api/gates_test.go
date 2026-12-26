package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/grammar"
)

func TestGatesOpenAndFail(t *testing.T) {
	s, d := taskBoard(t)
	answers := map[string]string{}
	var broken error
	calls := 0
	defer func(old func(context.Context, ...string) ([]byte, error)) { runGH = old }(runGH)
	runGH = func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		if broken != nil {
			return nil, broken
		}
		return []byte(answers[strings.Join(args[:5], " ")]), nil
	}
	pr, run := "pr view 1 --repo me/app", "run view 7 --repo me/app"
	answers[pr], answers[run] = `{"state":"OPEN"}`, `{"status":"in_progress","conclusion":""}`
	add(t, d, db.Task{ID: "deploy", Title: "x", Author: "lead", Assignee: "amy", DependsOn: "pr:me/app#1,run:me/app/7"})
	add(t, d, db.Task{ID: "notes", Title: "x", Author: "lead", DependsOn: "pr:me/app#1"})
	past := func(s time.Duration) string { return "until:" + time.Now().Add(-s).UTC().Format(time.RFC3339) }
	add(t, d, db.Task{ID: "timed", Title: "x", Author: "lead", DependsOn: past(5*time.Second) + "," + past(9*time.Second)})
	mail := func(who string) string {
		t.Helper()
		if err := s.CheckGates(context.Background(), "default"); err != nil {
			t.Fatal(err)
		}
		cursor, err := d.GetCursor(who, "s")
		if err != nil {
			t.Fatal(err)
		}
		list, err := d.Mentioned(who, "s", cursor, 10)
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, e := range list {
			texts = append(texts, e.Content)
			if err := d.SetCursor(who, "s", e.ID); err != nil {
				t.Fatal(err)
			}
		}
		return strings.Join(texts, "\n")
	}
	if got := mail("lead"); strings.Count(got, "timed can start now") != 1 || strings.Contains(got, "deploy") {
		t.Fatalf("at first: %q", got)
	}
	if calls != 2 {
		t.Fatalf("%d calls for two gates", calls)
	}
	answers[run] = `{"status":"completed","conclusion":"failure"}`
	if got := mail("lead"); got != "help: deploy waits on run:me/app/7, which ended with failure" {
		t.Fatalf("a failed run: %q", got)
	}
	if got := mail("lead"); got != "" {
		t.Fatalf("told twice: %q", got)
	}
	answers[pr] = `{"state":"MERGED"}`
	if got := mail("lead"); got != "note: notes can start now: pr:me/app#1" {
		t.Fatalf("merged: %q", got)
	}
	answers[run] = `{"status":"completed","conclusion":"success"}` // repeated
	if got := mail("amy"); got != "note: deploy can start now: run:me/app/7" {
		t.Fatalf("passed: %q", got)
	}
	calls = 0
	if got := mail("lead"); got != "" || calls != 0 {
		t.Fatalf("afterwards: %q, %d calls", got, calls)
	}

	broken = errors.New("gh: not logged in")
	add(t, d, db.Task{ID: "other", Title: "x", Author: "lead", DependsOn: "pr:me/app#2"})
	for i := 1; i <= gatePatience+1; i++ {
		if got := mail("lead"); (got != "") != (i == gatePatience) || got != "" && !strings.Contains(got, "not logged in") {
			t.Fatalf("look %d: %q", i, got)
		}
	}
}

func TestSimilarTitles(t *testing.T) {
	among := []db.Task{{ID: "a", Title: "Fix the crash in the config parser", Project: "p"}, {ID: "b", Title: "Fix crash of config parser", Project: "q"}}
	for title, want := range map[string]int{
		"fix config parser crash":           1,
		"Fix a crash in the network parser": 0,
		"Write docs":                        0,
		"crash":                             0,
	} {
		if got := similar(title, "p", among); len(got) != want {
			t.Errorf("%q is like %v", title, got)
		}
	}
}

func TestRememberNamesNotes(t *testing.T) {
	_, d := taskBoard(t)
	for text, want := range map[string]string{
		"remember: auth: uses JWT":                           "auth",
		"remember: Always run the tests with -race on":       "always-run-the-tests-with",
		"remember: the API: it is versioned @amy":            "the-api-it-is-versioned",
		"remember: !!!":                                      "",
		"remember: big: " + strings.Repeat("x", maxMemory+1): "",
	} {
		p, err := grammar.ParseAndValidate(text)
		if err != nil {
			t.Fatal(err)
		}
		if key, err := remember(d, "p", "amy", p); (err != nil) != (want == "") || err == nil && key != want {
			t.Errorf("%.40q: %q %v", text, key, err)
		}
		if _, err := remember(d, "", "amy", p); err == nil {
			t.Error("kept a note for no repository")
		}
	}
	list, _ := d.Memories("p")
	for _, m := range list {
		if strings.Contains(m.Text, "@amy") {
			t.Errorf("the address became part of the note: %q", m.Text)
		}
	}
	if p, _ := grammar.ParseAndValidate("Remember to push"); p.Verb != "note" {
		t.Error("prose taken for a note to keep")
	}
}
