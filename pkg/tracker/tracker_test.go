package tracker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

type call struct{ method, path, body, auth string }

// server answers each request with what reply returns for it, and keeps the
// requests.
func server(t *testing.T, header string, reply func(c call) (int, string)) (*httptest.Server, *[]call) {
	t.Helper()
	retryPause = time.Millisecond
	calls := &[]call{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c := call{r.Method, r.URL.RequestURI(), string(body), r.Header.Get(header)}
		*calls = append(*calls, c)
		code, text := reply(c)
		w.WriteHeader(code)
		_, _ = io.WriteString(w, text)
	}))
	t.Cleanup(ts.Close)
	return ts, calls
}

func wrote(calls []call, method, body string) bool {
	return slices.ContainsFunc(calls, func(c call) bool { return c.method == method && strings.Contains(c.body, body) })
}

// exercise takes one tracker through everything. Each has an open issue and a
// closed one.
func exercise(t *testing.T, tr Tracker, open, closed Issue) {
	t.Helper()
	ctx := context.Background()
	list, more, err := tr.Open(ctx, Query{Limit: 5, Label: "bug"})
	if err != nil || more || len(list) != 1 {
		t.Fatalf("open: %+v %v %v", list, more, err)
	}
	same := func(got, want Issue) {
		t.Helper()
		p, q := -1, -1
		if got.Priority != nil {
			p = *got.Priority
		}
		if want.Priority != nil {
			q = *want.Priority
		}
		got.Priority, want.Priority = nil, nil
		if got != want || p != q {
			t.Errorf("got %+v (%d), want %+v (%d)", got, p, want, q)
		}
	}
	same(list[0], open)
	if key, ok := tr.Key(open.Link); !ok || key != open.Key {
		t.Errorf("key of %s: %q %v", open.Link, key, ok)
	}
	for _, link := range []string{"", "https://example.com/x/1", strings.Replace(open.Link, "://", "://evil.", 1)} {
		if key, ok := tr.Key(link); ok {
			t.Errorf("%q passes as %q", link, key)
		}
	}
	got, err := tr.Get(ctx, closed.Key)
	if err != nil {
		t.Fatal(err)
	}
	same(got, closed)
	made, err := tr.Create(ctx, "new one", "line\n<b>")
	if err != nil || made.Link == "" {
		t.Fatalf("create: %+v %v", made, err)
	}
	if _, ok := tr.Key(made.Link); !ok {
		t.Errorf("the link of a new issue is not recognised: %s", made.Link)
	}
	if err := tr.Close(ctx, open.Key); err != nil {
		t.Errorf("close: %v", err)
	}
}

func TestGitHub(t *testing.T) {
	old := runGH
	defer func() { runGH = old }()
	var ran []string
	runGH = func(_ context.Context, stdin string, args ...string) ([]byte, error) {
		ran = append(ran, strings.Join(args, " ")+" < "+stdin)
		issue := `{"number":%d,"title":"t","body":"b","url":"https://github.com/Own/repo/issues/%d","state":"%s","labels":[{"name":"P1"}]}`
		switch args[1] {
		case "list":
			return fmt.Appendf(nil, "["+issue+"]", 1, 1, "OPEN"), nil
		case "view":
			return fmt.Appendf(nil, issue, 2, 2, "CLOSED"), nil
		case "create":
			return []byte("https://github.com/Own/repo/issues/3\n"), nil
		}
		return nil, nil
	}
	tr, err := Open("github", "", "own/repo")
	if err != nil {
		t.Fatal(err)
	}
	link := "https://github.com/Own/repo/issues/"
	exercise(t, tr, Issue{Key: "1", Link: link + "1", Title: "t", Text: "b", Priority: level(1)}, Issue{Key: "2", Link: link + "2", Title: "t", Text: "b", Priority: level(1), Closed: true})
	if !slices.Contains(ran, "issue close 1 --repo own/repo < ") || !slices.Contains(ran, "issue create --repo own/repo --title=new one --body-file - < line\n<b>") {
		t.Errorf("ran %q", ran)
	}
}

