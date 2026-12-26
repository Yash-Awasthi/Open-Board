package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// jira uses version 2 of the interface, whose texts are plain; those of version
// 3 are documents.
type jira struct {
	base, project string
	http          *client
}

type jiraIssue struct {
	Key    string `json:"key"`
	Fields struct {
		Summary     string `json:"summary"`
		Description string `json:"description"`
		Priority    struct {
			Name string `json:"name"`
		} `json:"priority"`
		Status struct {
			Category struct {
				Key string `json:"key"`
			} `json:"statusCategory"`
		} `json:"status"`
	} `json:"fields"`
}

const jiraFields = "summary,description,priority,status"

func (j *jira) String() string { return "Jira " + j.project }

func (j *jira) issue(i jiraIssue) Issue {
	out := Issue{Key: i.Key, Link: j.base + "/browse/" + i.Key, Title: i.Fields.Summary, Text: i.Fields.Description, Closed: i.Fields.Status.Category.Key == "done"}
	switch strings.ToLower(i.Fields.Priority.Name) {
	case "highest", "blocker", "critical":
		out.Priority = level(0)
	case "high", "major":
		out.Priority = level(1)
	case "medium":
		out.Priority = level(2)
	case "low", "lowest", "minor", "trivial":
		out.Priority = level(3)
	}
	return out
}

func quoteJQL(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (j *jira) Open(ctx context.Context, q Query) ([]Issue, bool, error) {
	query := "project = " + quoteJQL(j.project) + " AND statusCategory != Done"
	if q.Label != "" {
		query += " AND labels = " + quoteJQL(q.Label)
	}
	args := url.Values{"jql": {query + " ORDER BY priority DESC, key"}, "fields": {jiraFields}, "maxResults": {"100"}}
	var out []Issue
	path := "/rest/api/2/search/jql"
	for len(out) <= q.Limit {
		var page struct {
			Issues []jiraIssue `json:"issues"`
			Next   string      `json:"nextPageToken"`
			Total  int         `json:"total"`
		}
		err := j.http.do(ctx, http.MethodGet, j.base+path+"?"+args.Encode(), nil, &page)
		if errors.Is(err, errNotFound) && len(out) == 0 && path != "/rest/api/2/search" {
			path = "/rest/api/2/search" // on one's own server
			continue
		}
		if err != nil {
			return nil, false, err
		}
		for _, i := range page.Issues {
			out = append(out, j.issue(i))
		}
		switch {
		case len(page.Issues) == 0:
			return firstOf(out, q.Limit)
		case page.Next != "":
			args.Set("nextPageToken", page.Next)
		case len(out) < page.Total:
			args.Set("startAt", strconv.Itoa(len(out)))
		default:
			return firstOf(out, q.Limit)
		}
	}
	return firstOf(out, q.Limit)
}

func (j *jira) url(key, rest string) string {
	return j.base + "/rest/api/2/issue/" + url.PathEscape(key) + rest
}

func (j *jira) Get(ctx context.Context, key string) (Issue, error) {
	var i jiraIssue
	err := j.http.do(ctx, http.MethodGet, j.url(key, "?fields="+jiraFields), nil, &i)
	return j.issue(i), err
}

func (j *jira) Create(ctx context.Context, title, text string) (Issue, error) {
	var made jiraIssue
	err := j.http.do(ctx, http.MethodPost, j.base+"/rest/api/2/issue", map[string]any{"fields": map[string]any{
		"project": map[string]string{"key": j.project}, "issuetype": map[string]string{"name": envOr("JIRA_ISSUE_TYPE", "Task")},
		"summary": title, "description": text}}, &made)
	if err == nil && made.Key == "" {
		err = errors.New("Jira did not say which issue it made")
	}
	return j.issue(made), err
}

func (j *jira) Close(ctx context.Context, key string) error {
	var out struct {
		Transitions []struct {
			ID string `json:"id"`
			To struct {
				Category struct {
					Key string `json:"key"`
				} `json:"statusCategory"`
			} `json:"to"`
		} `json:"transitions"`
	}
	if err := j.http.do(ctx, http.MethodGet, j.url(key, "/transitions"), nil, &out); err != nil {
		return err
	}
	for _, t := range out.Transitions {
		if t.To.Category.Key == "done" {
			return j.http.do(ctx, http.MethodPost, j.url(key, "/transitions"), map[string]any{"transition": map[string]string{"id": t.ID}}, nil)
		}
	}
	return fmt.Errorf("the workflow of %s has no step from here to done", key)
}

func (j *jira) Key(link string) (string, bool) {
	key, ok := after(link, j.base+"/browse/")
	_, ok2 := number(strings.TrimPrefix(key, j.project+"-"), true)
	return key, ok && ok2 && strings.HasPrefix(key, j.project+"-")
}
