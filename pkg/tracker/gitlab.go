package tracker

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type gitlab struct {
	base, project string
	http          *client
}

type glIssue struct {
	IID         int      `json:"iid"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	State       string   `json:"state"`
	Labels      []string `json:"labels"`
}

func (g *gitlab) String() string { return "GitLab " + g.project }

func (g *gitlab) url(path string) string {
	return g.base + "/api/v4/projects/" + url.PathEscape(g.project) + "/issues" + path
}

// link is built here, since GitLab has more than one address for an issue.
func (g *gitlab) prefix() string { return g.base + "/" + g.project + "/-/issues/" }

func (g *gitlab) issue(i glIssue) Issue {
	out := Issue{Key: strconv.Itoa(i.IID), Link: g.prefix() + strconv.Itoa(i.IID), Title: i.Title, Text: i.Description, Closed: i.State == "closed"}
	for _, l := range i.Labels {
		if p := fromLabel(l); p != nil {
			out.Priority = p
		}
	}
	return out
}

func (g *gitlab) Open(ctx context.Context, q Query) ([]Issue, bool, error) {
	var out []Issue
	for page := 1; len(out) <= q.Limit; page++ {
		args := url.Values{"state": {"opened"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		if q.Label != "" {
			args.Set("labels", q.Label)
		}
		var list []glIssue
		if err := g.http.do(ctx, http.MethodGet, g.url("?"+args.Encode()), nil, &list); err != nil {
			return nil, false, err
		}
		for _, i := range list {
			out = append(out, g.issue(i))
		}
		if len(list) < 100 {
			break
		}
	}
	return firstOf(out, q.Limit)
}

func (g *gitlab) Get(ctx context.Context, key string) (Issue, error) {
	var i glIssue
	err := g.http.do(ctx, http.MethodGet, g.url("/"+key), nil, &i)
	return g.issue(i), err
}

func (g *gitlab) Create(ctx context.Context, title, text string) (Issue, error) {
	var i glIssue
	err := g.http.do(ctx, http.MethodPost, g.url(""), map[string]string{"title": title, "description": text}, &i)
	if err == nil && i.IID == 0 {
		err = fmt.Errorf("GitLab did not say which issue it made")
	}
	return g.issue(i), err
}

func (g *gitlab) Close(ctx context.Context, key string) error {
	return g.http.do(ctx, http.MethodPut, g.url("/"+key), map[string]string{"state_event": "close"}, nil)
}

func (g *gitlab) Key(link string) (string, bool) {
	if strings.Contains(g.project, "..") {
		return "", false
	}
	return number(after(link, g.prefix()))
}
