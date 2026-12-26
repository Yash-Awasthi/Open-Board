package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OB_DIR", "")
	t.Chdir(t.TempDir())

	if got, want := defaultDir(), filepath.Join(home, ".open-board"); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if err := os.Mkdir(".board", 0o755); err != nil {
		t.Fatal(err)
	}
	if got := defaultDir(); got != ".board" {
		t.Fatalf("an existing ./.board should win, got %s", got)
	}
	t.Setenv("OB_DIR", "elsewhere")
	if got := defaultDir(); got != "elsewhere" {
		t.Fatalf("OB_DIR should win, got %s", got)
	}
}

func TestLocalPort(t *testing.T) {
	for server, want := range map[string]int{
		"http://127.0.0.1:4100":     4100,
		"http://localhost:4200":     4200,
		"https://127.0.0.1:4100":    0,
		"http://board.example:4100": 0,
		"http://127.0.0.1":          0,
	} {
		if got := localPort(server); got != want {
			t.Errorf("%s: got %d, want %d", server, got, want)
		}
	}
}
