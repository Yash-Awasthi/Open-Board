package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/tracker"
)

// output runs a command line and returns what it prints, on both streams.
func output(t *testing.T, c *apiClient, args ...string) (string, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	read := make(chan string)
	go func() {
		data, _ := io.ReadAll(r)
		read <- string(data)
	}()
	code := run(append([]string{"--server", c.base, "--channel", c.channel}, args...))
	os.Stdout, os.Stderr = stdout, stderr
	w.Close()
	return <-read, code
}

// project makes a repository on main with one commit, its folder named shop.
func project(t *testing.T) (dir string, git func(args ...string) string) {
	t.Helper()
	parent, git := gitRepo(t)
	dir = filepath.Join(parent, "shop")
	git("init", "-q", "-b", "main", dir)
	t.Chdir(dir)
	for _, kv := range [][2]string{{"user.name", "t"}, {"user.email", "t@example.com"}, {"core.autocrlf", "false"}} {
		git("config", kv[0], kv[1])
	}
	put(t, ".gitignore", ".env\nbuild/\n")
	git("add", ".")
	git("commit", "-qm", "one")
	return dir, git
}

func put(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWorktrees(t *testing.T) {
	c := hookBoard(t)
	dir, git := project(t)
	path := dir + "-fix"
	refused := func(why string, args ...string) {
		t.Helper()
		out, code := output(t, c, append([]string{"worktree", "remove", path}, args...)...)
		if _, err := os.Stat(path); code == 0 || err != nil || !strings.Contains(out, why) {
			t.Errorf("want a refusal over %q: %d %s", why, code, out)
		}
	}
	put(t, "new.txt", "x")
	if out, code := output(t, c, "worktree", "add", "fix"); code != 0 || !strings.Contains(out, "1 uncommitted changes") {
		t.Fatalf("add: %d %s", code, out)
	}
	for _, args := range [][]string{{"fix"}, {"--branch", "bad..name", "x"}, {"--from", "nowhere", "x"}, {"--from", "HEAD", "--branch", "main", "x"}, {"--branch", "main", "x"}} {
		if out, code := output(t, c, append([]string{"worktree", "add"}, args...)...); code == 0 {
			t.Errorf("add %v: %s", args, out)
		}
	}

	put(t, filepath.Join(path, "work.txt"), "x")
	refused("not committed: work.txt")
	git("-C", path, "add", ".")
	git("-C", path, "commit", "-qm", "two")
	put(t, filepath.Join(path, ".env"), "KEY=1")
	refused(".env is ignored by git and differs")
	put(t, ".env", "KEY=1")
	must(t, c, "/api/locks", map[string]any{"path": filepath.Join(path, "work.txt"), "agent": "bob"})
	refused("in use by bob")
	if _, code := output(t, c, "unlock", filepath.Join(path, "work.txt"), "--as", "bob"); code != 0 {
		t.Fatal("unlock")
	}
	refused("the branch fix is not merged", "--delete-branch")
	if err := os.Chdir(path); err != nil { // t.Chdir would keep the folder open
		t.Fatal(err)
	}
	refused("you are in")
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	if out, code := output(t, c, "worktree", "remove", "main", "--force"); code == 0 || !strings.Contains(out, "the repository itself") {
		t.Errorf("the main folder: %s", out)
	}
	if out, _ := output(t, c, "worktree", "list"); !strings.Contains(out, "1 commits only here") {
		t.Errorf("list: %s", out)
	}

	if out, code := output(t, c, "worktree", "remove", "fix"); code != 0 || !strings.Contains(out, "the branch fix and its commits stay") {
		t.Fatalf("remove: %d %s", code, out)
	}
	if out, code := output(t, c, "worktree", "add", "fix"); code != 0 { // on the branch that stayed
		t.Fatalf("add again: %s", out)
	}
	git("merge", "-q", "fix")
	if out, code := output(t, c, "worktree", "remove", "fix", "--delete-branch"); code != 0 || strings.Contains(git("branch"), "fix") {
		t.Errorf("remove with its branch: %d %s", code, out)
	}

	git("worktree", "add", "-q", "--detach", path)
	git("-C", path, "commit", "-q", "--allow-empty", "-m", "loose")
	refused("1 commits are on no branch")
	if _, code := output(t, c, "worktree", "remove", "fix", "--force"); code != 0 {
		t.Error("--force must remove it")
	}
}

// Windows does not delete a folder that is open; git has let go of it by then.
func TestWorktreeRemovedWhileOpen(t *testing.T) {
	c := hookBoard(t)
	dir, git := project(t)
	if out, code := output(t, c, "worktree", "add", "fix"); code != 0 {
		t.Fatal(out)
	}
	open, err := os.Open(dir + "-fix")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	out, code := output(t, c, "worktree", "remove", "fix")
	if code != 0 || !strings.Contains(out, "removed ") || strings.Contains(git("worktree", "list"), "shop-fix") {
		t.Errorf("%d %s", code, out)
	}
	if _, err := os.Stat(dir + "-fix"); err == nil && !strings.Contains(out, "delete what is left of it") {
		t.Errorf("the folder is still there and nobody said so: %s", out)
	}
}

func preflightOf(t *testing.T, c *apiClient, args ...string) (map[string]string, int) {
	t.Helper()
	out, code := output(t, c, append([]string{"--json", "preflight"}, args...)...)
	if i := strings.Index(out, "[\n"); i >= 0 {
		out = out[i:]
	}
	var list []finding
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("%v in %s", err, out)
	}
	got := map[string]string{}
	for _, f := range list {
		got[f.Check] += f.Result + " " + f.Text + "\n"
	}
	return got, code
}

