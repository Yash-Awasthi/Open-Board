package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/api"
	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

const largeFile = 5 << 20

type finding struct {
	Check string `json:"check"`
	// Result is ok, warn or fail.
	Result string `json:"result"`
	Text   string `json:"text"`
}

type preflight struct {
	r        repo
	base     string
	branch   string
	files    []string // changed since the base, from the top of the repository
	findings []finding
}

func (p *preflight) add(check, result, format string, args ...any) {
	p.findings = append(p.findings, finding{check, result, fmt.Sprintf(format, args...)})
}

// cmdPreflight looks for what would hold up a pull request from the current
// branch, and runs the project's own checks if they are given.
func cmdPreflight(g global, args []string) int {
	var command []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, command = args[:i], args[i+1:]
	}
	fs := newFlags("preflight")
	base := fs.String("base", "", "branch it is for (default: the main one)")
	offline := fs.Bool("offline", false, "do not ask the remote or GitHub")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	if len(pos) > 0 {
		return misuse("usage: ob preflight [--base <branch>] [--offline] [-- <command that tests the project>]")
	}
	top, err := repo(".").git("rev-parse", "--show-toplevel")
	if err != nil {
		return fail(err)
	}
	p := &preflight{r: repo(filepath.FromSlash(top)), base: *base}
	if p.base == "" {
		p.base = p.r.mainBranch()
	}
	if remote, branch, ok := strings.Cut(p.base, "/"); ok && !*offline {
		if _, err := p.r.git("remote", "get-url", "--", remote); err == nil {
			if _, err := p.r.patient(20*time.Second, "fetch", "--quiet", "--no-tags", "--", remote, "+refs/heads/"+branch+":refs/remotes/"+p.base); err != nil {
				p.add("base", "warn", "%s may be out of date: %s", p.base, firstLine(err.Error()))
			}
		}
	}
	if _, err := p.r.git("rev-parse", "--verify", "--quiet", "--end-of-options", p.base+"^{commit}"); p.base == "" || err != nil {
		return fail(errors.New("there is no such branch to compare with; name it with --base"))
	}
	if err := p.commits(); err != nil {
		return fail(err)
	}
	p.content()
	p.board(g)
	if !*offline {
		p.pulls()
	}

	bad := slices.ContainsFunc(p.findings, func(f finding) bool { return f.Result == "fail" })
	code := 0
	if len(command) > 0 && !bad {
		if code = cmdRun(g, append([]string{"--"}, command...)); code == 0 {
			p.add("project", "ok", "%s passed", runLabel(command))
		} else {
			p.add("project", "fail", "%s ended with %d", runLabel(command), code)
		}
	} else if len(command) > 0 {
		p.add("project", "warn", "%s was not run, since the above needs work first", runLabel(command))
	} else if hint := p.ownChecks(); hint != "" {
		p.add("project", "warn", "not run: %s; give them after --", hint)
	}
	if g.json {
		printJSON(p.findings)
	} else {
		for _, f := range p.findings {
			fmt.Printf("%-4s  %-8s  %s\n", f.Result, f.Check, f.Text)
		}
	}
	if bad || code != 0 {
		return 1
	}
	return 0
}

func some(list []string) string {
	if len(list) > 8 {
		return strings.Join(list[:8], ", ") + fmt.Sprintf(" and %d more", len(list)-8)
	}
	return strings.Join(list, ", ")
}

