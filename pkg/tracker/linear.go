package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type linear struct {
	base, team string
	http       *client
}

type linearIssue struct {
	Identifier, Title, Description, URL string
	Priority                            int
	State                               struct{ Type string }
}

const linearFields = `identifier title description url priority state { type }`

func (l *linear) String() string { return "Linear " + l.team }

func (l *linear) issue(i linearIssue) Issue {
	out := Issue{Key: i.Identifier, Title: i.Title, Text: i.Description, Closed: i.State.Type == "completed" || i.State.Type == "canceled"}
	// What follows the identifier is made from the title.
	if at := strings.Index(i.URL, "/"+i.Identifier); at >= 0 && i.Identifier != "" {
		out.Link = i.URL[:at+1+len(i.Identifier)]
	}
	if i.Priority >= 1 && i.Priority <= 4 {
		out.Priority = level(i.Priority - 1)
	}
	return out
}

func (l *linear) ask(ctx context.Context, repeat bool, query string, vars map[string]any, out any) error {
	var answer struct {
		Data   json.RawMessage
		Errors []struct{ Message string }
	}
	err := l.http.send(ctx, http.MethodPost, l.base, "application/json", repeat, map[string]any{"query": query, "variables": vars}, &answer)
	if err != nil {
		return err
	}
	if len(answer.Errors) > 0 {
		return errors.New("Linear: " + excerpt([]byte(answer.Errors[0].Message)))
	}
	return json.Unmarshal(answer.Data, out)
}

func (l *linear) Open(ctx context.Context, q Query) ([]Issue, bool, error) {
	filter := map[string]any{"team": map[string]any{"key": map[string]string{"eq": l.team}},
		"state": map[string]any{"type": map[string]any{"nin": []string{"completed", "canceled"}}}}
	if q.Label != "" {
		filter["labels"] = map[string]any{"name": map[string]string{"eq": q.Label}}
	}
	vars := map[string]any{"filter": filter}
	var out []Issue
	for len(out) <= q.Limit {
		var page struct {
			Issues struct {
				Nodes    []linearIssue
				PageInfo struct {
					HasNextPage bool
					EndCursor   string
				}
			}
		}
		if err := l.ask(ctx, true, `query($filter: IssueFilter, $after: String) { issues(first: 100, after: $after, filter: $filter) {
			nodes { `+linearFields+` } pageInfo { hasNextPage endCursor } } }`, vars, &page); err != nil {
			return nil, false, err
		}
		for _, i := range page.Issues.Nodes {
			out = append(out, l.issue(i))
		}
		if !page.Issues.PageInfo.HasNextPage {
			break
		}
		vars["after"] = page.Issues.PageInfo.EndCursor
	}
	return firstOf(out, q.Limit)
}

func (l *linear) Get(ctx context.Context, key string) (Issue, error) {
	var out struct{ Issue linearIssue }
	err := l.ask(ctx, true, `query($id: String!) { issue(id: $id) { `+linearFields+` } }`, map[string]any{"id": key}, &out)
	return l.issue(out.Issue), err
}

type linearTeam struct {
	ID     string
	States struct {
		Nodes []struct {
			ID, Type string
			Position float64
		}
	}
}

func (l *linear) find(ctx context.Context) (linearTeam, error) {
	var out struct{ Teams struct{ Nodes []linearTeam } }
	err := l.ask(ctx, true, `query($key: String!) { teams(filter: { key: { eq: $key } }) { nodes { id states { nodes { id type position } } } } }`, map[string]any{"key": l.team}, &out)
	if err == nil && len(out.Teams.Nodes) == 0 {
		err = fmt.Errorf("Linear has no team %s", l.team)
	}
	if err != nil {
		return linearTeam{}, err
	}
	return out.Teams.Nodes[0], nil
}

func (l *linear) Create(ctx context.Context, title, text string) (Issue, error) {
	team, err := l.find(ctx)
	if err != nil {
		return Issue{}, err
	}
	var out struct {
		IssueCreate struct {
			Success bool
			Issue   linearIssue
		}
	}
	err = l.ask(ctx, false, `mutation($input: IssueCreateInput!) { issueCreate(input: $input) { success issue { `+linearFields+` } } }`,
		map[string]any{"input": map[string]string{"teamId": team.ID, "title": title, "description": text}}, &out)
	made := l.issue(out.IssueCreate.Issue)
	if err == nil && (!out.IssueCreate.Success || made.Link == "") {
		err = errors.New("Linear did not make the issue")
	}
	return made, err
}

func (l *linear) Close(ctx context.Context, key string) error {
	team, err := l.find(ctx)
	if err != nil {
		return err
	}
	state, first := "", 0.0
	for _, s := range team.States.Nodes {
		if s.Type == "completed" && (state == "" || s.Position < first) {
			state, first = s.ID, s.Position
		}
	}
	if state == "" {
		return fmt.Errorf("team %s has no state for completed issues", l.team)
	}
	var out struct{ IssueUpdate struct{ Success bool } }
	err = l.ask(ctx, false, `mutation($id: String!, $state: String!) { issueUpdate(id: $id, input: { stateId: $state }) { success } }`,
		map[string]any{"id": key, "state": state}, &out)
	if err == nil && !out.IssueUpdate.Success {
		err = errors.New("Linear did not close " + key)
	}
	return err
}

func (l *linear) Key(link string) (string, bool) {
	u, err := url.Parse(link)
	if err != nil || u.Host != "linear.app" {
		return "", false
	}
	_, key, _ := strings.Cut(u.Path, "/issue/")
	key, _, _ = strings.Cut(key, "/")
	n, ok := strings.CutPrefix(key, l.team+"-")
	_, ok = number(n, ok)
	return key, ok
}