func TestPreflight(t *testing.T) {
	c := hookBoard(t)
	old := listPulls
	defer func() { listPulls = old }()
	listPulls = func(string) ([]byte, error) {
		return []byte(`[{"number":7,"headRefName":"fix","files":[]},{"number":8,"headRefName":"other","files":[{"path":"a.txt"}]},{"number":9,"headRefName":"fix","isCrossRepository":true,"files":[]}]`), nil
	}
	dir, git := project(t)
	has := func(got map[string]string, name, want string) {
		t.Helper()
		if !strings.Contains(got[name], want) {
			t.Errorf("%s: want %q in %q", name, want, got[name])
		}
	}
	got, code := preflightOf(t, c)
	has(got, "branch", "fail this is main itself")
	has(got, "commits", "fail nothing is committed")
	if code != 1 {
		t.Errorf("code %d", code)
	}

	put(t, "a.txt", "one\n")
	git("add", ".")
	git("commit", "-qm", "a")
	git("checkout", "-qb", "fix")
	put(t, "a.txt", "two\n")
	put(t, "go.mod", "module x\n")
	git("add", ".")
	git("commit", "-qm", "good")
	put(t, "stray.txt", "x")
	got, code = preflightOf(t, c)
	has(got, "commits", "ok 1 to merge")
	has(got, "commits", "warn not in git: stray.txt")
	has(got, "files", "ok 2 changed")
	has(got, "pulls", "ok #7 is open for this branch")
	has(got, "pulls", "warn change the same files: #8 (1 files)")
	has(got, "project", "go test ./...")
	if code != 0 || strings.Contains(got["pulls"], "#9") {
		t.Errorf("code %d, pulls %s", code, got["pulls"])
	}
	os.Remove("stray.txt")

	git("checkout", "-q", "main")
	put(t, "a.txt", "three\n")
	git("commit", "-qam", "meanwhile")
	git("checkout", "-q", "fix")
	put(t, "b.txt", "<<<<<<< ours\nkey AKIA"+"ABCDEFGHIJKLMNOP\n++ b/fake\n")
	put(t, "c.orig", "x")
	put(t, ".env.local", "x")
	put(t, ".env.example", "x")
	git("add", "-f", ".")
	git("commit", "-qm", "bad")
	put(t, "a.txt", "four\n")
	must(t, c, "/api/locks", map[string]any{"path": filepath.Join(dir, "a.txt"), "agent": "bob"})
	must(t, c, "/api/tasks", map[string]any{"id": "T1", "thread": "s", "title": "x"})
	must(t, c, "/api/claim", map[string]any{"task_id": "T1", "agent": "me"})
	t.Setenv("OB_AGENT", "me")
	got, code = preflightOf(t, c, "--offline", "--", "git", "version")
	has(got, "merge", "fail conflicts with main in a.txt")
	has(got, "commits", "fail not committed: a.txt")
	has(got, "files", "warn look like leftovers: c.orig")
	has(got, "files", "fail conflict markers at b.txt:1")
	has(got, "secrets", "b.txt:2 (an AWS access key)")
	has(got, "secrets", ".env.local")
	has(got, "board", "a.txt by @bob")
	has(got, "board", "warn you still hold T1")
	has(got, "project", "warn git version was not run")
	if code != 1 || strings.Contains(got["secrets"], "example") || got["pulls"] != "" {
		t.Errorf("code %d, %v", code, got)
	}
}

