package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHooksKeepTheUsersOwn(t *testing.T) {
	home := t.TempDir()
	env := Env{GOOS: "linux", Home: home}
	path := filepath.Join(home, ".claude", "settings.json")
	const user = `{"model":"opus","hooks":{"Stop":[{"hooks":[{"type":"command","command":"a && b"}]}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	apply := func(command string, remove bool) string {
		t.Helper()
		return ApplyHooks(env, command, []string{"--channel", "x"}, remove, false).Status
	}
	count := func(s string) int {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), s)
	}

	if got := ApplyHooks(env, "/bin/ob", nil, false, true); got.Status != "dry-run" || !strings.Contains(got.Snippet, "asyncRewake") || count("asyncRewake") != 0 {
		t.Fatalf("dry run: %+v", got)
	}
	if got := apply("/old/ob", false); got != "written" {
		t.Fatalf("first: %s", got)
	}
	// A moved binary replaces its old hooks rather than adding to them.
	if got := apply(`C:\new\OB.exe`, false); got != "written" || count("/old/ob") != 0 || count(`OB.exe`) != 3 {
		t.Fatalf("moved: %s", got)
	}
	if got := apply(`C:\new\OB.exe`, false); got != "unchanged" {
		t.Fatalf("again: %s", got)
	}
	if count("a && b") != 1 || count("opus") != 1 {
		t.Fatal("the user's settings changed")
	}
	if got := apply(`C:\new\OB.exe`, true); got != "removed" {
		t.Fatalf("remove: %s", got)
	}
	data, _ := os.ReadFile(path)
	var was, is any
	_ = json.Unmarshal([]byte(user), &was)
	_ = json.Unmarshal(data, &is)
	a, _ := json.Marshal(was)
	b, _ := json.Marshal(is)
	if string(a) != string(b) {
		t.Fatalf("not restored: %s", data)
	}
}

func TestHooksLeaveAnUnreadableFileAlone(t *testing.T) {
	env := Env{GOOS: "linux", Home: t.TempDir()}
	if got := ApplyHooks(env, "ob", nil, true, false); got.Status != "absent" {
		t.Fatalf("nothing to remove: %+v", got)
	}
	path := filepath.Join(env.Home, ".claude", "settings.json")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	for _, bad := range []string{`{broken`, `{"hooks":[]}`, `{"hooks":{"Stop":{}}}`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := ApplyHooks(env, "ob", nil, false, false); !got.Failed() {
			t.Errorf("%s: %+v", bad, got)
		}
		if data, _ := os.ReadFile(path); string(data) != bad {
			t.Errorf("%s was changed to %s", bad, data)
		}
	}
}

func TestCodexGetsALongToolTimeout(t *testing.T) {
	codex, _ := Lookup("codex")
	grok, _ := Lookup("grok")
	for c, want := range map[string]bool{
		tomlSection("x", withIdentity(Entry{Command: "ob"}, codex)): true,
		tomlSection("x", withIdentity(Entry{Command: "ob"}, grok)):  false,
	} {
		if strings.Contains(c, "tool_timeout_sec = 300") != want || strings.Contains(c, `OB_WAIT = "290"`) != want {
			t.Errorf("want timeout %v: %s", want, c)
		}
	}
}
