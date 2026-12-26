package tracker

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// azure is Azure DevOps Boards.
type azure struct {
	base, project string
	http          *client
}

const (
	azureVersion = "api-version=7.1"
	azureFields  = "System.Title,System.Description,System.State,System.WorkItemType,Microsoft.VSTS.Common.Priority"
)

type workItem struct {
	ID     int `json:"id"`
	Fields struct {
		Title       string  `json:"System.Title"`
		Description string  `json:"System.Description"`
		State       string  `json:"System.State"`
		Type        string  `json:"System.WorkItemType"`
		Priority    float64 `json:"Microsoft.VSTS.Common.Priority"`
	} `json:"fields"`
}

func (a *azure) String() string { return "Azure DevOps " + a.project }

func (a *azure) url(path string) string { return a.base + "/" + url.PathEscape(a.project) + path }

func (a *azure) prefix() string { return a.url("/_workitems/edit/") }

var (
	breaks = regexp.MustCompile(`(?i)<(?:br|/p|/div|/li|/tr|/h[1-6])\b[^>]*>`)
	marks  = regexp.MustCompile(`<[^>]*>`)
)

func fromHTML(s string) string {
	return strings.TrimSpace(html.UnescapeString(marks.ReplaceAllString(breaks.ReplaceAllString(s, "\n"), "")))
}

func toHTML(s string) string { return strings.ReplaceAll(html.EscapeString(s), "\n", "<br>") }

func (a *azure) issue(w workItem, closed bool) Issue {
	id := strconv.Itoa(w.ID)
	out := Issue{Key: id, Link: a.prefix() + id, Title: w.Fields.Title, Text: fromHTML(w.Fields.Description), Closed: closed}
	if p := int(w.Fields.Priority); p >= 1 && p <= 4 {
		out.Priority = level(p - 1)
	}
	return out
}

func quoteWIQL(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (a *azure) Open(ctx context.Context, q Query) ([]Issue, bool, error) {
	query := `SELECT [System.Id] FROM WorkItems WHERE [System.TeamProject] = @project AND [System.State] NOT IN ('Done', 'Closed', 'Completed', 'Removed')`
	if q.Label != "" {
		query += " AND [System.Tags] CONTAINS " + quoteWIQL(q.Label)
	}
	var found struct {
		WorkItems []struct {
			ID int `json:"id"`
		} `json:"workItems"`
	}
	if err := a.http.send(ctx, http.MethodPost, a.url("/_apis/wit/wiql?"+azureVersion+"&$top="+strconv.Itoa(q.Limit+1)), "application/json", true,
		map[string]string{"query": query + " ORDER BY [Microsoft.VSTS.Common.Priority], [System.Id]"}, &found); err != nil {
		return nil, false, err
	}
	var out []Issue
	for len(found.WorkItems) > 0 {
		n := min(len(found.WorkItems), 200)
		var ids []string
		for _, w := range found.WorkItems[:n] {
			ids = append(ids, strconv.Itoa(w.ID))
		}
		found.WorkItems = found.WorkItems[n:]
		var page struct {
			Value []workItem `json:"value"`
		}
		if err := a.http.do(ctx, http.MethodGet, a.url("/_apis/wit/workitems?"+azureVersion+"&ids="+strings.Join(ids, ",")+"&fields="+azureFields), nil, &page); err != nil {
			return nil, false, err
		}
		for _, w := range page.Value {
			out = append(out, a.issue(w, false))
		}
	}
	return firstOf(out, q.Limit)
}

// done names the states of a type that mean the work is over. Each process has
// its own.
func (a *azure) done(ctx context.Context, kind string) ([]string, error) {
	var out struct {
		Value []struct {
			Name     string `json:"name"`
			Category string `json:"category"`
		} `json:"value"`
	}
	if err := a.http.do(ctx, http.MethodGet, a.url("/_apis/wit/workitemtypes/"+url.PathEscape(kind)+"/states?"+azureVersion), nil, &out); err != nil {
		return nil, err
	}
	var names []string
	for _, s := range out.Value {
		if s.Category == "Completed" {
			names = append(names, s.Name)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("a %s has no state for completed work", kind)
	}
	return names, nil
}

func (a *azure) get(ctx context.Context, key string) (w workItem, done []string, err error) {
	if err = a.http.do(ctx, http.MethodGet, a.url("/_apis/wit/workitems/"+url.PathEscape(key)+"?"+azureVersion+"&fields="+azureFields), nil, &w); err == nil {
		done, err = a.done(ctx, w.Fields.Type)
	}
	return w, done, err
}

func (a *azure) Get(ctx context.Context, key string) (Issue, error) {
	w, done, err := a.get(ctx, key)
	closed := w.Fields.State == "Removed"
	for _, s := range done {
		closed = closed || s == w.Fields.State
	}
	return a.issue(w, closed), err
}

type patch struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value string `json:"value"`
}

func (a *azure) Create(ctx context.Context, title, text string) (Issue, error) {
	var w workItem
	err := a.http.send(ctx, http.MethodPost, a.url("/_apis/wit/workitems/$"+url.PathEscape(envOr("AZURE_DEVOPS_TYPE", "Task"))+"?"+azureVersion), "application/json-patch+json", false,
		[]patch{{"add", "/fields/System.Title", title}, {"add", "/fields/System.Description", toHTML(text)}}, &w)
	if err == nil && w.ID == 0 {
		err = errors.New("Azure DevOps did not say which item it made")
	}
	return a.issue(w, false), err
}

func (a *azure) Close(ctx context.Context, key string) error {
	_, done, err := a.get(ctx, key)
	if err != nil {
		return err
	}
	return a.http.send(ctx, http.MethodPatch, a.url("/_apis/wit/workitems/"+url.PathEscape(key)+"?"+azureVersion), "application/json-patch+json", false,
		[]patch{{"add", "/fields/System.State", done[0]}}, nil)
}

func (a *azure) Key(link string) (string, bool) { return number(after(link, a.prefix())) }