func TestGitLab(t *testing.T) {
	ts, calls := server(t, "PRIVATE-TOKEN", func(c call) (int, string) {
		switch {
		case c.method == "POST":
			return 201, `{"iid":3,"title":"new one","state":"opened"}`
		case strings.HasSuffix(c.path, "/issues/2"):
			return 200, `{"iid":2,"title":"t","description":"b","state":"closed"}`
		case c.method == "PUT":
			return 200, `{}`
		}
		return 200, `[{"iid":1,"title":"t","description":"b","state":"opened","labels":["priority::high"]}]`
	})
	t.Setenv("GITLAB_URL", ts.URL+"/")
	t.Setenv("GITLAB_TOKEN", "secret")
	tr, err := Open("gitlab", "group/sub/proj", "")
	if err != nil {
		t.Fatal(err)
	}
	link := ts.URL + "/group/sub/proj/-/issues/"
	exercise(t, tr, Issue{Key: "1", Link: link + "1", Title: "t", Text: "b", Priority: level(1)}, Issue{Key: "2", Link: link + "2", Title: "t", Text: "b", Closed: true})
	if c := (*calls)[0]; c.auth != "secret" || !strings.HasPrefix(c.path, "/api/v4/projects/group%2Fsub%2Fproj/issues?") || !strings.Contains(c.path, "labels=bug") {
		t.Errorf("first request %+v", c)
	}
	if !wrote(*calls, "PUT", `"state_event":"close"`) {
		t.Errorf("not closed: %+v", *calls)
	}
	if _, err := Open("gitlab", "123", ""); err == nil {
		t.Error("the links of a project known by number cannot be built")
	}
}

