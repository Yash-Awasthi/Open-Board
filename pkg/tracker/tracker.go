// Package tracker reads and writes the issues of GitHub, GitLab, Jira, Linear,
// Azure DevOps and Notion.
package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Issue is one entry of a tracker.
type Issue struct {
	Key      string // what the tracker calls it, such as ENG-12
	Link     string // its address, the same however the issue is renamed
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

// Names lists the trackers.
var Names = []string{"github", "gitlab", "jira", "linear", "azure", "notion"}

// Open returns a tracker set up from the environment. project overrides the
// project named there; for GitHub fallback is used without either.
func Open(name, project, fallback string) (Tracker, error) {
	var missing []string
	need := func(key string) string {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}
	target := func(key string) string {
		if project != "" {
			return project
		}
		return need(key)
	}
	var (
		t    Tracker
		base string
	)
	switch name {
	case "github":
		if project == "" {
			project = fallback
		}
		if strings.Count(project, "/") != 1 || strings.ContainsAny(project, " ?#") {
			return nil, errors.New("name the repository with --project owner/repo")
		}
		return &github{repo: project}, nil
	case "gitlab":
		base = strings.TrimRight(envOr("GITLAB_URL", "https://gitlab.com"), "/")
		t = &gitlab{base: base, project: target("GITLAB_PROJECT"), http: newClient("PRIVATE-TOKEN", need("GITLAB_TOKEN"))}
	case "jira":
		base = strings.TrimRight(need("JIRA_URL"), "/")
		email, token := os.Getenv("JIRA_EMAIL"), need("JIRA_API_TOKEN")
		auth := "Bearer " + token // a server's own tokens
		if email != "" {
			auth = basic(email, token)
		}
		t = &jira{base: base, project: target("JIRA_PROJECT"), http: newClient("Authorization", auth)}
	case "linear":
		base = "https://api.linear.app/graphql"
		t = &linear{base: base, team: target("LINEAR_TEAM"), http: newClient("Authorization", need("LINEAR_API_KEY"))}
	case "azure":
		base = "https://dev.azure.com/" + url.PathEscape(need("AZURE_DEVOPS_ORG"))
		t = &azure{base: base, project: target("AZURE_DEVOPS_PROJECT"), http: newClient("Authorization", basic("", need("AZURE_DEVOPS_PAT")))}
	case "notion":
		base = "https://api.notion.com/v1"
		c := newClient("Authorization", "Bearer "+need("NOTION_TOKEN"))
		c.header.Set("Notion-Version", "2025-09-03")
		t = &notion{base: base, source: target("NOTION_DATA_SOURCE"), http: c}
	default:
		return nil, fmt.Errorf("unknown tracker %q; there are %s", name, strings.Join(Names, ", "))
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("set %s in the environment", strings.Join(missing, ", "))
	}
	if g, ok := t.(*gitlab); ok && !strings.Contains(g.project, "/") {
		return nil, errors.New("name the GitLab project by its path, such as group/project")
	}
	return t, safeBase(base)
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// safeBase refuses to send a token unencrypted to another machine.
func safeBase(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q is not the address of a server", base)
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme == "https" || u.Hostname() == "localhost" || ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("%s must use https, or the token could be read on the way", base)
}

func basic(user, password string) string {
	r := http.Request{Header: http.Header{}}
	r.SetBasicAuth(user, password)
	return r.Header.Get("Authorization")
}

const (
	maxAnswer = 16 << 20
	tries     = 3
)

// retryPause is how long to wait before asking again when a server does not say.
var retryPause = time.Second

var errNotFound = errors.New("not found")

type client struct {
	header http.Header
	http   *http.Client
}

func newClient(name, value string) *client {
	c := &client{header: http.Header{}, http: &http.Client{Timeout: 30 * time.Second}}
	c.header.Set(name, value)
	// Go repeats unusual headers, such as GitLab's, to wherever it is sent.
	c.http.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if r.URL.Host != via[0].URL.Host || r.URL.Scheme != via[0].URL.Scheme || len(via) > 5 {
			return fmt.Errorf("refused a redirect to %s", r.URL.Host)
		}
		return nil
	}
	return c
}

// do sends body as JSON and reads the answer into out. Only a request that
// changes nothing is repeated after a failure: the first may have arrived.
func (c *client) do(ctx context.Context, method, address string, body, out any) error {
	return c.send(ctx, method, address, "application/json", method == http.MethodGet, body, out)
}

func (c *client) send(ctx context.Context, method, address, kind string, repeat bool, body, out any) error {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return err
		}
	}
	for try := 1; ; try++ {
		r, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(data))
		if err != nil {
			return err
		}
		for name, v := range c.header {
			r.Header[name] = v
		}
		r.Header.Set("Accept", "application/json")
		if body != nil {
			r.Header.Set("Content-Type", kind)
		}
		wait := retryPause * time.Duration(try)
		resp, err := c.http.Do(r)
		if err == nil {
			err = read(resp, out)
			// Refused for being too many, a request was not carried out.
			again := resp.StatusCode == http.StatusTooManyRequests || repeat && resp.StatusCode >= 500
			if err == nil || !again {
				return err
			}
			if s, bad := strconv.Atoi(resp.Header.Get("Retry-After")); bad == nil && s > 0 {
				wait = min(time.Duration(s)*time.Second, 30*time.Second)
			}
		} else if !repeat {
			return err
		}
		if try == tries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func read(resp *http.Response, out any) error {
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	switch {
	case err != nil:
		return err
	case resp.StatusCode == http.StatusNotFound:
		return errNotFound
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusNonAuthoritativeInfo: // the last from Azure
		return fmt.Errorf("%s refused the token (%s)", resp.Request.URL.Host, resp.Status)
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("%s answered %s: %s", resp.Request.URL.Host, resp.Status, excerpt(data))
	case out == nil || len(data) == 0:
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s gave no usable answer", resp.Request.URL.Host)
	}
	return nil
}

func excerpt(data []byte) string {
	s := []rune(strings.Join(strings.Fields(string(data)), " "))
	return string(s[:min(len(s), 200)])
}

func level(n int) *int { return &n }

// after returns what follows prefix in link up to the next / ? or #.
func after(link, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(link, prefix)
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return rest, ok && rest != ""
}

func number(s string, ok bool) (string, bool) {
	_, err := strconv.Atoi(s)
	return s, ok && err == nil
}