func TestPreflightRunsTheProjectsChecks(t *testing.T) {
	c := hookBoard(t)
	_, git := project(t)
	git("checkout", "-qb", "fix")
	put(t, "a.txt", "x")
	git("add", ".")
	git("commit", "-qm", "a")
	if got, code := preflightOf(t, c, "--offline", "--", "git", "rev-parse", "--verify", "--quiet", "HEAD"); code != 0 || !strings.HasPrefix(got["project"], "ok") {
		t.Errorf("%d %v", code, got)
	}
	if got, code := preflightOf(t, c, "--offline", "--", "git", "rev-parse", "--verify", "--quiet", "nothing"); code != 1 || !strings.HasPrefix(got["project"], "fail") {
		t.Errorf("%d %v", code, got)
	}
}

func TestShareThroughARemote(t *testing.T) {
	dir, git := project(t)
	bare := dir + ".git"
	git("init", "-q", "--bare", bare)
	git("remote", "add", "origin", bare)
	one, two := hookBoard(t), hookBoard(t)
	must(t, one, "/api/tasks", map[string]any{"id": "T1", "thread": "s", "title": "first", "project": "shop", "by": "ann"})
	must(t, one, "/api/tasks", map[string]any{"id": "T9", "thread": "s", "title": "private", "project": "elsewhere"})

	if out, code := output(t, one, "share"); code == 0 || !strings.Contains(out, "--create") {
		t.Fatalf("a first publication must be asked for: %d %s", code, out)
	}
	if out, code := output(t, one, "share", "--dry-run"); code != 0 || !strings.Contains(out, "+ T1 first") {
		t.Errorf("dry run: %d %s", code, out)
	}
	if refs := git("ls-remote", bare); refs != "" {
		t.Fatalf("published already: %s", refs)
	}
	if out, code := output(t, one, "share", "--create"); code != 0 {
		t.Fatalf("share: %s", out)
	}
	if shared := git("--git-dir", bare, "show", "refs/open-board/default:board.json"); !strings.Contains(shared, "first") || strings.Contains(shared, "private") || strings.Contains(shared, "elsewhere") {
		t.Errorf("shared: %s", shared)
	}
	must(t, two, "/api/tasks", map[string]any{"id": "T2", "thread": "s", "title": "second", "project": "shop"})
	if out, code := output(t, two, "share"); code != 0 || !strings.Contains(out, "+ T1 first") || !strings.Contains(out, "+ T2 second") {
		t.Errorf("the other machine: %d %s", code, out)
	}
	if out, _ := output(t, one, "share"); !strings.Contains(out, "+ T2 second") {
		t.Errorf("back: %s", out)
	}
	if out, _ := output(t, one, "share"); !strings.Contains(out, "nothing to do") {
		t.Errorf("again: %s", out)
	}
	if n := strings.Count(git("--git-dir", bare, "log", "--oneline", "refs/open-board/default"), "\n"); n != 2 {
		t.Errorf("%d versions; a share without changes needs none", n)
	}
	if out, _ := output(t, two, "tasks"); !strings.Contains(out, "first") || strings.Contains(out, "private") {
		t.Errorf("tasks: %s", out)
	}
}

func TestAPushThatWasOutrunIsRecognised(t *testing.T) {
	dir, git := project(t)
	bare := dir + ".git"
	git("init", "-q", "--bare", bare)
	r := repo(".")
	const ref = "refs/open-board/default"
	if err := r.publish(bare, ref, "", db.Doc{Format: 1}, 1); err != nil {
		t.Fatal(err)
	}
	_, first, err := r.published(bare, ref)
	if err != nil || first == "" {
		t.Fatalf("%q %v", first, err)
	}
	if err := r.publish(bare, ref, first, db.Doc{Format: 1, Tasks: []db.DocTask{{ID: "a"}}}, 1); err != nil {
		t.Fatal(err)
	}
	err = r.publish(bare, ref, first, db.Doc{Format: 1, Tasks: []db.DocTask{{ID: "b"}}}, 1)
	if !outrun(err) {
		t.Errorf("a second successor of the same version: %v", err)
	}
	if err := r.publish(dir+"-none", ref, "", db.Doc{}, 1); err == nil || outrun(err) {
		t.Errorf("a missing remote is another matter: %v", err)
	}
}

type fakeTracker struct {
	issues  map[string]*tracker.Issue
	created int
}

func (f *fakeTracker) String() string { return "fake" }

func (f *fakeTracker) Open(context.Context, tracker.Query) (list []tracker.Issue, more bool, err error) {
	for _, i := range f.issues {
		if !i.Closed {
			list = append(list, *i)
		}
	}
	return list, false, nil
}

