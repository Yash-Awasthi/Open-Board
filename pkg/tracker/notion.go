package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// notion takes a database with a title and a property of the type status, whose
// group Complete holds what is closed. A text property Description and a select
// Priority are used if there are any.
type notion struct {
	base, source string
	http         *client
	schema       *notionSchema
}

type notionSchema struct {
	title, status string
	done          []string
	text          bool
}

type richText []struct {
	Plain string `json:"plain_text"`
}

func (r richText) String() string {
	var b strings.Builder
	for _, part := range r {
		b.WriteString(part.Plain)
	}
	return b.String()
}

type notionPage struct {
	ID         string `json:"id"`
	Trashed    bool   `json:"in_trash"`
	Properties map[string]struct {
		Title    richText               `json:"title"`
		RichText richText               `json:"rich_text"`
		Status   *struct{ Name string } `json:"status"`
		Select   *struct{ Name string } `json:"select"`
	} `json:"properties"`
}

func (n *notion) String() string { return "Notion " + n.source }

const notionSite = "https://www.notion.so/"

func (n *notion) issue(p notionPage, s *notionSchema) Issue {
	id := strings.ReplaceAll(p.ID, "-", "")
	out := Issue{Key: id, Link: notionSite + id, Title: p.Properties[s.title].Title.String(), Text: p.Properties["Description"].RichText.String(), Closed: p.Trashed}
	if v := p.Properties[s.status].Status; v != nil {
		out.Closed = out.Closed || slices.Contains(s.done, v.Name)
	}
	if v := p.Properties["Priority"].Select; v != nil {
		out.Priority = fromLabel(v.Name)
	}
	return out
}

func (n *notion) learn(ctx context.Context) (*notionSchema, error) {
	if n.schema != nil {
		return n.schema, nil
	}
	var out struct {
		Properties map[string]struct {
			Type   string `json:"type"`
			Status struct {
				Options []struct{ ID, Name string } `json:"options"`
				Groups  []struct {
					Name      string   `json:"name"`
					OptionIDs []string `json:"option_ids"`
				} `json:"groups"`
			} `json:"status"`
		} `json:"properties"`
	}
	if err := n.http.do(ctx, http.MethodGet, n.base+"/data_sources/"+url.PathEscape(n.source), nil, &out); err != nil {
		if errors.Is(err, errNotFound) {
			err = fmt.Errorf("Notion shows no data source %s to this token; share the database with the integration", n.source)
		}
		return nil, err
	}
	s := &notionSchema{text: out.Properties["Description"].Type == "rich_text"}
	for name, p := range out.Properties {
		if p.Type == "title" {
			s.title = name
		}
		if p.Type != "status" || s.status != "" && name != "Status" {
			continue
		}
		s.status, s.done = name, nil
		for _, g := range p.Status.Groups {
			for _, o := range p.Status.Options {
				if g.Name == "Complete" && slices.Contains(g.OptionIDs, o.ID) {
					s.done = append(s.done, o.Name)
				}
			}
		}
	}
	if s.title == "" || len(s.done) == 0 {
		return nil, errors.New("the Notion database needs a property of the type status with a group Complete")
	}
	n.schema = s
	return s, nil
}

func (n *notion) Open(ctx context.Context, q Query) ([]Issue, bool, error) {
	s, err := n.learn(ctx)
	if err != nil {
		return nil, false, err
	}
	var filter []any
	for _, name := range s.done {
		filter = append(filter, map[string]any{"property": s.status, "status": map[string]string{"does_not_equal": name}})
	}
	if q.Label != "" {
		filter = append(filter, map[string]any{"property": "Labels", "multi_select": map[string]string{"contains": q.Label}})
	}
	ask := map[string]any{"page_size": 100, "filter": map[string]any{"and": filter}}
	var out []Issue
	for len(out) <= q.Limit {
		var page struct {
			Results []notionPage `json:"results"`
			More    bool         `json:"has_more"`
			Next    string       `json:"next_cursor"`
		}
		if err := n.http.send(ctx, http.MethodPost, n.base+"/data_sources/"+url.PathEscape(n.source)+"/query", "application/json", true, ask, &page); err != nil {
			return nil, false, err
		}
		for _, p := range page.Results {
			out = append(out, n.issue(p, s))
		}
		if !page.More || page.Next == "" {
			break
		}
		ask["start_cursor"] = page.Next
	}
	return firstOf(out, q.Limit)
}

func (n *notion) Get(ctx context.Context, key string) (Issue, error) {
	s, err := n.learn(ctx)
	if err != nil {
		return Issue{}, err
	}
	var p notionPage
	err = n.http.do(ctx, http.MethodGet, n.base+"/pages/"+url.PathEscape(key), nil, &p)
	return n.issue(p, s), err
}

// written splits a text as Notion wants it: 2000 characters are its limit.
func written(text string) []any {
	out := []any{}
	for runes := []rune(text); len(runes) > 0; {
		k := min(len(runes), 1900)
		out = append(out, map[string]any{"type": "text", "text": map[string]string{"content": string(runes[:k])}})
		runes = runes[k:]
	}
	return out
}

func (n *notion) Create(ctx context.Context, title, text string) (Issue, error) {
	s, err := n.learn(ctx)
	if err != nil {
		return Issue{}, err
	}
	props := map[string]any{s.title: map[string]any{"title": written(title)}}
	ask := map[string]any{"parent": map[string]string{"type": "data_source_id", "data_source_id": n.source}, "properties": props}
	if s.text {
		props["Description"] = map[string]any{"rich_text": written(text)}
	} else if text != "" {
		ask["children"] = []any{map[string]any{"object": "block", "type": "paragraph", "paragraph": map[string]any{"rich_text": written(text)}}}
	}
	var p notionPage
	if err := n.http.do(ctx, http.MethodPost, n.base+"/pages", ask, &p); err != nil {
		return Issue{}, err
	}
	if p.ID == "" {
		return Issue{}, errors.New("Notion did not say which page it made")
	}
	return n.issue(p, s), nil
}

func (n *notion) Close(ctx context.Context, key string) error {
	s, err := n.learn(ctx)
	if err != nil {
		return err
	}
	return n.http.do(ctx, http.MethodPatch, n.base+"/pages/"+url.PathEscape(key),
		map[string]any{"properties": map[string]any{s.status: map[string]any{"status": map[string]string{"name": s.done[0]}}}}, nil)
}

var notionID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (n *notion) Key(link string) (string, bool) {
	id, ok := after(link, notionSite)
	return id, ok && notionID.MatchString(id)
}
