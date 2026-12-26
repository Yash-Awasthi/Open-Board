package db

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func memberBoard(t *testing.T, names ...string) *DB {
	t.Helper()
	d, err := OpenFile(filepath.Join(t.TempDir(), "board.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	for i, n := range names {
		if err := d.UpsertAgent(n, "", 100+i, "idle"); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRenameTakesEverythingAlong(t *testing.T) {
	d := memberBoard(t, "codex", "codex-2")
	for _, id := range []string{"held", "meant"} {
		_, err := d.AddTask(Task{ID: id, Channel: "default", Thread: "s", Title: id, Assignee: "codex", Author: "codex"})
		ok(t, err)
	}
	_, err := d.ClaimTask("held", "codex", 60)
	ok(t, err)
	_, _, err = d.AcquireLock("k", "k", "", "codex")
	ok(t, err)
	_, err = d.AppendEvent("default", "chat", "amy", "note", "read", []string{"@codex"}, "")
	ok(t, err)
	ok(t, d.SetCursor("codex", "chat", 1))
	_, err = d.AppendEvent("default", "chat", "amy", "note", "new", []string{"@codex-2", "@codex"}, "")
	ok(t, err)

	if err := d.Rename("codex", "codex-2"); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("took a name in use: %v", err)
	}
	if err := d.Rename("nobody", "x"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("renamed nobody: %v", err)
	}
	ok(t, d.Rename("codex", "api"))
	ok(t, d.Rename("api", "backend"))

	held, err := d.GetTask("held")
	ok(t, err)
	meant, err := d.GetTask("meant")
	ok(t, err)
	if *held.Owner != "backend" || meant.Assignee != "backend" || meant.Author != "backend" {
		t.Fatalf("tasks: %+v %+v", held, meant)
	}
	if locks, _ := d.ListLocks(); locks[0].OwnerAgent != "backend" {
		t.Fatalf("locks: %+v", locks)
	}
	if n, _ := d.UnreadMentions("backend", "chat"); n != 1 {
		t.Fatalf("%d unread, want the new one", n)
	}
	if n, _ := d.UnreadMentions("codex-2", "chat"); n != 1 {
		t.Fatal("a longer name lost its mail")
	}
	for _, old := range []string{"codex", "api", "backend"} {
		if s, err := d.Standing(old, 0); err != nil || s.Name != "backend" {
			t.Fatalf("%s leads to %+v, %v", old, s, err)
		}
	}
	if err := d.Rename("codex-2", "codex"); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("took a name that leads elsewhere: %v", err)
	}
	ok(t, d.Rename("backend", "codex"))
	if s, _ := d.Standing("codex", 0); s.Name != "codex" {
		t.Fatalf("renaming back: %+v", s)
	}
}

func TestRetireFreesWhatTheMemberHeld(t *testing.T) {
	d := memberBoard(t, "amy", "bob")
	ok(t, d.SetRole("amy", RoleLead))
	for _, id := range []string{"held", "offered", "meant", "done"} {
		_, err := d.AddTask(Task{ID: id, Channel: "default", Thread: "s", Title: id})
		ok(t, err)
	}
	for _, id := range []string{"held", "offered", "done"} {
		_, err := d.ClaimTask(id, "amy", 600)
		ok(t, err)
	}
	_, err := d.CompleteTask("done", "amy", false)
	ok(t, err)
	_, err = d.OfferTask("offered", "amy", "bob")
	ok(t, err)
	_, _, err = d.AcquireLock("k", "k", "", "amy")
	ok(t, err)
	ok(t, d.SetGoal(Goal{Thread: "s", Agent: "amy", Text: "x", Author: "bob"}))
	ok(t, d.Retire("amy"))

	for id, want := range map[string][2]string{"held": {"queued", ""}, "offered": {"queued", "bob"}, "done": {"done", ""}} {
		if got, err := d.GetTask(id); err != nil || got.State != want[0] || got.Assignee != want[1] || (got.Owner == nil) != (id != "done") {
			t.Errorf("%s: %+v %v", id, got, err)
		}
	}
	locks, _ := d.ListLocks()
	goals, _ := d.Goals()
	leads, _ := d.Leads()
	if len(locks)+len(goals)+len(leads) != 0 {
		t.Fatalf("left: %v %v %v", locks, goals, leads)
	}
	if s, _ := d.Standing("amy", 0); !s.Retired {
		t.Fatal("not retired")
	}
	ok(t, d.Restore("amy"))
	if s, _ := d.Standing("amy", 0); s.Retired {
		t.Fatal("still retired")
	}
	if err := d.Retire("nobody"); !errors.Is(err, ErrNoMember) {
		t.Fatal(err)
	}
}

func TestJoinCodes(t *testing.T) {
	d := memberBoard(t, "codex", "api")
	later := time.Now().Add(time.Hour)
	ok(t, d.AddInvite("first", Invite{Name: "api"}, later))
	ok(t, d.AddInvite("second", Invite{Name: "api", Role: RoleLead, Note: "go"}, later))
	ok(t, d.AddInvite("stale", Invite{Name: "old"}, time.Now().Add(-time.Minute)))
	for _, code := range []string{"first", "stale", "never"} {
		if _, err := d.Join(code, "codex", Agent{PID: 100}); !errors.Is(err, ErrBadInvite) {
			t.Fatalf("%s: %v", code, err)
		}
	}
	_, err := d.CreateTask("T1", "default", "s", "x", "", "", "")
	ok(t, err)
	_, err = d.ClaimTask("T1", "codex", 60)
	ok(t, err)
	got, err := d.Join("second", "codex", Agent{PID: 100, Session: "s1"})
	if err != nil || got.Name != "api" || got.Note != "go" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := d.Join("second", "codex", Agent{PID: 100}); !errors.Is(err, ErrBadInvite) {
		t.Fatalf("a code worked twice: %v", err)
	}
	if task, _ := d.GetTask("T1"); *task.Owner != "api" {
		t.Fatalf("the work in hand stayed behind: %+v", task)
	}
	if s, _ := d.Standing("api", 101); !s.Replaced {
		t.Fatal("the earlier session does not learn that it was replaced")
	}
	if s, _ := d.Standing("api", 100); s.Replaced {
		t.Fatal("the new session counts as replaced")
	}
	list, _ := d.ListAgents()
	if len(list) != 1 || list[0].Role != RoleLead || list[0].Session != "s1" {
		t.Fatalf("members: %+v", list)
	}
}
