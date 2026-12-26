package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/api"
	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/mcp"
	"github.com/Yash-Awasthi/open-board/pkg/tracker"
)

const issuesUsage = `usage:
  ob issues pull <tracker> --room <room> [--project <p>] [--label <l>] [--limit 50] [--dry-run]
  ob issues push <tracker> [<task-id>...] [--project <p>] [--yes]

pull turns open issues into tasks, and updates and closes those it made before.
push closes the issues whose tasks are done, and makes issues of the tasks named.
It only shows what it would do until it is given --yes.

Each tracker is set up by the environment:
  github   the gh program; --project owner/repo (default: this repository)
  gitlab   GITLAB_TOKEN, GITLAB_PROJECT (group/project), GITLAB_URL for one's own server
  jira     JIRA_URL, JIRA_API_TOKEN, JIRA_PROJECT (key), JIRA_EMAIL for Jira Cloud
  linear   LINEAR_API_KEY, LINEAR_TEAM (key, such as ENG)
  azure    AZURE_DEVOPS_PAT, AZURE_DEVOPS_ORG, AZURE_DEVOPS_PROJECT
  notion   NOTION_TOKEN, NOTION_DATA_SOURCE (id)
`

// maxClosed bounds how many finished tasks a push asks the tracker about.
const maxClosed = 100

var openTracker = tracker.Open

func cmdIssues(g global, args []string) int {
	fs := newFlags("issues")
	project := fs.String("project", "", "project in the tracker")
	room := fs.String("room", "", "room for new tasks")
	label := fs.String("label", "", "only issues with this label")
	limit := fs.Int("limit", 50, "most issues to read")
	dry := fs.Bool("dry-run", false, "show what a pull would change")
	yes := fs.Bool("yes", false, "write to the tracker")
	as := fs.String("as", "", "who does it (default: the agent of this shell, else a person)")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	if len(pos) < 2 || pos[0] != "pull" && pos[0] != "push" || pos[0] == "pull" && (len(pos) > 2 || *room == "") {
		fmt.Fprint(os.Stderr, issuesUsage)
		return 2
	}
	if *limit < 1 || *limit > 400 {
		return misuse("--limit runs from 1 to 400")
	}
	here := mcp.Project(".")
	t, err := openTracker(pos[1], *project, here)
	if err != nil {
		return fail(err)
	}
	c := newAPIClient(g)
	if *as == "" {
		*as = whoAmI(c)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var all struct {
		Tasks []db.Task `json:"tasks"`
	}
	if err := c.do(http.MethodGet, "/api/tasks", nil, &all); err != nil {
		return fail(err)
	}
	if pos[0] == "push" {
		return pushIssues(ctx, g, c, t, all.Tasks, pos[2:], *yes)
	}

	list, more, err := t.Open(ctx, tracker.Query{Label: *label, Limit: *limit})
	if err != nil {
		return fail(err)
	}
	type issueIn struct {
		Link     string `json:"link"`
		Title    string `json:"title"`
		Text     string `json:"text"`
		Priority *int   `json:"priority"`
		Closed   bool   `json:"closed"`
	}
	in, seen := []issueIn{}, map[string]bool{}
	add := func(i tracker.Issue) {
		seen[i.Link] = true
		in = append(in, issueIn{i.Link, i.Title, i.Text, i.Priority, i.Closed})
	}
	for _, i := range list {
		add(i)
	}
	// An issue missing from the list may be closed, or left out by the label or
	// the limit.
	for _, task := range all.Tasks {
		key, ours := t.Key(task.Link)
		if !ours || seen[task.Link] || task.State == db.StateDone || task.State == db.StateFailed {
			continue
		}
		i, err := t.Get(ctx, key)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: %s: %v\n", task.Link, err)
			continue
		}
		i.Link = task.Link
		add(i)
	}
	var out struct {
		Added   []string `json:"added"`
		Changed []string `json:"changed"`
		Closed  []string `json:"closed"`
		Skipped []string `json:"skipped"`
	}
	ask := map[string]any{"thread": *room, "project": here, "by": *as, "dry": *dry, "issues": in}
	if err := c.do(http.MethodPost, "/api/issues", ask, &out); err != nil {
		return fail(err)
	}
	if g.json {
		return printJSON(out)
	}
	for _, part := range []struct {
		sign string
		list []string
	}{{"+", out.Added}, {"~", out.Changed}, {"closed", out.Closed}, {"skipped", out.Skipped}} {
		for _, line := range part.list {
			fmt.Println(part.sign, line)
		}
	}
	fmt.Printf("%s: %d open issues read; %d new, %d changed, %d closed\n", t, len(list), len(out.Added), len(out.Changed), len(out.Closed))
	if more {
		fmt.Println("there are more; raise --limit or use --label")
	}
	return 0
}

func pushIssues(ctx context.Context, g global, c *apiClient, t tracker.Tracker, all []db.Task, ids []string, yes bool) int {
	named := map[string]bool{}
	for _, id := range ids {
		named[id] = true
	}
	type step struct {
		Task string `json:"task"`
		Do   string `json:"do"`
		Link string `json:"link,omitempty"`
	}
	done := []step{}
	failed := 0
	report := func(s step, err error) {
		if err != nil {
			failed++
			fmt.Fprintf(os.Stderr, "error: %s: %v\n", s.Task, err)
			return
		}
		done = append(done, s)
		if !g.json {
			fmt.Println(strings.TrimSpace(s.Do + " " + s.Task + " " + s.Link))
		}
	}
	checked := 0
	for _, task := range all {
		if named[task.ID] && task.Link != "" {
			fmt.Fprintf(os.Stderr, "%s has an issue already: %s\n", task.ID, task.Link)
		}
		if named[task.ID] && task.Link == "" {
			delete(named, task.ID)
			s := step{Task: task.ID, Do: "create an issue for"}
			var err error
			if what := api.FindCredential(task.Title + "\n" + task.ContractInterface); what != "" {
				err = fmt.Errorf("it seems to contain %s", what)
			} else if yes {
				var made tracker.Issue
				if made, err = t.Create(ctx, task.Title, task.ContractInterface); err == nil {
					s.Do, s.Link, task.Link = "created an issue for", made.Link, made.Link
					if err = c.do(http.MethodPost, "/api/tasks/link", map[string]string{"task_id": task.ID, "link": made.Link}, nil); err != nil {
						err = fmt.Errorf("%s was created but the board could not note it: %w", made.Link, err)
					}
				}
			}
			report(s, err)
			if err != nil {
				continue
			}
		}
		delete(named, task.ID)
		key, ours := t.Key(task.Link)
		if !ours || task.State != db.StateDone || checked == maxClosed {
			continue
		}
		checked++
		issue, err := t.Get(ctx, key)
		if err == nil && issue.Closed {
			continue
		}
		s := step{Task: task.ID, Do: "close the issue of", Link: task.Link}
		if err == nil && yes {
			s.Do, err = "closed the issue of", t.Close(ctx, key)
		}
		report(s, err)
	}
	for id := range named {
		report(step{Task: id}, fmt.Errorf("there is no such task"))
	}
	if g.json {
		printJSON(done)
	} else if len(done) == 0 && failed == 0 {
		fmt.Println("nothing to do")
	} else if !yes && len(done) > 0 {
		fmt.Printf("nothing was written to %s; do it with --yes\n", t)
	}
	if failed > 0 {
		return 1
	}
	return 0
}
