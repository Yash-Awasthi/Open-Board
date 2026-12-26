package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/mcp"
)

const (
	sharedFile  = "board.json"
	gitPatience = 2 * time.Minute
	shareTries  = 5
)

func cmdHistory(g global, args []string) int {
	fs := newFlags("history")
	limit := fs.Int("limit", 50, "changes to show")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	if len(pos) != 1 {
		return misuse("usage: ob history <task-id> [--limit 50]")
	}
	var out struct {
		Task    db.Task     `json:"task"`
		Changes []db.Change `json:"changes"`
	}
	path := "/api/tasks/history?id=" + url.QueryEscape(pos[0]) + "&limit=" + strconv.Itoa(*limit)
	if err := newAPIClient(g).do(http.MethodGet, path, nil, &out); err != nil {
		return fail(err)
	}
	if g.json {
		return printJSON(out)
	}
	if len(out.Changes) == 0 {
		fmt.Println("no change since the board began to keep history")
	}
	for _, c := range out.Changes {
		var what []string
		for _, f := range []struct {
			name  string
			value *string
		}{{"", c.State}, {"holder", c.Owner}, {"title", c.Title}, {"for", c.Assignee}, {"after", c.DependsOn}, {"contract", c.Contract}} {
			switch {
			case f.value == nil:
			case f.name == "":
				what = append(what, *f.value)
			case *f.value == "":
				what = append(what, "no "+f.name)
			default:
				what = append(what, f.name+" "+truncate(*f.value, 100))
			}
		}
		if c.Priority != nil {
			what = append(what, fmt.Sprintf("priority %d", *c.Priority))
		}
		fmt.Printf("%s  %s\n", c.At.Local().Format("2006-01-02 15:04:05"), strings.Join(what, ", "))
	}
	return 0
}

func cmdBranch(g global, args []string) int {
	const usage = "usage: ob branch [list | create <name> | diff <name> | merge <name> [--dry-run] | delete <name> [--force]] [--as <agent>]"
	fs := newFlags("branch")
	as := fs.String("as", "", "who does it (default: the agent of this shell, else a person)")
	dry := fs.Bool("dry-run", false, "show what a merge would do")
	force := fs.Bool("force", false, "delete it with changes that are not merged")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	c := newAPIClient(g)
	if len(pos) == 0 || len(pos) == 1 && pos[0] == "list" {
		var out struct {
			Branches []struct {
				Name          string   `json:"name"`
				Ahead, Behind int      `json:",omitempty"`
				Conflicts     []string `json:"conflicts"`
			} `json:"branches"`
		}
		if err := c.do(http.MethodGet, "/api/branches", nil, &out); err != nil {
			return fail(err)
		}
		if g.json {
			return printJSON(out)
		}
		if len(out.Branches) == 0 {
			fmt.Println("no branches of " + g.channel)
		}
		for _, b := range out.Branches {
			fmt.Printf("%s  %d changes to merge, %d behind, %d conflicts\n", b.Name, b.Ahead, b.Behind, len(b.Conflicts))
		}
		return 0
	}
	if len(pos) != 2 || !slices.Contains([]string{"create", "diff", "merge", "delete"}, pos[0]) {
		return misuse(usage)
	}
	op, name := pos[0], pos[1]
	if op == "diff" {
		op, *dry = "merge", true
	}
	if *as == "" {
		*as = whoAmI(c)
	}
	var report db.MergeReport
	if err := c.do(http.MethodPost, "/api/branches", map[string]any{"op": op, "name": name, "by": *as, "dry": *dry, "force": *force}, &report); err != nil {
		return fail(err)
	}
	if g.json {
		return printJSON(report)
	}
	switch op {
	case "create":
		fmt.Printf("%s is a branch of %s; work on it with --channel %s\n", name, g.channel, name)
	case "delete":
		fmt.Println("deleted " + name)
	default:
		printReport(report, name, g.channel)
	}
	return 0
}

func printReport(r db.MergeReport, here, there string) {
	for _, part := range []struct {
		title string
		list  []string
	}{{"changes to " + there, r.Sent}, {"changes to " + here, r.Received}, {"changed on both sides", r.Conflicts}} {
		if len(part.list) == 0 {
			continue
		}
		fmt.Printf("%s: %d\n", part.title, len(part.list))
		for i, line := range part.list {
			if i == 40 {
				fmt.Printf("  and %d more\n", len(part.list)-i)
				break
			}
			fmt.Println("  " + line)
		}
	}
	for from, to := range r.Renamed {
		fmt.Printf("%s is now %s: the id was taken\n", from, to)
	}
	for _, h := range r.Stopped {
		fmt.Printf("%s was closed under @%s\n", h.Task.ID, h.Owner)
	}
	if len(r.Sent)+len(r.Received)+len(r.Conflicts) == 0 {
		fmt.Println("nothing to do")
	}
}