func (p *preflight) commits() error {
	p.branch, _ = p.r.git("symbolic-ref", "--quiet", "--short", "HEAD")
	short := p.base[strings.LastIndex(p.base, "/")+1:]
	switch p.branch {
	case "":
		p.add("branch", "fail", "no branch is checked out")
	case p.base, short:
		p.add("branch", "fail", "this is %s itself; make a branch", p.branch)
	default:
		p.add("branch", "ok", "%s into %s", p.branch, p.base)
	}

	status, err := p.r.git("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	var changed, untracked []string
	for _, l := range lines(status) {
		if strings.HasPrefix(l, "??") {
			untracked = append(untracked, l[3:])
		} else {
			changed = append(changed, strings.TrimSpace(l[2:]))
		}
	}
	if len(changed) > 0 {
		p.add("commits", "fail", "not committed: %s", some(changed))
	}
	if len(untracked) > 0 {
		p.add("commits", "warn", "not in git: %s", some(untracked))
	}

	count, err := p.r.git("rev-list", "--left-right", "--count", p.base+"...HEAD")
	if err != nil {
		return err
	}
	sides := strings.Fields(count)
	if len(sides) != 2 {
		return errors.New("git gave no usable count of commits")
	}
	behind, _ := strconv.Atoi(sides[0])
	if sides[1] == "0" {
		p.add("commits", "fail", "nothing is committed that %s lacks", p.base)
	} else {
		p.add("commits", "ok", "%s to merge", sides[1])
	}
	if behind > 0 {
		// Exit code 1 means conflicts, anything else that git cannot tell.
		out, err := p.r.git("merge-tree", "--write-tree", "--name-only", "--no-messages", p.base, "HEAD")
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			names := lines(out)
			p.add("merge", "fail", "conflicts with %s in %s", p.base, some(names[min(1, len(names)):]))
		} else {
			p.add("merge", "warn", "%d commits behind %s", behind, p.base)
		}
	}
	names, err := p.r.git("diff", "--name-only", "--no-renames", "-z", p.base+"...HEAD")
	if err != nil {
		return err
	}
	p.files = strings.FieldsFunc(names, func(r rune) bool { return r == 0 })
	return nil
}

var (
	leftover = regexp.MustCompile(`(?i)(?:\.(?:tmp|temp|orig|rej|bak|log|swp|pyc)|~|^\.ds_store|^thumbs\.db)$`)
	secret   = regexp.MustCompile(`(?i)^(?:\.env(?:\..*)?|id_(?:rsa|dsa|ecdsa|ed25519)|.*\.(?:pem|p12|pfx|key)|credentials\.json)$`)
	example  = regexp.MustCompile(`(?i)\.(?:example|sample|template|dist)$`)
	hunk     = regexp.MustCompile(`^@@ -\S+ \+(\d+)`)
)

