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
		return ApplyHooks(env, "claude-code", command, []string{"--channel", "x"}, remove, false).Status
	}
	count := func(s string) int {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), s)
	}

	if got := ApplyHooks(env, "claude-code", "/bin/ob", nil, false, true); got.Status != "dry-run" || !strings.Contains(got.Snippet, "asyncRewake") || count("asyncRewake") != 0 {
		t.Fatalf("dry run: %+v", got)
	}
	if got := apply("/old/ob", false); got != "written" {
		t.Fatalf("first: %s", got)
	}
	// A moved binary replaces its old hooks rather than adding to them.
	if got := apply(`C:\new\OB.exe`, false); got != "written" || count("/old/ob") != 0 || count(`OB.exe`) != 6 {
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
	if got := ApplyHooks(env, "claude-code", "ob", nil, true, false); got.Status != "absent" {
		t.Fatalf("nothing to remove: %+v", got)
	}
	path := filepath.Join(env.Home, ".claude", "settings.json")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	for _, bad := range []string{`{broken`, `{"hooks":[]}`, `{"hooks":{"Stop":{}}}`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := ApplyHooks(env, "claude-code", "ob", nil, false, false); !got.Failed() {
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

func TestCodexHooks(t *testing.T) {
	env := Env{GOOS: "windows", Home: t.TempDir()}
	path := filepath.Join(env.Home, ".codex", "hooks.json")
	const user = `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"blob hook me"},{"type":"command","command":"ob status"}]}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--server", "http://127.0.0.1:4100"}
	got := ApplyHooks(env, "codex", `C:\My Tools\ob.exe`, args, false, false)
	if got.Status != "written" || !strings.Contains(got.Detail, "/hooks") {
		t.Fatalf("written: %+v", got)
	}
	command := func() string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Hooks map[string][]struct {
				Hooks []struct{ Command string }
			}
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `"args"`) || strings.Contains(string(data), "asyncRewake") {
			t.Errorf("Codex knows neither: %s", data)
		}
		groups := doc.Hooks["PreToolUse"]
		if len(groups) != 2 || len(groups[0].Hooks) != 2 || len(doc.Hooks["Stop"]) != 2 {
			t.Fatalf("groups: %s", data)
		}
		return groups[1].Hooks[0].Command
	}
	if got := command(); got != `"C:\My Tools\ob.exe" hook codex --server http://127.0.0.1:4100` {
		t.Errorf("a path with a space: %s", got)
	}
	// A moved program replaces its old hooks, and a plain path needs no quotes.
	if got := ApplyHooks(env, "codex", `C:\bin\ob.exe`, args, false, false); got.Status != "written" {
		t.Fatalf("moved: %+v", got)
	}
	if got := command(); got != `C:\bin\ob.exe hook codex --server http://127.0.0.1:4100` {
		t.Errorf("a plain path: %s", got)
	}
	if program, problems := CheckHooks(env, "codex"); program != `C:\bin\ob.exe` || len(problems) != 1 || !strings.Contains(problems[0], "does not exist") {
		t.Errorf("check: %q %v", program, problems)
	}
	if got := ApplyHooks(env, "codex", "ob", nil, true, false); got.Status != "removed" {
		t.Fatalf("remove: %+v", got)
	}
	data, _ := os.ReadFile(path)
	if s := string(data); strings.Contains(s, "hook codex") || !strings.Contains(s, "blob hook me") || !strings.Contains(s, "ob status") {
		t.Errorf("only our hooks should go: %s", s)
	}
}

func TestHooksOfEveryClient(t *testing.T) {
	for client := range hookSpecs {
		for _, goos := range []string{"windows", "linux"} {
			t.Run(client+" on "+goos, func(t *testing.T) {
				root := t.TempDir()
				env := Env{GOOS: goos, Home: root, Documents: filepath.Join(root, "Papers")}
				program := filepath.Join(root, "ob.exe")
				if err := os.WriteFile(program, nil, 0o700); err != nil {
					t.Fatal(err)
				}
				args := []string{"--server", "http://127.0.0.1:4100"}
				path := hookSpecs[client].path(env)
				if got, problems := CheckHooks(env, client); got != "" || problems != nil {
					t.Fatalf("none yet: %q %v", got, problems)
				}
				if got := ApplyHooks(env, client, program, args, false, true); got.Status != "dry-run" || !strings.Contains(got.Snippet, "hook") {
					t.Fatalf("dry run: %+v", got)
				}
				if _, err := os.Stat(path); err == nil {
					t.Fatal("a dry run wrote a file")
				}
				for _, want := range []string{"written", "unchanged"} {
					if got := ApplyHooks(env, client, program, args, false, false); got.Status != want {
						t.Fatalf("want %s: %+v", want, got)
					}
				}
				if got, problems := CheckHooks(env, client); got != program || len(problems) != 0 {
					data, _ := os.ReadFile(path)
					t.Fatalf("check: %q %v\n%s", got, problems, data)
				}
				if err := os.Remove(program); err != nil {
					t.Fatal(err)
				}
				if _, problems := CheckHooks(env, client); len(problems) != 1 {
					t.Fatalf("the program is gone: %v", problems)
				}
				if got := ApplyHooks(env, client, program, args, true, false); got.Status != "removed" {
					t.Fatalf("remove: %+v", got)
				}
				if data, _ := os.ReadFile(path); strings.Contains(string(data), "ob.exe") {
					t.Fatalf("left behind: %s", data)
				}
			})
		}
	}
}

func TestAHookFileOfTheUserIsLeftAlone(t *testing.T) {
	root := t.TempDir()
	env := Env{GOOS: "windows", Home: root, Documents: root}
	path := hookSpecs["cline"].path(env)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const mine = "Write-Output mine"
	if err := os.WriteFile(path, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ApplyHooks(env, "cline", `C:\ob.exe`, nil, false, false); !got.Failed() {
		t.Errorf("install: %+v", got)
	}
	if got := ApplyHooks(env, "cline", `C:\ob.exe`, nil, true, false); got.Status != "absent" {
		t.Errorf("remove: %+v", got)
	}
	if data, _ := os.ReadFile(path); string(data) != mine {
		t.Errorf("changed to %s", data)
	}
}

func TestCursorHooksKeepTheUsersOwn(t *testing.T) {
	env := Env{GOOS: "windows", Home: t.TempDir()}
	path := hookSpecs["cursor"].path(env)
	const user = `{"version":1,"hooks":{"stop":[{"command":"./mine.sh"}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ApplyHooks(env, "cursor", `C:\My Tools\ob.exe`, nil, false, false); got.Status != "written" {
		t.Fatalf("install: %+v", got)
	}
	data, _ := os.ReadFile(path)
	var doc struct {
		Hooks map[string][]struct{ Command, Matcher string }
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.Hooks["stop"]; len(got) != 2 || got[0].Command != "./mine.sh" || got[1].Command != `& "C:\My Tools\ob.exe" hook cursor Stop` {
		t.Fatalf("stop: %+v", got)
	}
	if got := ApplyHooks(env, "cursor", `C:\My Tools\ob.exe`, nil, true, false); got.Status != "removed" {
		t.Fatalf("remove: %+v", got)
	}
	data, _ = os.ReadFile(path)
	if s := string(data); !strings.Contains(s, "./mine.sh") || strings.Contains(s, "ob.exe") {
		t.Fatalf("after: %s", s)
	}
}
