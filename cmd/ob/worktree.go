package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

type worktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch,omitempty"` // empty when detached
	Main   bool   `json:"main,omitempty"`
	// Changed counts files that are not committed, Unmerged the commits that no
	// other branch has.
	Changed  int      `json:"changed"`
	Unmerged int      `json:"unmerged"`
	Agents   []string `json:"agents,omitempty"`
	locked   string
	missing  bool
}

func cmdWorktree(g global, args []string) int {
	const usage = "usage: ob worktree add <name> [--branch <branch>] [--from <commit>] | list | remove <name> [--delete-branch] [--force]"
	if len(args) == 0 {
		return misuse(usage)
	}
	r := repo(".")
	all, err := r.worktrees()
	if err != nil {
		return fail(err)
	}
	switch op, rest := args[0], args[1:]; op {
	case "add", "create":
		return worktreeAdd(g, all[0], rest)
	case "list", "ls":
		if len(rest) > 0 {
			return misuse(usage)
		}
		return worktreeList(g, all)
	case "remove", "rm":
		return worktreeRemove(g, all, rest)
	}
	return misuse(usage)
}

// worktrees lists the folders of the repository, the main one first.
func (r repo) worktrees() ([]worktree, error) {
	out, err := r.git("worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var all []worktree
	for _, block := range strings.Split(out, "\x00\x00") {
		var w worktree
		for _, field := range strings.Split(block, "\x00") {
			key, value, _ := strings.Cut(field, " ")
			switch key {
			case "worktree":
				w.Path = filepath.FromSlash(value)
			case "branch":
				w.Branch = strings.TrimPrefix(value, "refs/heads/")
			case "locked":
				w.locked = "locked by git: " + value
			case "prunable":
				w.missing = true
			}
		}
		if w.Path != "" {
			w.Main = len(all) == 0
			all = append(all, w)
		}
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("git lists no worktrees here")
	}
	return all, nil
}

func worktreeAdd(g global, main worktree, args []string) int {
	fs := newFlags("worktree add")
	branch := fs.String("branch", "", "branch to work on (default: the name)")
	from := fs.String("from", "", "where a new branch starts (default: the current commit)")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	if len(pos) != 1 || pos[0] == "" || strings.HasPrefix(pos[0], "-") {
		return misuse("usage: ob worktree add <name> [--branch <branch>] [--from <commit>]")
	}
	name := pos[0]
	// Beside the repository, where no search or build in it finds the copy.
	path := name
	if !strings.ContainsAny(name, `/\`) {
		path = filepath.Join(filepath.Dir(main.Path), filepath.Base(main.Path)+"-"+name)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return fail(err)
	}
	if _, err := os.Lstat(path); err == nil {
		return fail(fmt.Errorf("%s already exists", path))
	}
	if *branch == "" {
		*branch = filepath.Base(name)
	}
	r := repo(".")
	if _, err := r.git("check-ref-format", "--branch", *branch); err != nil {
		return fail(fmt.Errorf("%q cannot be a branch name", *branch))
	}
	command := []string{"worktree", "add", "--quiet"}
	if _, err := r.git("show-ref", "--verify", "--quiet", "refs/heads/"+*branch); err == nil {
		if *from != "" {
			return fail(fmt.Errorf("the branch %s exists already; leave out --from to work on it", *branch))
		}
		command = append(command, path, *branch)
	} else {
		start := *from
		if start == "" {
			start = "HEAD"
		}
		commit, err := r.git("rev-parse", "--verify", "--quiet", "--end-of-options", start+"^{commit}")
		if err != nil {
			return fail(fmt.Errorf("%s is not a commit", start))
		}
		command = append(command, "--no-track", "-b", *branch, path, commit)
	}
	if _, err := r.git(command...); err != nil {
		return fail(err)
	}
	if g.json {
		return printJSON(map[string]string{"path": path, "branch": *branch})
	}
	fmt.Printf("%s on branch %s\n", path, *branch)
	if n := changedFiles(r); n > 0 {
		fmt.Printf("%d uncommitted changes here are not in it\n", n)
	}
	return 0
}

func changedFiles(r repo) int {
	out, _ := r.git("status", "--porcelain", "--untracked-files=all")
	return len(lines(out))
}

// unmerged counts the commits of a folder that are on no other branch, tag or
// remote.
func (r repo) unmerged(branch string) int {
	args := []string{"rev-list", "--count", "HEAD", "--not"}
	if branch != "" {
		args = append(args, "--exclude="+branch)
	}
	out, err := r.git(append(args, "--branches", "--remotes", "--tags")...)
	if err != nil {
		return 0 // no commits yet
	}
	n, _ := strconv.Atoi(out)
	return n
}

type folderAgent struct {
	hookAgent
	Folder string `json:"folder"`
}

// presence finds who works in a folder: agents whose session runs there, and
// whoever holds a lock in it.
func presence(c *apiClient) (func(path string) []string, error) {
	var out struct {
		Agents []folderAgent `json:"agents"`
		Locks  []db.FileLock `json:"locks"`
	}
	if err := c.do(http.MethodGet, "/api/agents", nil, &out); err != nil {
		return nil, err
	}
	if err := c.do(http.MethodGet, "/api/locks", nil, &out); err != nil {
		return nil, err
	}
	return func(path string) []string {
		var who []string
		for _, a := range out.Agents {
			// The board knows only the folder's name.
			if a.Alive && strings.EqualFold(a.Folder, filepath.Base(path)) {
				who = append(who, a.Name)
			}
		}
		dir := realKey(path)
		for _, l := range out.Locks {
			if !locks.IsName(l.FilePath) && locks.Covers(dir, realKey(l.FilePath)) && !slices.Contains(who, l.OwnerAgent) {
				who = append(who, l.OwnerAgent)
			}
		}
		return who
	}, nil
}

func worktreeList(g global, all []worktree) int {
	who, err := presence(newAPIClient(g))
	if err != nil {
		who = func(string) []string { return nil }
	}
	var rows [][]string
	for i := range all {
		w := &all[i]
		if w.missing {
			rows = append(rows, []string{w.Path, w.Branch, "folder is gone; git worktree prune forgets it", ""})
			continue
		}
		r := repo(w.Path)
		w.Changed, w.Agents = changedFiles(r), who(w.Path)
		state := "clean"
		if w.Changed > 0 {
			state = fmt.Sprintf("%d changed", w.Changed)
		}
		if !w.Main {
			if w.Unmerged = r.unmerged(w.Branch); w.Unmerged > 0 {
				state += fmt.Sprintf(", %d commits only here", w.Unmerged)
			}
		}
		branch := w.Branch
		if branch == "" {
			branch = "(detached)"
		}
		rows = append(rows, []string{w.Path, branch, state, strings.Join(w.Agents, ", ")})
	}
	if g.json {
		return printJSON(all)
	}
	printTable([]string{"path", "branch", "state", "in use by"}, rows)
	return 0
}

func findWorktree(all []worktree, name string) (worktree, error) {
	abs, _ := filepath.Abs(name)
	main := filepath.Base(all[0].Path)
	var found []worktree
	for _, w := range all {
		base := filepath.Base(w.Path)
		if realKey(w.Path) == realKey(abs) {
			return w, nil
		}
		if base == name || base == main+"-"+name || w.Branch == name {
			found = append(found, w)
		}
	}
	switch len(found) {
	case 0:
		return worktree{}, fmt.Errorf("there is no worktree %s; see ob worktree list", name)
	case 1:
		return found[0], nil
	}
	return worktree{}, fmt.Errorf("%s could mean %s or %s; give the path", name, found[0].Path, found[1].Path)
}

// lostWith says what would be gone for good along with the folder.
func lostWith(w worktree) (why []string, err error) {
	r := repo(w.Path)
	out, err := r.git("status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	if files := lines(out); len(files) > 0 {
		names := []string{}
		for _, f := range files[:min(len(files), 5)] {
			names = append(names, strings.TrimSpace(f[min(len(f), 3):]))
		}
		why = append(why, fmt.Sprintf("%d files are not committed: %s", len(files), strings.Join(names, ", ")))
	}
	if n := r.unmerged(""); w.Branch == "" && n > 0 {
		why = append(why, fmt.Sprintf("%d commits are on no branch", n))
	}
	// Git calls a folder clean whose ignored files hold someone's settings.
	ignored, err := r.git("ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(ignored, "\x00") {
		base := strings.ToLower(filepath.Base(name))
		if strings.HasSuffix(name, "/") || !strings.HasPrefix(base, ".env") && !slices.Contains([]string{".local", ".key", ".pem", ".sqlite", ".db"}, filepath.Ext(base)) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(w.Path, filepath.FromSlash(name)))
		if err != nil {
			continue
		}
		if twin, err := os.ReadFile(filepath.Join(mainFolder(r), filepath.FromSlash(name))); err != nil || string(twin) != string(data) {
			why = append(why, name+" is ignored by git and differs from the one in the main folder")
		}
	}
	return why, nil
}

func mainFolder(r repo) string {
	all, err := r.worktrees()
	if err != nil {
		return ""
	}
	return all[0].Path
}

func worktreeRemove(g global, all []worktree, args []string) int {
	fs := newFlags("worktree remove")
	force := fs.Bool("force", false, "remove it whatever is lost or whoever is in it")
	alsoBranch := fs.Bool("delete-branch", false, "delete its branch too, if that is merged")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	if len(pos) != 1 {
		return misuse("usage: ob worktree remove <name> [--delete-branch] [--force]")
	}
	w, err := findWorktree(all, pos[0])
	if err != nil {
		return fail(err)
	}
	here, _ := os.Getwd()
	switch {
	case w.Main:
		return fail(fmt.Errorf("%s is the repository itself", w.Path))
	case w.missing:
		return fail(fmt.Errorf("%s is gone already; git worktree prune forgets it", w.Path))
	case w.locked != "":
		return fail(fmt.Errorf("%s is %s", w.Path, w.locked))
	case locks.Covers(realKey(w.Path), realKey(here)):
		return fail(fmt.Errorf("you are in %s; go elsewhere first", w.Path))
	}
	why, err := lostWith(w)
	if err != nil {
		return fail(err)
	}
	if who, err := presence(newAPIClient(g)); err != nil {
		fmt.Fprintln(os.Stderr, "warning: the board is not running, so nobody knows whether an agent works there")
	} else if in := who(w.Path); len(in) > 0 {
		why = append(why, "in use by "+strings.Join(in, ", "))
	}
	r := repo(all[0].Path)
	merged := w.Branch == ""
	if *alsoBranch && !merged {
		// git branch -d asks whether the current branch has it; the main one counts too.
		for _, into := range []string{"HEAD", r.mainBranch()} {
			if into != "" {
				if _, err := r.git("merge-base", "--is-ancestor", "refs/heads/"+w.Branch, into); err == nil {
					merged = true
				}
			}
		}
		if !merged {
			why = append(why, fmt.Sprintf("the branch %s is not merged", w.Branch))
		}
	}
	if len(why) > 0 && !*force {
		fmt.Fprintf(os.Stderr, "error: %s stays:\n  %s\n--force removes it all the same, for good\n", w.Path, strings.Join(why, "\n  "))
		return 1
	}
	command := []string{"worktree", "remove"}
	if *force {
		command = append(command, "--force")
	}
	if _, err := r.git(append(command, w.Path)...); err != nil {
		// On Windows a folder that a program has open cannot go. Git forgets the
		// worktree all the same, with its files deleted.
		if left, lerr := r.worktrees(); lerr != nil || slices.ContainsFunc(left, func(o worktree) bool { return o.Path == w.Path }) {
			return fail(err)
		}
		for try := 0; try < 20; try++ {
			if err = os.RemoveAll(w.Path); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: a program still has %s open; delete what is left of it later\n", w.Path)
		}
	}
	fmt.Println("removed " + w.Path)
	switch {
	case w.Branch == "":
	case *alsoBranch:
		if _, err := r.git("branch", "--quiet", "-D", "--", w.Branch); err != nil {
			return fail(err)
		}
		fmt.Println("deleted the branch " + w.Branch)
	default:
		fmt.Printf("the branch %s and its commits stay\n", w.Branch)
	}
	return 0
}
