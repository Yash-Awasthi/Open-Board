package db

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// filledBoard makes a closed board of n messages, backed up after the first
// backedUp, and returns its folder and file.
func filledBoard(t *testing.T, n, backedUp int) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	d, err := Open(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	tx, err := d.conn.Begin()
	ok(err)
	add := func(i int) {
		_, err := tx.Exec(`INSERT INTO events (channel, thread, actor_id, event_type, content, mentions, slice_ref, created_at)
			VALUES ('c', 'chat', 'a', 'note', ?, ',@b,', '', 1)`, fmt.Sprintf("message %d %s", i, strings.Repeat("x", 300)))
		ok(err)
	}
	for i := 1; i <= backedUp; i++ {
		add(i)
	}
	if backedUp > 0 {
		ok(tx.Commit())
		_, err = d.CreateTask("T1", "c", "chat", "old task", "", "", "")
		ok(err)
		ok(d.Backup())
		tx, err = d.conn.Begin()
		ok(err)
	}
	for i := backedUp + 1; i <= n; i++ {
		add(i)
	}
	ok(tx.Commit())
	ok(d.SetCursor("b", "chat", int64(n)))
	_, _, err = d.AcquireLock("k", "k", "", "a")
	ok(err)
	return dir, d.Path()
}

func overwrite(t *testing.T, path string, from, to float64) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pages := float64(len(data) / 4096)
	a, b := int(pages*from)*4096, int(pages*to)*4096
	copy(data[a:b], bytes.Repeat([]byte{0xff}, b-a))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func recovered(t *testing.T, dir string) (*DB, *Recovery) {
	t.Helper()
	d, rec, err := OpenRecover(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if rec == nil {
		t.Fatal("the damage was not noticed")
	}
	if err := d.Check(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rec.Damaged); err != nil {
		t.Fatalf("the damaged file must be kept: %v", err)
	}
	return d, rec
}

func TestSoundBoardIsLeftAlone(t *testing.T) {
	dir, path := filledBoard(t, 50, 10)
	before, _ := os.ReadFile(path)
	d, rec, err := OpenRecover(dir, "c")
	if err != nil || rec != nil {
		t.Fatalf("%v %v", rec, err)
	}
	d.Close()
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("the file changed")
	}
}

func TestDamagedPagesAreRebuilt(t *testing.T) {
	dir, path := filledBoard(t, 3000, 2000)
	overwrite(t, path, 0.4, 0.5) // the backup covers this part
	d, rec := recovered(t, dir)
	if rec.Events != 3000 || rec.FromBackup == 0 || rec.Lost != 0 {
		t.Fatalf("%+v", rec)
	}
	e, err := d.AppendEvent("c", "chat", "a", "note", "new", []string{"@b"}, "")
	if err != nil || e.ID != 3001 {
		t.Fatalf("%+v %v", e, err)
	}
	if got, err := d.Unread("b", true); err != nil || len(got) != 1 || got[0].Unread != 1 {
		t.Fatalf("b should have exactly the new message unread: %+v %v", got, err)
	}
	d.Close()
	again, rec, err := OpenRecover(dir, "c")
	if err != nil || rec != nil {
		t.Fatalf("a rebuilt board is sound: %v %v", rec, err)
	}
	again.Close()
}

func TestDamageWithoutABackupLosesOnlyThatPart(t *testing.T) {
	dir, path := filledBoard(t, 3000, 0)
	overwrite(t, path, 0.4, 0.45)
	d, rec := recovered(t, dir)
	if rec.Events < 2500 || rec.Lost == 0 || rec.Events+rec.Lost != 3000 {
		t.Fatalf("%+v", rec)
	}
	for id, want := range map[int64]string{1: "message 1 ", 3000: "message 3000 "} {
		if got, err := d.GetEventsAfter("chat", id-1, 1); err != nil || len(got) != 1 || !strings.HasPrefix(got[0].Content, want) {
			t.Fatalf("%d: %v %v", id, got, err)
		}
	}
}

func TestUnreadableFileComesBackFromTheBackup(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"header": func(path string) error { return os.WriteFile(path, bytes.Repeat([]byte("junk"), 5000), 0o644) },
		"empty":  func(path string) error { return os.Truncate(path, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			dir, path := filledBoard(t, 30, 20)
			if err := damage(path); err != nil {
				t.Fatal(err)
			}
			d, rec := recovered(t, dir)
			if rec.Events != 20 || rec.FromBackup != 20 {
				t.Fatalf("%+v", rec)
			}
			if task, err := d.GetTask("T1"); err != nil || task.Title != "old task" {
				t.Fatalf("%+v %v", task, err)
			}
		})
	}
}

func TestNothingToRecoverStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c", "board.sqlite")
	os.MkdirAll(filepath.Dir(path), 0o755)
	junk := bytes.Repeat([]byte("junk"), 5000)
	os.WriteFile(path, junk, 0o644)
	os.WriteFile(path+".bak", junk, 0o644) // a damaged backup is no help
	d, rec := recovered(t, dir)
	if rec.Events != 0 {
		t.Fatalf("%+v", rec)
	}
	if _, err := d.AppendEvent("c", "chat", "a", "note", "hi", nil, ""); err != nil {
		t.Fatal(err)
	}
	if kept, _ := os.ReadFile(rec.Damaged); !bytes.Equal(kept, junk) {
		t.Fatal("the damaged file was changed")
	}
}

func TestReleasedLocksStayReleased(t *testing.T) {
	dir, path := filledBoard(t, 3000, 0)
	d, err := Open(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Backup(); err != nil { // holds the lock on k
		t.Fatal(err)
	}
	if _, err := d.ReleaseLock("k", "a", false); err != nil {
		t.Fatal(err)
	}
	d.Close()
	overwrite(t, path, 0.4, 0.5)
	d, _ = recovered(t, dir)
	if list, err := d.ListLocks(); err != nil || len(list) != 0 {
		t.Fatalf("%v %v", list, err)
	}
}

func TestInterruptedRebuildIsFinished(t *testing.T) {
	dir, path := filledBoard(t, 5, 0)
	if err := os.Rename(path, path+".rebuilt"); err != nil {
		t.Fatal(err)
	}
	d, _, err := OpenRecover(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, _ := d.GetEventsAfter("chat", 0, 10); len(got) != 5 {
		t.Fatalf("got %d messages", len(got))
	}
}

func TestANewerBoardIsNotRebuilt(t *testing.T) {
	dir, path := filledBoard(t, 3000, 0)
	d, err := Open(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.conn.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	overwrite(t, path, 0.4, 0.5)
	before, _ := os.ReadFile(path)
	if _, _, err := OpenRecover(dir, "c"); !errors.Is(err, ErrDamaged) {
		t.Fatalf("got %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("the file changed")
	}
}

func TestBackupOnlyWhenChanged(t *testing.T) {
	dir, path := filledBoard(t, 5, 0)
	d, err := Open(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	stamp := func() time.Time {
		t.Helper()
		if err := d.Backup(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path + ".bak")
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	first := stamp()
	time.Sleep(20 * time.Millisecond)
	if !stamp().Equal(first) {
		t.Fatal("nothing had changed")
	}
	if _, err := d.AppendEvent("c", "chat", "a", "note", "hi", nil, ""); err != nil {
		t.Fatal(err)
	}
	if !stamp().After(first) {
		t.Fatal("the new message is not in the backup")
	}
}