// published reads the board that the remote has. An empty commit means that it
// has none.
func (r repo) published(remote, ref string) (doc db.Doc, commit string, err error) {
	out, err := r.patient(gitPatience, "ls-remote", "--", remote, ref)
	if err != nil || out == "" {
		return doc, "", err
	}
	commit, _, _ = strings.Cut(out, "\t")
	if _, err := r.patient(gitPatience, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--", remote, ref); err != nil {
		return doc, "", err
	}
	file := commit + ":" + sharedFile
	size, err := r.git("cat-file", "-s", file)
	if err != nil {
		return doc, "", err
	}
	if n, _ := strconv.Atoi(size); n > 7<<20 {
		return doc, "", fmt.Errorf("the shared board is too large (%s)", humanBytes(int64(n)))
	}
	data, err := r.git("cat-file", "blob", file)
	if err == nil {
		err = json.Unmarshal([]byte(data), &doc)
	}
	return doc, commit, err
}

// publish puts doc on the remote as the successor of parent.
func (r repo) publish(remote, ref, parent string, doc db.Doc, changes int) error {
	data, err := json.MarshalIndent(doc, "", " ") // a line per field, for git to compare
	if err != nil {
		return err
	}
	blob, err := r.feed(string(data)+"\n", "hash-object", "-w", "--stdin")
	if err != nil {
		return err
	}
	tree, err := r.feed("100644 blob "+blob+"\t"+sharedFile+"\n", "mktree")
	if err != nil {
		return err
	}
	args := []string{"commit-tree", tree, "-m", fmt.Sprintf("Board: %d changes", changes)}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	commit, err := r.git(args...)
	if err != nil {
		return err
	}
	_, err = r.patient(gitPatience, "push", "--quiet", "--", remote, commit+":"+ref)
	return err
}

// outrun reports a push that failed since someone else pushed first.
func outrun(err error) bool {
	var said *gitError
	return errors.As(err, &said) && slices.ContainsFunc([]string{"fetch first", "non-fast-forward", "cannot lock ref", "failed to update ref", "stale info", "reference already exists"},
		func(s string) bool { return strings.Contains(said.said, s) })
}

// cmdShare merges the tasks and notes of this repository with those that other
// machines put on its remote, and puts the result there.
func cmdShare(g global, args []string) int {
	fs := newFlags("share")
	remote := fs.String("remote", "origin", "git remote to share through")
	messages := fs.Bool("messages", false, "share the latest messages too")
	create := fs.Bool("create", false, "publish the board on a remote that has none")
	dry := fs.Bool("dry-run", false, "show what would change")
	as := fs.String("as", "", "who does it (default: the agent of this shell, else a person)")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	if len(pos) > 0 {
		return misuse("usage: ob share [--remote origin] [--messages] [--create] [--dry-run]")
	}
	r := repo(".")
	project := mcp.Project(".")
	if project == "" {
		return misuse("this is not a git repository")
	}
	address, err := r.git("remote", "get-url", "--", *remote)
	if err != nil {
		return fail(err)
	}
	if u, err := url.Parse(address); err == nil && u.User != nil {
		u.User = nil
		address = u.String()
	}
	c := newAPIClient(g)
	if *as == "" {
		*as = whoAmI(c)
	}
	ref := "refs/open-board/" + g.channel
	name := "git:" + *remote + " " + project
	var received []string // in tries that others outran
	for try := 1; ; try++ {
		theirs, commit, err := r.published(*remote, ref)
		if err != nil {
			return fail(err)
		}
		if commit == "" && !*create && !*dry {
			fmt.Fprintf(os.Stderr, "error: %s has no board yet\nEveryone who can read that repository will be able to read the tasks and notes of %s.\nSee them with --dry-run, publish them with --create\n", address, project)
			return 1
		}
		var out struct {
			Doc    db.Doc         `json:"doc"`
			Report db.MergeReport `json:"report"`
		}
		ask := map[string]any{"name": name, "project": project, "by": *as, "messages": *messages, "dry": *dry, "doc": theirs}
		if err := c.do(http.MethodPost, "/api/share", ask, &out); err != nil {
			return fail(err)
		}
		if !*dry && (len(out.Report.Sent) > 0 || commit == "") {
			if err := r.publish(*remote, ref, commit, out.Doc, len(out.Report.Sent)); outrun(err) && try < shareTries {
				received = append(received, out.Report.Received...)
				continue
			} else if err != nil {
				return fail(err)
			}
		}
		if !*dry {
			if err := c.do(http.MethodPost, "/api/share", map[string]any{"name": name, "project": project, "done": true, "doc": out.Doc}, nil); err != nil {
				return fail(err)
			}
		}
		out.Report.Received = append(received, out.Report.Received...)
		if g.json {
			return printJSON(out.Report)
		}
		printReport(out.Report, "this board", address)
		return 0
	}
}