func (f *fakeTracker) Get(_ context.Context, key string) (tracker.Issue, error) {
	if i := f.issues[key]; i != nil {
		return *i, nil
	}
	return tracker.Issue{}, errors.New("not found")
}

func (f *fakeTracker) Create(_ context.Context, title, text string) (tracker.Issue, error) {
	f.created++
	f.issues["9"] = &tracker.Issue{Key: "9", Link: "https://fake.example/9", Title: title, Text: text}
	return *f.issues["9"], nil
}

func (f *fakeTracker) Close(_ context.Context, key string) error {
	f.issues[key].Closed = true
	return nil
}

func (f *fakeTracker) Key(link string) (string, bool) {
	return strings.CutPrefix(link, "https://fake.example/")
}

func TestIssuesBothWays(t *testing.T) {
	c := hookBoard(t)
	project(t)
	fake := &fakeTracker{issues: map[string]*tracker.Issue{"1": {Key: "1", Link: "https://fake.example/1", Title: "bug"}}}
	old := openTracker
	defer func() { openTracker = old }()
	openTracker = func(string, string, string) (tracker.Tracker, error) { return fake, nil }

	if out, code := output(t, c, "issues", "pull", "fake", "--room", "gh"); code != 0 || !strings.Contains(out, "+ gh.T1 bug") {
		t.Fatalf("pull: %d %s", code, out)
	}
	must(t, c, "/api/tasks", map[string]any{"id": "T5", "thread": "s", "title": "mine"})
	must(t, c, "/api/done", map[string]any{"task_id": "gh.T1", "agent": "ann", "force": true})
	if out, code := output(t, c, "issues", "push", "fake", "T5"); code != 0 || !strings.Contains(out, "nothing was written") || fake.created != 0 || fake.issues["1"].Closed {
		t.Fatalf("without --yes nothing is written: %d %s", code, out)
	}
	if out, code := output(t, c, "issues", "push", "fake", "T5", "--yes"); code != 0 || fake.created != 1 || !fake.issues["1"].Closed {
		t.Errorf("push: %d %s", code, out)
	}
	if out, _ := output(t, c, "issues", "push", "fake", "T5", "--yes"); fake.created != 1 || !strings.Contains(out, "has an issue already") {
		t.Errorf("a second push: %s", out)
	}
	fake.issues["9"].Closed = true
	if out, _ := output(t, c, "issues", "pull", "fake", "--room", "gh"); !strings.Contains(out, "closed T5 mine") {
		t.Errorf("an issue closed there: %s", out)
	}
	if out, code := output(t, c, "issues", "push", "fake", "none", "--yes"); code == 0 || !strings.Contains(out, "no such task") {
		t.Errorf("unknown task: %d %s", code, out)
	}
	for _, args := range [][]string{{}, {"pull", "fake"}, {"sync", "fake"}, {"pull", "fake", "x", "--room", "r"}} {
		if _, code := output(t, c, append([]string{"issues"}, args...)...); code != 2 {
			t.Errorf("%v: %d", args, code)
		}
	}
}

func TestHistoryAndBranchCommands(t *testing.T) {
	c := hookBoard(t)
	must(t, c, "/api/tasks", map[string]any{"id": "T1", "thread": "s", "title": "x"})
	must(t, c, "/api/claim", map[string]any{"task_id": "T1", "agent": "ann"})
	must(t, c, "/api/tasks/release", map[string]any{"task_id": "T1", "agent": "ann"})
	if out, code := output(t, c, "history", "T1"); code != 0 || !strings.Contains(out, "claimed, holder ann") || !strings.Contains(out, "queued, no holder") {
		t.Errorf("history: %d %s", code, out)
	}
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"branch"}, "no branches"},
		{[]string{"branch", "create", "plan"}, "--channel plan"},
		{[]string{"branch", "diff", "plan"}, "nothing to do"},
		{[]string{"branch", "list"}, "plan  0 changes to merge"},
		{[]string{"branch", "merge", "plan"}, "nothing to do"},
		{[]string{"branch", "delete", "plan"}, "deleted plan"},
	} {
		if out, code := output(t, c, step.args...); code != 0 || !strings.Contains(out, step.want) {
			t.Errorf("%v: %d %s", step.args, code, out)
		}
	}
}

func TestGitIgnoresTheRepositoryOfAHook(t *testing.T) {
	dir, _ := project(t)
	other := filepath.Join(t.TempDir(), "other")
	if err := exec.Command("git", "init", "-q", other).Run(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	got, err := repo(dir).git("rev-parse", "--show-toplevel")
	if err != nil || realKey(got) != realKey(dir) {
		t.Errorf("%s %v", got, err)
	}
}