func TestJira(t *testing.T) {
	const issue = `{"key":"%s","fields":{"summary":"t","description":"b","priority":{"name":"Highest"},"status":{"statusCategory":{"key":"%s"}}}}`
	for _, cloud := range []bool{true, false} {
		ts, calls := server(t, "Authorization", func(c call) (int, string) {
			switch {
			case strings.HasPrefix(c.path, "/rest/api/2/search/jql"):
				if !cloud {
					return 404, ""
				}
				return 200, `{"issues":[` + fmt.Sprintf(issue, "AB-1", "new") + `]}`
			case strings.HasPrefix(c.path, "/rest/api/2/search?"):
				return 200, `{"total":1,"issues":[` + fmt.Sprintf(issue, "AB-1", "new") + `]}`
			case strings.HasSuffix(c.path, "/transitions") && c.method == "GET":
				return 200, `{"transitions":[{"id":"5","to":{"statusCategory":{"key":"indeterminate"}}},{"id":"7","to":{"statusCategory":{"key":"done"}}}]}`
			case strings.HasSuffix(c.path, "/transitions"):
				return 204, ""
			case c.method == "POST":
				return 201, `{"id":"1","key":"AB-3"}`
			case strings.Contains(c.path, "/issue/AB-2"):
				return 200, fmt.Sprintf(issue, "AB-2", "done")
			}
			return 500, "unexpected"
		})
		t.Setenv("JIRA_URL", ts.URL)
		t.Setenv("JIRA_API_TOKEN", "secret")
		t.Setenv("JIRA_EMAIL", map[bool]string{true: "me@example.com"}[cloud])
		tr, err := Open("jira", "AB", "")
		if err != nil {
			t.Fatal(err)
		}
		link := ts.URL + "/browse/AB-"
		exercise(t, tr, Issue{Key: "AB-1", Link: link + "1", Title: "t", Text: "b", Priority: level(0)}, Issue{Key: "AB-2", Link: link + "2", Title: "t", Text: "b", Priority: level(0), Closed: true})
		if auth := (*calls)[0].auth; strings.HasPrefix(auth, "Basic ") != cloud {
			t.Errorf("cloud %v: %s", cloud, auth)
		}
		if !wrote(*calls, "POST", `"id":"7"`) {
			t.Errorf("not closed: %+v", *calls)
		}
		if _, ok := tr.Key(ts.URL + "/browse/ABC-1"); ok {
			t.Error("an issue of another project")
		}
	}
	if got := quoteJQL(`a" OR "b\`); got != `"a\" OR \"b\\"` {
		t.Errorf("quoted %s", got)
	}
}

func TestLinear(t *testing.T) {
	const issue = `{"identifier":"ENG-%d","title":"t","description":"b","url":"https://linear.app/acme/issue/ENG-%d/%s","priority":2,"state":{"type":"%s"}}`
	ts, calls := server(t, "Authorization", func(c call) (int, string) {
		switch {
		case strings.Contains(c.body, "issueCreate"):
			return 200, `{"data":{"issueCreate":{"success":true,"issue":` + fmt.Sprintf(issue, 3, 3, "new-one", "backlog") + `}}}`
		case strings.Contains(c.body, "issueUpdate"):
			return 200, `{"data":{"issueUpdate":{"success":true}}}`
		case strings.Contains(c.body, "teams("):
			return 200, `{"data":{"teams":{"nodes":[{"id":"team-id","states":{"nodes":[{"id":"late","type":"completed","position":9},{"id":"done","type":"completed","position":3},{"id":"x","type":"started","position":1}]}}]}}}`
		case strings.Contains(c.body, "issue(id"):
			return 200, `{"data":{"issue":` + fmt.Sprintf(issue, 2, 2, "t", "canceled") + `}}`
		}
		return 200, `{"data":{"issues":{"nodes":[` + fmt.Sprintf(issue, 1, 1, "t", "started") + `],"pageInfo":{"hasNextPage":false}}}}`
	})
	tr := &linear{base: ts.URL, team: "ENG", http: newClient("Authorization", "key")}
	link := "https://linear.app/acme/issue/ENG-"
	exercise(t, tr, Issue{Key: "ENG-1", Link: link + "1", Title: "t", Text: "b", Priority: level(1)}, Issue{Key: "ENG-2", Link: link + "2", Title: "t", Text: "b", Priority: level(1), Closed: true})
	if !wrote(*calls, "POST", `"state":"done"`) || !wrote(*calls, "POST", `"teamId":"team-id"`) {
		t.Errorf("requests: %+v", *calls)
	}

	broken, _ := server(t, "", func(call) (int, string) { return 200, `{"errors":[{"message":"no such field"}]}` })
	tr.base = broken.URL
	if _, _, err := tr.Open(context.Background(), Query{Limit: 1}); err == nil || !strings.Contains(err.Error(), "no such field") {
		t.Errorf("errors in the answer: %v", err)
	}
}

func TestAzure(t *testing.T) {
	const item = `{"id":%d,"fields":{"System.Title":"t","System.Description":"<div>a &lt;b&gt;</div><div>c</div>","System.State":"%s","System.WorkItemType":"Bug","Microsoft.VSTS.Common.Priority":1}}`
	ts, calls := server(t, "Authorization", func(c call) (int, string) {
		switch {
		case strings.Contains(c.path, "/wiql"):
			return 200, `{"workItems":[{"id":1}]}`
		case strings.Contains(c.path, "/workitemtypes/Bug/states"):
			return 200, `{"value":[{"name":"New","category":"Proposed"},{"name":"Shipped","category":"Completed"}]}`
		case c.method == "POST":
			return 200, `{"id":3,"fields":{"System.Title":"new one"}}`
		case strings.Contains(c.path, "workitems?"):
			return 200, `{"value":[` + fmt.Sprintf(item, 1, "New") + `]}`
		case strings.Contains(c.path, "/workitems/2"):
			return 200, fmt.Sprintf(item, 2, "Shipped")
		}
		return 200, fmt.Sprintf(item, 1, "New")
	})
	tr := &azure{base: ts.URL + "/org", project: "My Project", http: newClient("Authorization", basic("", "pat"))}
	link := ts.URL + "/org/My%20Project/_workitems/edit/"
	exercise(t, tr, Issue{Key: "1", Link: link + "1", Title: "t", Text: "a <b>\nc", Priority: level(0)}, Issue{Key: "2", Link: link + "2", Title: "t", Text: "a <b>\nc", Priority: level(0), Closed: true})
	if !wrote(*calls, "PATCH", `"value":"Shipped"`) || !wrote(*calls, "POST", `line\u003cbr\u003e\u0026lt;b\u0026gt;`) {
		t.Errorf("requests: %+v", *calls)
	}
}

func TestNotion(t *testing.T) {
	const page = `{"id":"%s","properties":{"Task":{"title":[{"plain_text":"t"}]},"Description":{"rich_text":[{"plain_text":"b"}]},"State":{"status":{"name":"%s"}},"Priority":{"select":{"name":"Low"}}}}`
	id := func(n int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", n) }
	ts, calls := server(t, "Notion-Version", func(c call) (int, string) {
		switch {
		case strings.HasSuffix(c.path, "/query"):
			return 200, `{"results":[` + fmt.Sprintf(page, id(1), "Doing") + `],"has_more":false}`
		case strings.Contains(c.path, "/data_sources/"):
			return 200, `{"properties":{"Task":{"type":"title"},"Description":{"type":"rich_text"},"State":{"type":"status","status":{
				"options":[{"id":"a","name":"Doing"},{"id":"b","name":"Shipped"}],"groups":[{"name":"In progress","option_ids":["a"]},{"name":"Complete","option_ids":["b"]}]}}}}`
		case c.method == "POST":
			return 200, fmt.Sprintf(page, id(3), "Doing")
		}
		return 200, fmt.Sprintf(page, id(2), "Shipped")
	})
	c := newClient("Authorization", "Bearer x")
	c.header.Set("Notion-Version", "v")
	tr := &notion{base: ts.URL, source: "src", http: c}
	key := func(n int) string { return strings.ReplaceAll(id(n), "-", "") }
	exercise(t, tr, Issue{Key: key(1), Link: notionSite + key(1), Title: "t", Text: "b", Priority: level(3)}, Issue{Key: key(2), Link: notionSite + key(2), Title: "t", Text: "b", Priority: level(3), Closed: true})
	if !wrote(*calls, "PATCH", `"name":"Shipped"`) || !wrote(*calls, "POST", `"does_not_equal":"Shipped"`) || (*calls)[0].auth != "v" {
		t.Errorf("requests: %+v", *calls)
	}
	if parts := written(strings.Repeat("é", 4000)); len(parts) != 3 {
		t.Errorf("a long text goes in %d parts", len(parts))
	}
}

func TestOnlyReadsAreRepeated(t *testing.T) {
	ts, calls := server(t, "", func(call) (int, string) { return 503, "later" })
	c := newClient("Authorization", "secret-token")
	for method, want := range map[string]int{"GET": tries, "POST": 1} {
		*calls = nil
		err := c.do(context.Background(), method, ts.URL, nil, nil)
		if err == nil || len(*calls) != want || strings.Contains(err.Error(), "secret-token") {
			t.Errorf("%s: %d requests, %v", method, len(*calls), err)
		}
	}
	busy := 0
	ts, _ = server(t, "", func(call) (int, string) {
		if busy++; busy == 1 {
			return 429, ""
		}
		return 200, `{}`
	})
	if err := c.do(context.Background(), "POST", ts.URL, nil, nil); err != nil || busy != 2 {
		t.Errorf("too many requests: %v after %d", err, busy)
	}
}

func TestTokensStayWithTheirServer(t *testing.T) {
	other, calls := server(t, "PRIVATE-TOKEN", func(call) (int, string) { return 200, `{}` })
	ts := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer ts.Close()
	if err := newClient("PRIVATE-TOKEN", "x").do(context.Background(), "GET", ts.URL, nil, nil); err == nil || len(*calls) != 0 {
		t.Errorf("followed to another host: %v %+v", err, *calls)
	}
	t.Setenv("JIRA_API_TOKEN", "x")
	for base, ok := range map[string]bool{"http://jira.example.com": false, "https://jira.example.com": true, "http://127.0.0.1:8080": true, "jira": false} {
		t.Setenv("JIRA_URL", base)
		if _, err := Open("jira", "AB", ""); (err == nil) != ok {
			t.Errorf("%s: %v", base, err)
		}
	}
}

func TestOpenSaysWhatIsMissing(t *testing.T) {
	for _, name := range []string{"LINEAR_API_KEY", "LINEAR_TEAM"} {
		t.Setenv(name, "")
	}
	if _, err := Open("linear", "", ""); err == nil || !strings.Contains(err.Error(), "LINEAR_TEAM") || !strings.Contains(err.Error(), "LINEAR_API_KEY") {
		t.Errorf("%v", err)
	}
	for _, name := range []string{"trello", "github"} {
		if _, err := Open(name, "", "no-repo"); err == nil {
			t.Errorf("%s opened", name)
		}
	}
}
