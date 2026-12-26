// Package tracker reads and writes the issues of a GitHub repository.
package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strconv"
	"strings"
)

// Issue is one entry of a tracker.
type Issue struct {
	Key      string // what the tracker calls it
	Link     string
	Title    string
	Text     string
	Priority *int // 0, the most urgent, to 3; nil when it says nothing
	Closed   bool
}

// Query narrows a list of open issues.
type Query struct {
	Label string
	Limit int
}

// Tracker is one project in one tracker.
type Tracker interface {
	// Open lists the open issues, and whether there are more than the limit.
	Open(ctx context.Context, q Query) (list []Issue, more bool, err error)
	Get(ctx context.Context, key string) (Issue, error)
	Create(ctx context.Context, title, text string) (Issue, error)
	Close(ctx context.Context, key string) error
	// Key takes the key out of the address of an issue in this project.
	Key(link string) (key string, ok bool)
	// String names the project, for people.
	String() string
}

// GitHub returns the issues of a repository, given as owner/repo.
func GitHub(repo string) (Tracker, error) {
	if strings.Count(repo, "/") != 1 || strings.ContainsAny(repo, " ?#") {
		return nil, errors.New("name the repository with --repo owner/repo")
	}
	return &github{repo: repo}, nil
}

// github goes through the gh program, which the user has signed in to.
type github struct{ repo string }

func excerpt(data []byte) string {
	s := []rune(strings.Join(strings.Fields(string(data)), " "))
	return string(s[:min(len(s), 200)])
}

func level(n int) *int { return &n }

var runGH = func(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	var exit *exec.ExitError
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return nil, errors.New("the gh program is not installed")
	case errors.As(err, &exit):
		return nil, errors.New("gh: " + excerpt(exit.Stderr))
	}
	return out, err
}

const ghFields = "number,title,body,url,state,labels"

type ghIssue struct {
	Number                  int
	Title, Body, URL, State string
	Labels                  []struct{ Name string }
}

func (i ghIssue) issue() Issue {
	out := Issue{Key: strconv.Itoa(i.Number), Link: i.URL, Title: i.Title, Text: i.Body, Closed: strings.EqualFold(i.State, "closed")}
	for _, l := range i.Labels {
		if p := fromLabel(l.Name); p != nil {
			out.Priority = p
		}
	}
	return out
}

// fromLabel reads the usual ways to label a priority.
func fromLabel(name string) *int {
	name = strings.ToLower(name)
	for _, prefix := range []string{"priority::", "priority:", "priority/", "priority-", "priority "} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			name = strings.TrimSpace(rest)
		}
	}
	switch name {
	case "p0", "critical", "urgent":
		return level(0)
	case "p1", "high":
		return level(1)
	case "p2", "medium":
		return level(2)
	case "p3", "low":
		return level(3)
	}
	return nil
}

func (g *github) String() string { return "GitHub " + g.repo }

func (g *github) Open(ctx context.Context, q Query) ([]Issue, bool, error) {
	args := []string{"issue", "list", "--repo", g.repo, "--state", "open", "--limit", strconv.Itoa(q.Limit + 1), "--json", ghFields}
	if q.Label != "" {
		args = append(args, "--label", q.Label)
	}
	data, err := runGH(ctx, "", args...)
	if err != nil {
		return nil, false, err
	}
	var list []ghIssue
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, false, err
	}
	var out []Issue
	for _, i := range list {
		out = append(out, i.issue())
	}
	return firstOf(out, q.Limit)
}

func firstOf(list []Issue, limit int) ([]Issue, bool, error) {
	if len(list) > limit {
		return list[:limit], true, nil
	}
	return list, false, nil
}

func (g *github) Get(ctx context.Context, key string) (Issue, error) {
	data, err := runGH(ctx, "", "issue", "view", key, "--repo", g.repo, "--json", ghFields)
	if err != nil {
		return Issue{}, err
	}
	var i ghIssue
	err = json.Unmarshal(data, &i)
	return i.issue(), err
}

func (g *github) Create(ctx context.Context, title, text string) (Issue, error) {
	data, err := runGH(ctx, text, "issue", "create", "--repo", g.repo, "--title="+title, "--body-file", "-")
	if err != nil {
		return Issue{}, err
	}
	lines := strings.Fields(string(data))
	if len(lines) == 0 {
		return Issue{}, errors.New("gh did not say which issue it made")
	}
	link := lines[len(lines)-1]
	key, ok := g.Key(link)
	if !ok {
		return Issue{}, errors.New("gh did not say which issue it made")
	}
	return Issue{Key: key, Link: link, Title: title, Text: text}, nil
}

func (g *github) Close(ctx context.Context, key string) error {
	_, err := runGH(ctx, "", "issue", "close", key, "--repo", g.repo)
	return err
}

func (g *github) Key(link string) (string, bool) {
	prefix := "https://github.com/" + g.repo + "/issues/"
	if len(link) < len(prefix) || !strings.EqualFold(link[:len(prefix)], prefix) {
		return "", false
	}
	key, _, _ := strings.Cut(strings.ReplaceAll(link[len(prefix):], "?", "#"), "#")
	_, err := strconv.Atoi(key)
	return key, err == nil
}