// content looks at what the branch adds.
func (p *preflight) content() {
	var odd, secrets, large []string
	for _, name := range p.files {
		size, err := p.r.git("cat-file", "-s", "HEAD:"+name)
		if err != nil {
			continue // deleted
		}
		base := path.Base(name)
		if n, _ := strconv.Atoi(size); n > largeFile {
			large = append(large, name+" ("+humanBytes(int64(n))+")")
		}
		if _, err := p.r.git("cat-file", "-e", p.base+":"+name); err == nil {
			continue // it was there before
		}
		if leftover.MatchString(base) {
			odd = append(odd, name)
		}
		if secret.MatchString(base) && !example.MatchString(base) {
			secrets = append(secrets, name)
		}
	}
	if len(odd) > 0 {
		p.add("files", "warn", "look like leftovers: %s", some(odd))
	}
	if len(large) > 0 {
		p.add("files", "warn", "large: %s", some(large))
	}

	diff, err := p.r.git("-c", "core.quotePath=false", "diff", "--unified=0", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", p.base+"...HEAD")
	if err != nil {
		p.add("files", "warn", "the changes could not be read: %v", err)
	}
	var markers []string
	file, line, inHunk := "", 0, false
	for _, l := range strings.Split(diff, "\n") {
		switch m := hunk.FindStringSubmatch(l); {
		case strings.HasPrefix(l, "diff --git "):
			inHunk = false
		case !inHunk && strings.HasPrefix(l, "+++ "):
			file = strings.TrimPrefix(strings.TrimRight(l[4:], "\t\r"), "b/")
		case m != nil:
			line, _ = strconv.Atoi(m[1])
			inHunk = true
		case inHunk && strings.HasPrefix(l, "+"):
			at := fmt.Sprintf("%s:%d", file, line)
			if strings.HasPrefix(l, "+<<<<<<< ") || strings.HasPrefix(l, "+>>>>>>> ") {
				markers = append(markers, at)
			}
			if what := api.FindCredential(l[1:]); what != "" {
				secrets = append(secrets, at+" ("+what+")")
			}
			line++
		}
	}
	if len(markers) > 0 {
		p.add("files", "fail", "conflict markers at %s", some(markers))
	}
	if len(secrets) > 0 {
		p.add("secrets", "fail", "should not be published: %s", some(secrets))
	}
	if err == nil && len(odd)+len(large)+len(markers)+len(secrets) == 0 {
		p.add("files", "ok", "%d changed", len(p.files))
	}
}

// board compares with what the others have in hand.
func (p *preflight) board(g global) {
	c := newAPIClient(g)
	c.http = &http.Client{Timeout: 3 * time.Second}
	var out struct {
		Locks []db.FileLock `json:"locks"`
		Tasks []db.Task     `json:"tasks"`
	}
	if c.do(http.MethodGet, "/api/locks", nil, &out) != nil || c.do(http.MethodGet, "/api/tasks?state=open", nil, &out) != nil {
		p.add("board", "warn", "not running, so locks and tasks are not checked")
		return
	}
	me := whoAmI(c)
	var held []string
	for _, name := range p.files {
		key := realKey(filepath.Join(string(p.r), filepath.FromSlash(name)))
		for _, l := range out.Locks {
			if l.OwnerAgent != me && !locks.IsName(l.FilePath) && locks.Covers(realKey(l.FilePath), key) {
				held = append(held, name+" by @"+l.OwnerAgent)
				break
			}
		}
	}
	var mine []string
	for _, t := range out.Tasks {
		if t.Owner != nil && *t.Owner == me && t.State != db.StateQueued {
			mine = append(mine, t.ID)
		}
	}
	if len(held) > 0 {
		p.add("board", "warn", "locked, so still being changed: %s", some(held))
	}
	if len(mine) > 0 {
		p.add("board", "warn", "you still hold %s", some(mine))
	}
	if len(held)+len(mine) == 0 {
		p.add("board", "ok", "no lock or open task of yours in the way")
	}
}

var listPulls = func(dir string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "pr", "list", "--state", "open", "--limit", "50", "--json", "number,headRefName,files,isCrossRepository")
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

// pulls finds the pull request that the branch has already, and others that
// change the same files.
func (p *preflight) pulls() {
	data, err := listPulls(string(p.r))
	var list []struct {
		Number            int
		HeadRefName       string
		IsCrossRepository bool
		Files             []struct{ Path string }
	}
	if err != nil || json.Unmarshal(data, &list) != nil {
		p.add("pulls", "warn", "gh could not list the open pull requests")
		return
	}
	var same []string
	others := 0
	for _, pr := range list {
		if pr.HeadRefName == p.branch && !pr.IsCrossRepository {
			p.add("pulls", "ok", "#%d is open for this branch; pushing updates it", pr.Number)
			continue
		}
		others++
		n := 0
		for _, f := range pr.Files {
			if slices.Contains(p.files, f.Path) {
				n++
			}
		}
		if n > 0 {
			same = append(same, fmt.Sprintf("#%d (%d files)", pr.Number, n))
		}
	}
	if len(same) > 0 {
		p.add("pulls", "warn", "change the same files: %s", some(same))
	} else {
		p.add("pulls", "ok", "%d others are open, none on the same files", others)
	}
}

// ownChecks guesses from its files how the project is checked.
func (p *preflight) ownChecks() string {
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join(string(p.r), name))
		return err == nil
	}
	var out []string
	if has("go.mod") {
		out = append(out, "go vet ./...", "go test ./...")
	}
	if has("Cargo.toml") {
		out = append(out, "cargo clippy", "cargo test")
	}
	if has("pyproject.toml") {
		out = append(out, "the tests of pyproject.toml")
	}
	if data, err := os.ReadFile(filepath.Join(string(p.r), "package.json")); err == nil {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		_ = json.Unmarshal(data, &pkg)
		for _, name := range []string{"lint", "typecheck", "test", "build"} {
			if pkg.Scripts[name] != "" {
				out = append(out, "npm run "+name)
			}
		}
	}
	return strings.Join(out, ", ")
}
