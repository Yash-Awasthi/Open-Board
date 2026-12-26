package api

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
)

func taskBoard(t *testing.T) (*Server, *db.DB) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	d, err := store.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	return NewServer(store, "default"), d
}

func add(t *testing.T, d *db.DB, task db.Task) {
	t.Helper()
	task.Channel, task.Thread = "default", "s"
	if _, err := d.AddTask(task); err != nil {
		t.Fatal(err)
	}
}

func TestARunningSessionKeepsItsTask(t *testing.T) {
	s, d := taskBoard(t)
	if err := d.UpsertAgent("live", "", os.Getpid(), "working"); err != nil {
		t.Fatal(err)
	}
	if err := d.BindAgent("live", "", os.Getppid(), ""); err != nil {
		t.Fatal(err)
	}
	for id, owner := range map[string]string{"kept": "live", "lost": "cli"} {
		add(t, d, db.Task{ID: id, Title: id})
		if _, err := d.ClaimTask(id, owner, 30); err != nil {
			t.Fatal(err)
		}
		if err := d.ExtendLease(id, owner, time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.ReapTasks("default"); err != nil || n != 1 {
		t.Fatalf("reaped %d, %v; want 1", n, err)
	}
	for id, want := range map[string]string{"kept": db.StateClaimed, "lost": db.StateQueued} {
		got, err := d.GetTask(id)
		if err != nil || got.State != want {
			t.Errorf("%s is %v, %v; want %s", id, got, err, want)
		}
	}
	if got, _ := d.GetTask("kept"); got.LeaseUntil == nil || time.Until(*got.LeaseUntil) < 4*time.Minute {
		t.Errorf("the lease should be renewed: %v", got.LeaseUntil)
	}

	defer func(d time.Duration) { longestSilence = d }(longestSilence)
	longestSilence = 0
	if err := d.ExtendLease("kept", "live", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReapTasks("default"); err != nil || n != 1 {
		t.Fatalf("a session silent for too long keeps its task: %d, %v", n, err)
	}
}

func TestTasksOfAClosedSessionAreFreeAtOnce(t *testing.T) {
	s, d := taskBoard(t)
	if err := d.UpsertAgent("gone", "", 2147483646, "working"); err != nil {
		t.Fatal(err)
	}
	if err := d.BindAgent("gone", "", 7, ""); err != nil {
		t.Fatal(err)
	}
	for id, owner := range map[string]string{"lost": "gone", "held": "cli"} {
		add(t, d, db.Task{ID: id, Title: id})
		if _, err := d.ClaimTask(id, owner, 3600); err != nil {
			t.Fatal(err)
		}
	}
	if s.requeueAbandoned(d, "held", "me") {
		t.Fatal("a holder without a known process may be a person")
	}
	got, err := s.claimNext(context.Background(), d, nextTask{agent: "me", lease: 300})
	if err != nil || got.ID != "lost" {
		t.Fatalf("got %v, %v", got, err)
	}
	if got, err := s.claimNext(context.Background(), d, nextTask{agent: "me", lease: 300}); err == nil {
		t.Fatalf("nothing else is free: %v", got)
	}
}

func TestNextTaskStaysInTheProject(t *testing.T) {
	s, d := taskBoard(t)
	add(t, d, db.Task{ID: "web", Title: "x", Project: "me/web"})
	add(t, d, db.Task{ID: "any", Title: "x"})
	next := func(want nextTask) (string, error) {
		want.agent, want.lease = "a", 300
		got, err := s.claimNext(context.Background(), d, want)
		if err != nil {
			return "", err
		}
		return got.ID, nil
	}
	if id, err := next(nextTask{project: "me/api"}); id != "any" {
		t.Fatalf("got %q, %v", id, err)
	}
	if _, err := next(nextTask{project: "me/api"}); err == nil || !strings.Contains(err.Error(), "1 in other projects") {
		t.Fatalf("another project's task: %v", err)
	}
	if id, err := next(nextTask{project: "me/api", thread: "s"}); id != "web" {
		t.Fatalf("naming the room takes any task in it: %q, %v", id, err)
	}
}

func TestAnAbandonedWaitClaimsNothing(t *testing.T) {
	s, d := taskBoard(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.claimNext(ctx, d, nextTask{agent: "a", lease: 300, wait: time.Minute})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled wait should fail")
	}
	add(t, d, db.Task{ID: "x", Title: "x"})
	if _, err := s.claimNext(ctx, d, nextTask{agent: "a", lease: 300}); err == nil {
		t.Fatal("nobody is left to do the work")
	}
}

func TestOpenTasksLeaveOutTheClosedOnes(t *testing.T) {
	_, d := taskBoard(t)
	for _, id := range []string{"a", "b", "c"} {
		add(t, d, db.Task{ID: id, Title: id, Priority: 2})
	}
	add(t, d, db.Task{ID: "first", Title: "x", Priority: 0})
	if _, err := d.CompleteTask("c", "", true); err != nil {
		t.Fatal(err)
	}
	open, err := d.ListTasks("", db.StateOpen)
	if err != nil || len(open) != 3 || open[0].ID != "first" {
		t.Fatalf("open: %v, %v", open, err)
	}
	if n, err := d.CountTasks("s", true); err != nil || n != 1 {
		t.Fatalf("closed: %d, %v", n, err)
	}
	if n, err := d.CountTasks("elsewhere", false); err != nil || n != 0 {
		t.Fatalf("another room: %d, %v", n, err)
	}
	if recent, err := d.RecentTasks(4); err != nil || recent[3].ID != "c" {
		t.Fatalf("closed tasks come last: %v, %v", recent, err)
	}
}

func TestATaskThatKeepsLosingItsHolderFails(t *testing.T) {
	s, d := taskBoard(t)
	add(t, d, db.Task{ID: "x", Title: "x"})
	lose := func() string {
		t.Helper()
		if _, err := d.ClaimTask("x", "cli", 30); err != nil {
			t.Fatal(err)
		}
		if err := d.ExtendLease("x", "cli", time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		if n, err := s.ReapTasks("default"); err != nil || n != 1 {
			t.Fatalf("reaped %d, %v", n, err)
		}
		got, err := d.GetTask("x")
		if err != nil {
			t.Fatal(err)
		}
		return got.State
	}
	for i := 1; i < db.MaxLost; i++ {
		if got := lose(); got != db.StateQueued {
			t.Fatalf("lost %d times: %s", i, got)
		}
	}
	// Handing it back is not losing it.
	if _, err := d.ClaimTask("x", "cli", 30); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReleaseTask("x", "cli", ""); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < db.MaxLost; i++ {
		if got := lose(); got != db.StateQueued {
			t.Fatalf("lost %d times after a release: %s", i, got)
		}
	}
	if got := lose(); got != db.StateFailed {
		t.Fatalf("the last time: %s", got)
	}
	task, _ := d.GetTask("x")
	notes, err := d.TaskNotes(task, 9)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0].Content, "no longer handed out") {
		t.Fatalf("the room should be told once: %v, %v", notes, err)
	}
	if _, err := s.reopen(d, "x", "me", "", 0); err != nil {
		t.Fatal(err)
	}
	if got := lose(); got != db.StateQueued {
		t.Fatalf("a reopened task starts over: %s", got)
	}
}

func TestAPausedBoardHandsOutNothing(t *testing.T) {
	s, d := taskBoard(t)
	add(t, d, db.Task{ID: "held", Title: "x"})
	add(t, d, db.Task{ID: "free", Title: "x"})
	if _, err := d.ClaimTask("held", "a", 300); err != nil {
		t.Fatal(err)
	}
	for range 2 { // pausing twice changes nothing
		if err := d.SetPaused(true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.ClaimTask("free", "b", 300); !errors.Is(err, db.ErrPaused) {
		t.Fatalf("claim by id: %v", err)
	}
	if _, err := d.ClaimTask("held", "a", 300); err != nil {
		t.Fatalf("its holder goes on: %v", err)
	}
	if _, err := s.claimNext(context.Background(), d, nextTask{agent: "b", lease: 300}); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("claim next: %v", err)
	}

	got := make(chan error, 1)
	go func() {
		_, err := s.claimNext(context.Background(), d, nextTask{agent: "b", lease: 300, wait: 8 * time.Second})
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := d.SetPaused(false); err != nil {
		t.Fatal(err)
	}
	s.notifyPost()
	if err := <-got; err != nil {
		t.Fatalf("a waiting claim goes on when the board does: %v", err)
	}
}

func TestAnOverdueTaskIsReportedToBothSides(t *testing.T) {
	s, d := taskBoard(t)
	add(t, d, db.Task{ID: "T1", Title: "x", Author: "Lead", Due: 10})
	add(t, d, db.Task{ID: "T2", Title: "own", Author: "amy", Due: 10})
	for _, id := range []string{"T1", "T2"} {
		if _, err := d.ClaimTask(id, "amy", 7200); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.remindOverdue(d, time.Now().Add(11*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	mail, err := d.Mentioned("lead", "s", 0, 10)
	if err != nil || len(mail) != 1 || !strings.Contains(mail[0].Content, "T1 is overdue") {
		t.Fatalf("author: %+v %v", mail, err)
	}
	if mail, err = d.Mentioned("amy", "s", 0, 10); err != nil || len(mail) != 2 || strings.Contains(mail[1].Content+mail[0].Content, "@amy asked") {
		t.Fatalf("holder: %+v %v", mail, err)
	}
}

func TestLimitsEndWhenTheyReset(t *testing.T) {
	var l limits
	now := time.Now()
	l.set("default/codex", Limit{Name: "5-hour", Used: 91, Resets: now.Add(time.Hour)})
	if got := l.among("default", []string{"@codex", "@amy"}, now); len(got) != 1 || got["codex"].Used != 91 {
		t.Fatal(got)
	}
	if l.of("default/codex", now.Add(2*time.Hour)) != nil || l.of("other/codex", now) != nil {
		t.Fatal("a limit outlived its window or its channel")
	}
}
