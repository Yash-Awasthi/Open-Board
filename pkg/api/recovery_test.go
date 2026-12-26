package api_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yash-Awasthi/open-board/pkg/api"
)

func TestStoreRebuildsADamagedBoardAndSaysSo(t *testing.T) {
	dir := t.TempDir()
	open := func() *api.Store {
		t.Helper()
		s, err := api.NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	first := open()
	d, err := first.Get("c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AppendEvent("c", "chat", "a", "note", "hello", nil, ""); err != nil {
		t.Fatal(err)
	}
	first.Backup()
	first.Close()
	file := filepath.Join(dir, "c", "board.sqlite")
	if err := os.WriteFile(file, bytes.Repeat([]byte("junk"), 5000), 0o644); err != nil {
		t.Fatal(err)
	}

	second := open()
	var logged []string
	second.Logf = func(format string, args ...any) { logged = append(logged, format) }
	d, err = second.Get("c")
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.GetEventsAfter("chat", 0, 10)
	if err != nil || len(got) != 2 || got[0].Content != "hello" || !strings.Contains(got[1].Content, "rebuilt with 1 messages") {
		t.Fatalf("%+v %v", got, err)
	}
	if len(logged) != 1 {
		t.Fatalf("logged %q", logged)
	}
	if list := second.Channels(); len(list) != 1 {
		t.Fatalf("channels %v", list)
	}
}

func TestDamageFoundWhileRunning(t *testing.T) {
	s, err := api.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d, err := s.Get("c")
	if err != nil {
		t.Fatal(err)
	}
	for range 300 {
		if _, err := d.AppendEvent("c", "chat", "a", "note", strings.Repeat("x", 500), nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	s.Backup()
	// Break the file behind the open connections.
	f, err := os.OpenFile(d.Path(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	junk := bytes.Repeat([]byte{0xff}, 4096)
	info, _ := f.Stat()
	wal, _ := os.Stat(d.Path() + "-wal")
	if info.Size() < 20*4096 {
		t.Skipf("everything is still in the log (%d bytes), so the file cannot be broken", wal.Size())
	}
	for page := int64(10); page < 20; page++ {
		if _, err := f.WriteAt(junk, page*4096); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	s.Backup()
	again, err := s.Get("c")
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Check(); err != nil {
		t.Fatal(err)
	}
	if got, err := again.RecentEvents("chat", 1); err != nil || len(got) != 1 || !strings.Contains(got[0].Content, "rebuilt with 300") {
		t.Fatalf("%+v %v", got, err)
	}
}
