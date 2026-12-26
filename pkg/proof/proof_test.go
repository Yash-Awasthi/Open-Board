package proof

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigSurvivesSaving(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board", "check.json")
	cfg, err := Load(path)
	if err != nil || len(cfg.Projects) != 0 {
		t.Fatalf("without a file: %v %v", cfg, err)
	}
	cfg.Projects["me/app"] = Rule{Command: []string{"go", "test"}, Dir: "x", Everyone: true, Minutes: 3}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil || again.Projects["me/app"].Minutes != 3 || len(again.Projects["me/app"].Command) != 2 {
		t.Fatalf("read back: %v %v", again, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("a broken file should not pass for no check")
	}
}

func TestRunTellsTheEndOfTheOutput(t *testing.T) {
	dir := t.TempDir()
	if _, err := (Rule{Command: []string{"go", "version"}}).Run(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	said, err := Rule{Command: []string{"go", "nosuchcommand"}}.Run(context.Background(), dir)
	if err == nil || !strings.Contains(said, "nosuchcommand") {
		t.Fatalf("a failure: %q %v", said, err)
	}
	for _, r := range []Rule{{}, {Command: []string{"nosuchprogram-ob"}}, {Command: []string{"./nosuch"}}} {
		if _, err := r.Run(context.Background(), dir); err == nil {
			t.Fatalf("%v should not pass", r.Command)
		}
	}
	var out tail
	out.Write([]byte(strings.Repeat("a", 5000)))
	out.Write([]byte("end"))
	if got := out.String(); len(got) != tailBytes || !strings.HasSuffix(got, "aend") {
		t.Fatalf("%d bytes kept", len(got))
	}
}

func TestFolderFindsTheWorktree(t *testing.T) {
	root := t.TempDir()
	main, side := filepath.Join(root, "app"), filepath.Join(root, "app-side")
	for _, args := range [][]string{
		{"init", "-q", main},
		{"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", main, "worktree", "add", "-q", side},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	r := Rule{Dir: main}
	for name, want := range map[string]string{"": "app", "app": "app", "app-side": "app-side", "elsewhere": "app"} {
		if got := filepath.Base(r.Folder(name)); got != want {
			t.Errorf("folder %q: %q, want %q", name, got, want)
		}
	}
}
