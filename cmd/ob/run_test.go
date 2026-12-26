package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/mcp"
)

// TestMain lets the test binary stand in for a command that ob run starts.
func TestMain(m *testing.M) {
	if code := os.Getenv("OB_TEST_EXIT"); code != "" {
		n, _ := strconv.Atoi(code)
		os.Exit(n)
	}
	os.Exit(m.Run())
}

func TestRunPassesTheExitCodeOn(t *testing.T) {
	g := global{server: hookBoard(t).base}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := func(server string, args ...string) int {
		sub := exec.Command(exe, "-test.run=TestRunHelper")
		sub.Env = append(os.Environ(), "OB_TEST_RUN="+strings.Join(append([]string{server}, args...), "\n"))
		_ = sub.Run()
		return sub.ProcessState.ExitCode()
	}
	for _, server := range []string{g.server, "http://127.0.0.1:1"} {
		if got := cmd(server, "--cores", "1", "--", exe); got != 7 {
			t.Errorf("with %s: exit %d", server, got)
		}
	}
	if got := cmd(g.server, "--", "no-such-program-here"); got != exitNotFound {
		t.Errorf("missing program: exit %d", got)
	}
	for _, args := range [][]string{{}, {"--"}, {"go", "--", "x"}, {"--what", "--", "x"}} {
		if got := cmd(g.server, args...); got != 2 {
			t.Errorf("%v: exit %d", args, got)
		}
	}
}

// TestRunHelper is ob run in a process of its own: it ties its children to itself.
func TestRunHelper(t *testing.T) {
	line := os.Getenv("OB_TEST_RUN")
	if line == "" {
		t.Skip("runs only for another test")
	}
	os.Unsetenv("OB_TEST_RUN")
	os.Setenv("OB_TEST_EXIT", "7")
	args := strings.Split(line, "\n")
	os.Exit(cmdRun(global{server: args[0]}, args[1:]))
}

func TestTurnsAreQueuedAndGivenBack(t *testing.T) {
	c := hookBoard(t)
	start := func(patience time.Duration) (func(error), error) {
		ctx, stop := context.WithCancelCause(context.Background())
		turn := &turn{url: c.base + "/api/run", ask: map[string]any{"label": "go test", "folder": "repo", "cores": 9999}}
		_, err := turn.take(ctx, stop, patience)
		return stop, err
	}
	stop, err := start(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := start(50 * time.Millisecond); !errors.Is(err, errBusy) {
		t.Fatalf("a second run did not wait: %v", err)
	}
	time.AfterFunc(50*time.Millisecond, func() { stop(nil) })
	stop, err = start(5 * time.Second)
	if err != nil {
		t.Fatalf("the turn was not given back: %v", err)
	}
	stop(nil)
}

func TestCapEnv(t *testing.T) {
	t.Setenv("GOMAXPROCS", "2")
	t.Setenv("CARGO_BUILD_JOBS", "64")
	env := capEnv(nil, 4)
	if slices.Contains(env, "GOMAXPROCS=4") || !slices.Contains(env, "CARGO_BUILD_JOBS=4") || !slices.Contains(env, "RAYON_NUM_THREADS=4") {
		t.Fatal(env)
	}
}

func TestRunLabelLeavesOutArguments(t *testing.T) {
	for want, command := range map[string][]string{
		"go test": {filepath.Join("bin", "go.exe"), "test", "./..."},
		"curl":    {"curl", "--header=secret"},
		"deploy":  {"deploy", "key=secret"},
		"make":    {"make"},
	} {
		if got := runLabel(command); got != want {
			t.Errorf("%v: %q", command, got)
		}
	}
}

func TestGlobalFlagsStopAtTheCommand(t *testing.T) {
	g, rest := splitGlobals([]string{"--json", "run", "--", "tool", "--json", "--server", "x"})
	if !g.json || g.server == "x" || !slices.Equal(rest, []string{"run", "--", "tool", "--json", "--server", "x"}) {
		t.Fatalf("%+v %v", g, rest)
	}
}

func TestHookPointsOutTheQueueOnce(t *testing.T) {
	c := hookBoard(t)
	must(t, c, "/api/agents", map[string]any{"name": "me", "pid": os.Getpid(), "session": "s1", "host_pid": 77})
	in := hookInput{SessionID: "s1", CWD: t.TempDir(), ToolName: "Bash"}
	in.ToolInput.Command = "go test ./..."
	if _, news := beforeTool(c, in, 0); news != "" {
		t.Fatalf("alone on the machine: %q", news)
	}
	must(t, c, "/api/agents", map[string]any{"name": "other", "pid": os.Getppid(), "host_pid": 78})
	quick := in
	quick.ToolInput.Command = "go version"
	if _, news := beforeTool(c, quick, 0); news != "" {
		t.Fatalf("for a quick command: %q", news)
	}
	if refusal, news := beforeTool(c, in, 0); refusal != "" || !strings.Contains(news, "run -- in front of builds") {
		t.Fatalf("%q %q", refusal, news)
	}
	if _, news := beforeTool(c, in, 0); news != "" {
		t.Fatalf("said twice: %q", news)
	}
}

func TestPostKeepsNotesOnThisRepository(t *testing.T) {
	c := hookBoard(t)
	g := global{server: c.base, channel: "default"}
	if code := cmdPost(g, []string{"chat", "remember: tests: run them", "--as", "amy"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var out struct {
		Memories []struct{ Key, Text string }
	}
	if err := c.do("GET", "/api/memories?project="+url.QueryEscape(mcp.Project(".")), nil, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Memories) != 1 || out.Memories[0].Text != "run them" {
		t.Fatalf("%+v", out)
	}
	if code := cmdNotes(g, nil); code != 0 {
		t.Fatalf("ob notes: exit %d", code)
	}
}
