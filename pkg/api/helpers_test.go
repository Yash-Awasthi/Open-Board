package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/proof"
	"github.com/Yash-Awasthi/open-board/pkg/wake"
)

func joinAs(t *testing.T, d *db.DB, name, role string) {
	t.Helper()
	if err := d.UpsertAgent(name, "", 0, "idle"); err != nil {
		t.Fatal(err)
	}
	if role != "" {
		if err := d.SetRole(name, role); err != nil {
			t.Fatal(err)
		}
	}
}

func claimAs(t *testing.T, d *db.DB, id, who string) {
	t.Helper()
	if _, err := d.ClaimTask(id, who, 600); err != nil {
		t.Fatal(err)
	}
}

// told returns what mentions who, joined.
func told(t *testing.T, d *db.DB, who string) string {
	t.Helper()
	list, err := d.Mentioned(who, "s", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, e := range list {
		texts = append(texts, e.Content)
	}
	return strings.Join(texts, "\n")
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("still not: %s", what)
		}
	}
}

func sendDone(t *testing.T, s *Server, id, who string, force bool) (int, string) {
	t.Helper()
	body := `{"task_id":"` + id + `","agent":"` + who + `","summary":"tidied"`
	if force {
		body += `,"force":true`
	}
	r := httptest.NewRequest(http.MethodPost, "/api/done", strings.NewReader(body+"}"))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.handleDone(w, r)
	return w.Code, strings.Join(strings.Fields(w.Body.String()), "")
}

func TestTheNextOneAndTheAskerAreTold(t *testing.T) {
	s, d := taskBoard(t)
	for _, name := range []string{"lead", "amy", "bob"} {
		joinAs(t, d, name, "")
	}
	add(t, d, db.Task{ID: "one", Title: "x", Author: "lead", Assignee: "amy"})
	add(t, d, db.Task{ID: "two", Title: "y", Author: "lead", Assignee: "bob", DependsOn: "one"})
	claimAs(t, d, "one", "amy")
	if code, body := sendDone(t, s, "one", "amy", false); code != http.StatusOK || !strings.Contains(body, `"unblocked":["two"]`) {
		t.Fatalf("done: %d %s", code, body)
	}
	if got := told(t, d, "bob"); got != "note: @bob two can start now, as one is done: y" {
		t.Fatalf("bob: %q", got)
	}
	if got := told(t, d, "lead"); got != "" {
		t.Fatalf("the lead is told before all is finished: %q", got)
	}
	claimAs(t, d, "two", "bob")
	two, err := d.GetTask("two")
	if err != nil {
		t.Fatal(err)
	}
	if notes, err := d.ClaimNotes(two); err != nil || len(notes) != 1 || notes[0].Content != "done: one tidied" {
		t.Fatalf("what came before: %v %v", notes, err)
	}
	sendDone(t, s, "two", "bob", false)
	if got := told(t, d, "lead"); got != "note: @lead all you handed out in s is finished, two last" {
		t.Fatalf("the lead: %q", got)
	}
}

func TestWorkOfHelpersIsChecked(t *testing.T) {
	s, d := taskBoard(t)
	s.CheckPath = filepath.Join(t.TempDir(), "check.json")
	check := func(everyone bool, command ...string) {
		t.Helper()
		cfg := proof.Config{Projects: map[string]proof.Rule{"me/app": {Command: command, Dir: t.TempDir(), Everyone: everyone}}}
		if err := cfg.Save(s.CheckPath); err != nil {
			t.Fatal(err)
		}
	}
	state := func(id, want string) func() bool {
		return func() bool {
			task, err := d.GetTask(id)
			return err == nil && task.State == want
		}
	}
	joinAs(t, d, "lead", "")
	joinAs(t, d, "cheap", "helper")
	joinAs(t, d, "dear", "")
	for _, id := range []string{"good", "bad", "mine", "forced"} {
		add(t, d, db.Task{ID: id, Title: id, Author: "lead", Project: "me/app"})
	}
	add(t, d, db.Task{ID: "other", Title: "other", Author: "lead", Project: "me/other"})

	check(false, "go", "version")
	claimAs(t, d, "good", "cheap")
	if code, body := sendDone(t, s, "good", "cheap", false); code != http.StatusAccepted || !strings.Contains(body, `"checking":"goversion"`) {
		t.Fatalf("a helper: %d %s", code, body)
	}
	eventually(t, "good is done", state("good", db.StateDone))

	check(false, "go", "nosuchcommand")
	for _, c := range []struct{ id, who string }{{"mine", "dear"}, {"other", "cheap"}} {
		claimAs(t, d, c.id, c.who)
		if code, body := sendDone(t, s, c.id, c.who, false); code != http.StatusOK {
			t.Fatalf("%s needs no check: %d %s", c.id, code, body)
		}
	}
	claimAs(t, d, "forced", "cheap")
	if code, body := sendDone(t, s, "forced", "cheap", true); code != http.StatusOK {
		t.Fatalf("a supervisor may skip it: %d %s", code, body)
	}

	claimAs(t, d, "bad", "cheap")
	for try := 1; try <= checkTries; try++ {
		if code, body := sendDone(t, s, "bad", "cheap", false); code != http.StatusAccepted {
			t.Fatalf("try %d: %d %s", try, code, body)
		}
		if try < checkTries {
			eventually(t, "the helper is told", func() bool {
				return strings.Count(told(t, d, "cheap"), "bad is not done yet") == try && !s.checks.running["default bad"]
			})
			if !state("bad", db.StateClaimed)() {
				t.Fatal("the helper should keep the task")
			}
		}
	}
	eventually(t, "bad has failed", state("bad", db.StateFailed))
	eventually(t, "the lead is told", func() bool { return strings.Contains(told(t, d, "lead"), "failed: bad did not pass") })
	if got := told(t, d, "lead"); !strings.Contains(got, "nosuchcommand") || strings.Contains(got, "not done yet") {
		t.Fatalf("the lead: %q", got)
	}
}

func TestMailThatCameTooSoonStartsItLater(t *testing.T) {
	s, d := taskBoard(t)
	if os.Getenv("OB_WAKE_FAILS") == "1" {
		os.Exit(3)
	}
	t.Setenv("OB_WAKE_FAILS", "1")
	joinAs(t, d, "amy", "")
	s.Wake = wake.NewLauncher(&wake.Config{Agents: map[string]wake.Agent{
		"cheap": {Command: os.Args[0], Args: []string{"-test.run=TestMailThatCameTooSoonStartsItLater"}, CooldownSeconds: 3600},
	}}, nil, t.TempDir())
	s.Wake.Failed = s.WakeFailed
	waiting := func() int {
		s.late.mu.Lock()
		defer s.late.mu.Unlock()
		return len(s.late.calls)
	}
	s.maybeWake(d, "default", "s", []string{"@cheap", "@all", "@amy"}, "hi", "amy")
	eventually(t, "amy hears of the failure", func() bool {
		return strings.Contains(told(t, d, "amy"), "help: cheap was started for its mail but failed")
	})
	if waiting() != 0 {
		t.Fatal("a start that failed should not be repeated by itself")
	}
	s.maybeWake(d, "default", "s", []string{"@cheap"}, "again", "amy")
	eventually(t, "the second message waits", func() bool { return waiting() == 1 })
}
