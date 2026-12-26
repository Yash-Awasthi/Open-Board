package db

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// A version 2 board gains the session columns and keeps its agents.
func TestMigrateV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.sqlite")
	d, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertAgent("amy", "chat", 1, "idle"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec(`DROP TRIGGER task_added; DROP TRIGGER task_changed; ALTER TABLE tasks DROP COLUMN link;
		DROP INDEX idx_events_mentions;
		ALTER TABLE agents DROP COLUMN session;
		ALTER TABLE agents DROP COLUMN host_pid;
		ALTER TABLE agents DROP COLUMN folder;
		ALTER TABLE tasks DROP COLUMN priority;
		ALTER TABLE tasks DROP COLUMN assignee;
		ALTER TABLE tasks DROP COLUMN project;
		ALTER TABLE tasks DROP COLUMN author; ALTER TABLE tasks DROP COLUMN due; ALTER TABLE tasks DROP COLUMN due_at; ALTER TABLE tasks DROP COLUMN late; ALTER TABLE tasks DROP COLUMN offered;
		ALTER TABLE tasks DROP COLUMN version;
		ALTER TABLE tasks DROP COLUMN lost;
		DROP TABLE settings;
		ALTER TABLE agents DROP COLUMN role; ALTER TABLE agents DROP COLUMN retired; ALTER TABLE agents DROP COLUMN ousted; PRAGMA user_version = 2;`); err != nil {
		t.Fatal(err)
	}
	d.Close()

	for range 2 { // the second open finds nothing left to do
		if d, err = OpenFile(path); err != nil {
			t.Fatal(err)
		}
		if err := d.BindAgent("amy", "s1", 7, "shop"); err != nil {
			t.Fatal(err)
		}
		list, err := d.ListAgents()
		if err != nil || len(list) != 1 || list[0].Session != "s1" || list[0].HostPID != 7 || list[0].Folder != "shop" {
			t.Fatalf("agents: %+v %v", list, err)
		}
		d.Close()
	}
}

