package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yash-Awasthi/open-board/pkg/install"
)

func TestDoctorFindsWhatIsBroken(t *testing.T) {
	home := t.TempDir()
	env := install.Env{GOOS: "linux", Home: home, AppData: filepath.Join(home, "config"), LocalAppData: filepath.Join(home, "local")}
	find := func(c *apiClient, name string) check {
		t.Helper()
		for _, got := range examine(c, env) {
			if got.Name == name {
				return got
			}
		}
		return check{}
	}
	c := hookBoard(t)
	if got := find(c, "broker"); !got.OK {
		t.Errorf("a running broker: %+v", got)
	}
	if got := find(newAPIClient(global{server: "http://127.0.0.1:1", channel: "x"}), "broker"); got.OK || got.Fix == "" {
		t.Errorf("no broker: %+v", got)
	}
	if got := find(c, "apps"); got.OK {
		t.Errorf("no app: %+v", got)
	}

	claude, _ := install.Lookup("claude-code")
	exe := filepath.Join(home, "ob")
	if err := os.WriteFile(exe, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	install.Apply(claude, env, install.Entry{Command: exe, Args: []string{"mcp"}}, install.ServerName("open-board"), false, false, true)
	if got := find(c, "apps"); !got.OK || !strings.Contains(got.Detail, "claude-code") {
		t.Errorf("claude is connected: %+v", got)
	}
	if got := find(c, "hooks"); got.OK || !strings.Contains(got.Detail, "not installed") {
		t.Errorf("no hooks: %+v", got)
	}
	install.ApplyHooks(env, "claude-code", exe, nil, false, false)
	if got := find(c, "hooks"); !got.OK {
		t.Errorf("fresh hooks: %+v", got)
	}

	path := filepath.Join(home, ".claude", "settings.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(data), "|Bash|PowerShell", "", -1)
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if got := find(c, "hooks"); got.OK || !strings.Contains(got.Detail, "covers only Edit") || !strings.Contains(got.Detail, "does not exist") {
		t.Errorf("old hooks of a moved program: %+v", got)
	}
}
