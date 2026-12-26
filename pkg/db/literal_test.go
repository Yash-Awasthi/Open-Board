package db

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openTemp(t *testing.T) *DB {
	t.Helper()
	d, err := OpenFile(filepath.Join(t.TempDir(), "board.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// A claim reads, then writes. Another write in between must not fail it.
func TestClaimsSurviveConcurrentWrites(t *testing.T) {
	d := openTemp(t)
	const tasks, agents = 20, 6
	for i := range tasks {
		if _, err := d.CreateTask(fmt.Sprintf("T%d", i), "c", "s", "x", "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	won := make([]int, tasks)
	var mu sync.Mutex
	for a := range agents {
		wg.Go(func() {
			name := fmt.Sprintf("agent-%d", a)
			for i := range tasks {
				if _, err := d.AppendEvent("c", "s", name, "note", "busy", nil, ""); err != nil {
					t.Errorf("post: %v", err)
				}
				switch _, err := d.ClaimTask(fmt.Sprintf("T%d", i), name, 300); {
				case err == nil:
					mu.Lock()
					won[i]++
					mu.Unlock()
				case !errors.Is(err, ErrTaskTaken):
					t.Errorf("claim: %v", err)
				}
			}
		})
	}
	wg.Wait()
	for i, n := range won {
		if n != 1 {
			t.Errorf("T%d was claimed %d times", i, n)
		}
	}
}

func TestNamesAndSearchesAreLiteral(t *testing.T) {
	d := openTemp(t)
	for _, text := range []string{"@axb for the other one", "progress is 100% done", "progress is 1000 done"} {
		var mentions []string
		if text[0] == '@' {
			mentions = []string{"@axb"}
		}
		if _, err := d.AppendEvent("c", "chat", "amy", "note", text, mentions, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := d.Mentioned("a_b", "chat", 0, 10); len(got) != 0 {
		t.Errorf("a_b got mail for axb: %+v", got)
	}
	if got, _ := d.Unread("a_b", false); len(got) != 0 {
		t.Errorf("a_b has unread mail for axb: %+v", got)
	}
	if got, _ := d.UnreadMentions("a_b", "chat"); got != 0 {
		t.Errorf("a_b has %d unread mentions for axb", got)
	}
	if got, _ := d.Mentioned("AXB", "chat", 0, 10); len(got) != 1 {
		t.Errorf("axb should get its mail: %+v", got)
	}
	for q, want := range map[string]int{"100%": 1, "done progress": 2, "progress amy": 2, "progress zebra": 0} {
		if got, err := d.SearchEvents(q, 10); err != nil || len(got) != want {
			t.Errorf("search %q: %d results, %v; want %d", q, len(got), err, want)
		}
	}
}

// Every transaction here reads and then writes. If another write lands between
// the two, SQLite refuses the second step at once, whatever the busy timeout.
func TestATransactionKeepsItsPlaceWhileOthersWrite(t *testing.T) {
	d := openTemp(t)
	if _, err := d.CreateTask("T1", "c", "s", "x", "", "", ""); err != nil {
		t.Fatal(err)
	}
	tx, err := d.conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var state string
	if err := tx.QueryRow(`SELECT state FROM tasks WHERE id = 'T1'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	posted := make(chan error, 1)
	go func() {
		_, err := d.AppendEvent("c", "s", "amy", "note", "in between", nil, "")
		posted <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := tx.Exec(`UPDATE tasks SET state = 'claimed' WHERE id = 'T1'`); err != nil {
		t.Errorf("the write after the read failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Error(err)
	}
	if err := <-posted; err != nil {
		t.Errorf("the other write should wait its turn: %v", err)
	}
}