// So does a version 3 board, which lacks only the folder.
func TestMigrateV3(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.sqlite")
	d, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec(`DROP TRIGGER task_added; DROP TRIGGER task_changed; ALTER TABLE tasks DROP COLUMN link;
		ALTER TABLE agents DROP COLUMN folder;
		ALTER TABLE tasks DROP COLUMN priority;
		ALTER TABLE tasks DROP COLUMN assignee;
		ALTER TABLE tasks DROP COLUMN project;
		ALTER TABLE tasks DROP COLUMN author; ALTER TABLE tasks DROP COLUMN due; ALTER TABLE tasks DROP COLUMN due_at; ALTER TABLE tasks DROP COLUMN late; ALTER TABLE tasks DROP COLUMN offered;
		ALTER TABLE tasks DROP COLUMN version;
		ALTER TABLE tasks DROP COLUMN lost;
		DROP TABLE settings;
		ALTER TABLE agents DROP COLUMN role; ALTER TABLE agents DROP COLUMN retired; ALTER TABLE agents DROP COLUMN ousted; PRAGMA user_version = 3;`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = OpenFile(path); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.ListAgents(); err != nil {
		t.Fatal(err)
	}
}

// A version 4 board keeps its tasks, which gain the usual priority.
func TestMigrateV4(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.sqlite")
	d, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateTask("T1", "c", "s", "parse", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec(`DROP TRIGGER task_added; DROP TRIGGER task_changed; ALTER TABLE tasks DROP COLUMN link;
		ALTER TABLE tasks DROP COLUMN priority;
		ALTER TABLE tasks DROP COLUMN assignee;
		ALTER TABLE tasks DROP COLUMN project;
		ALTER TABLE tasks DROP COLUMN author; ALTER TABLE tasks DROP COLUMN due; ALTER TABLE tasks DROP COLUMN due_at; ALTER TABLE tasks DROP COLUMN late; ALTER TABLE tasks DROP COLUMN offered;
		ALTER TABLE tasks DROP COLUMN version;
		ALTER TABLE tasks DROP COLUMN lost;
		DROP TABLE settings;
		ALTER TABLE agents DROP COLUMN role; ALTER TABLE agents DROP COLUMN retired; ALTER TABLE agents DROP COLUMN ousted; PRAGMA user_version = 4;`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = OpenFile(path); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, err := d.GetTask("T1"); err != nil || got.Title != "parse" || got.Priority != DefaultPriority || got.Assignee != "" {
		t.Fatalf("task: %+v %v", got, err)
	}
}

// A version 5 board has every column but the count of lost holders.
func TestMigrateV5(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.sqlite")
	d, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddTask(Task{ID: "T1", Channel: "c", Thread: "s", Title: "parse", Priority: 0, Assignee: "amy"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec(`DROP TRIGGER task_added; DROP TRIGGER task_changed; ALTER TABLE tasks DROP COLUMN link;
		ALTER TABLE tasks DROP COLUMN author; ALTER TABLE tasks DROP COLUMN due; ALTER TABLE tasks DROP COLUMN due_at; ALTER TABLE tasks DROP COLUMN late; ALTER TABLE tasks DROP COLUMN offered;
		ALTER TABLE tasks DROP COLUMN version;
		ALTER TABLE tasks DROP COLUMN lost; DROP TABLE settings; ALTER TABLE agents DROP COLUMN role; ALTER TABLE agents DROP COLUMN retired; ALTER TABLE agents DROP COLUMN ousted; PRAGMA user_version = 5;`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = OpenFile(path); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, err := d.ClaimTask("T1", "amy", 60); err != nil || got.Priority != 0 || got.Assignee != "amy" {
		t.Fatalf("task: %+v %v", got, err)
	}
	if got, err := d.DropTask("T1", "amy"); err != nil || got.State != StateQueued {
		t.Fatalf("dropped: %+v %v", got, err)
	}
}

// A version 6 board gains what a handoff needs.
func TestMigrateV6(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.sqlite")
	d, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateTask("T1", "c", "s", "parse", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec(`DROP TRIGGER task_added; DROP TRIGGER task_changed; ALTER TABLE tasks DROP COLUMN link;
		ALTER TABLE tasks DROP COLUMN author; ALTER TABLE tasks DROP COLUMN due; ALTER TABLE tasks DROP COLUMN due_at; ALTER TABLE tasks DROP COLUMN late; ALTER TABLE tasks DROP COLUMN offered; ALTER TABLE tasks DROP COLUMN version; ALTER TABLE agents DROP COLUMN role; ALTER TABLE agents DROP COLUMN retired; ALTER TABLE agents DROP COLUMN ousted; PRAGMA user_version = 6;`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = OpenFile(path); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, err := d.ClaimTask("T1", "amy", 60); err != nil || got.Version != 2 || got.Offered != "" {
		t.Fatalf("task: %+v %v", got, err)
	}
}

// Every tool call asks for the unread count, so it must stay cheap on an old board.
func TestUnreadIsFastOnALargeBoard(t *testing.T) {
	d, err := OpenFile(filepath.Join(t.TempDir(), "board.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tx, err := d.conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50000 {
		mentions := ""
		if i%10 == 0 {
			mentions = ",@bob,"
		}
		if _, err := tx.Exec(`INSERT INTO events (channel, thread, actor_id, event_type, content, mentions, created_at)
			VALUES ('c', ?, 'amy', 'note', 'some ordinary message text', ?, 1)`, fmt.Sprintf("t%d", i%20), mentions); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	best := time.Hour
	for range 5 {
		start := time.Now()
		if _, err := d.Unread("carl", false); err != nil {
			t.Fatal(err)
		}
		if _, err := d.UnreadSince("carl"); err != nil {
			t.Fatal(err)
		}
		best = min(best, time.Since(start))
	}
	t.Logf("unread over 50,000 events: %s", best)
	if best > 50*time.Millisecond {
		t.Fatalf("unread took %s", best)
	}
}

func TestMigrateV7(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.sqlite")
	d, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateTask("T1", "default", "s", "old", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec(`DROP TRIGGER task_added; DROP TRIGGER task_changed; ALTER TABLE tasks DROP COLUMN link;
		ALTER TABLE tasks DROP COLUMN author; ALTER TABLE tasks DROP COLUMN due;
		ALTER TABLE tasks DROP COLUMN due_at; ALTER TABLE tasks DROP COLUMN late; ALTER TABLE agents DROP COLUMN role; ALTER TABLE agents DROP COLUMN retired; ALTER TABLE agents DROP COLUMN ousted; PRAGMA user_version = 7;`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = OpenFile(path); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, err := d.ClaimTask("T1", "amy", 60); err != nil || got.DueAt != nil || got.Title != "old" {
		t.Fatalf("claim after the upgrade: %+v %v", got, err)
	}
}

func TestDueTime(t *testing.T) {
	d, err := OpenFile(filepath.Join(t.TempDir(), "board.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.AddTask(Task{ID: "T1", Channel: "default", Thread: "s", Title: "x", Author: "lead", Due: 30}); err != nil {
		t.Fatal(err)
	}
	overdue := func(after time.Duration) int {
		t.Helper()
		list, err := d.TakeOverdue(time.Now().Add(after))
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	if overdue(time.Hour) != 0 {
		t.Fatal("a queued task cannot be overdue")
	}
	first, err := d.ClaimTask("T1", "amy", 7200)
	if err != nil || first.DueAt == nil || time.Until(*first.DueAt) < 29*time.Minute || first.Author != "lead" {
		t.Fatalf("claimed: %+v %v", first, err)
	}
	time.Sleep(3 * time.Millisecond)
	if again, err := d.ClaimTask("T1", "amy", 7200); err != nil || !again.DueAt.Equal(*first.DueAt) {
		t.Fatalf("renewing moved the due time: %+v %v", again, err)
	}
	if overdue(0) != 0 || overdue(time.Hour) != 1 || overdue(time.Hour) != 0 {
		t.Fatal("an overdue task is reported once, and not early")
	}
	if _, err := d.ReleaseTask("T1", "amy", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ClaimTask("T1", "bob", 7200); err != nil {
		t.Fatal(err)
	}
	if overdue(time.Hour) != 1 {
		t.Fatal("the next holder gets a due time of its own")
	}
}

func TestMigrateV8(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.sqlite")
	d, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertAgent("amy", "", 0, "idle"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec(`DROP TRIGGER task_added; DROP TRIGGER task_changed; ALTER TABLE tasks DROP COLUMN link;
		ALTER TABLE agents DROP COLUMN role; ALTER TABLE agents DROP COLUMN retired; ALTER TABLE agents DROP COLUMN ousted;
		DROP TABLE aliases; DROP TABLE invites; DROP TABLE goals; PRAGMA user_version = 8;`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = OpenFile(path); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Rename("amy", "bea"); err != nil {
		t.Fatal(err)
	}
	if list, err := d.ListAgents(); err != nil || len(list) != 1 || list[0].Name != "bea" || list[0].Retired {
		t.Fatalf("after the upgrade: %+v %v", list, err)
	}
}
