// Package slack asks one person, in a Slack message with buttons, whether a
// command that an app wants to run may go ahead. Whatever is unclear is left to
// the app's own prompt: only a click by that person ever allows anything.
package slack

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/ws"
)

const apiBase = "https://slack.com/api/"

// Config is slack.json in the board directory. Without that file nothing is
// ever sent to Slack.
type Config struct {
	AppToken string `json:"app_token"`
	BotToken string `json:"bot_token"`
	User     string `json:"user"` // the member ID of the one who may answer
	// Projects are the folders whose commands may be shown in Slack.
	Projects []string `json:"projects"`
	// HoldSeconds is how long to wait for an answer, 10 to 300.
	HoldSeconds int `json:"hold_seconds,omitempty"`
}

var userID = regexp.MustCompile(`^[UW][A-Z0-9]{4,20}$`)

// Load reads the configuration. A missing file gives nil and no error. Errors
// never quote the content, which holds tokens.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil {
		return nil, fmt.Errorf("%s is not valid", path)
	}
	switch {
	case !strings.HasPrefix(c.AppToken, "xapp-") || !strings.HasPrefix(c.BotToken, "xoxb-"):
		return nil, fmt.Errorf("%s: app_token must start with xapp- and bot_token with xoxb-", path)
	case !userID.MatchString(c.User):
		return nil, fmt.Errorf("%s: user must be a member ID such as U0123456789", path)
	case len(c.Projects) == 0:
		return nil, fmt.Errorf("%s: name at least one folder in projects", path)
	case c.HoldSeconds != 0 && (c.HoldSeconds < 10 || c.HoldSeconds > 300):
		return nil, fmt.Errorf("%s: hold_seconds must be 10 to 300", path)
	}
	for i, p := range c.Projects {
		real, err := filepath.EvalSymlinks(p)
		if err != nil || !filepath.IsAbs(p) {
			return nil, fmt.Errorf("%s: project %q must be an existing absolute folder", path, p)
		}
		c.Projects[i] = real
	}
	return &c, nil
}

// project returns the listed folder that holds dir, or "".
func (c *Config) project(dir string) string {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	for _, p := range c.Projects {
		if rel, err := filepath.Rel(p, real); err == nil && filepath.IsLocal(rel) {
			return p
		}
	}
	return ""
}

type client struct {
	base string
	cfg  *Config
	http *http.Client
	// dial opens the connection for a wss:// address.
	dial func(ctx context.Context, host string) (net.Conn, error)
}

func newClient(cfg *Config) *client {
	return &client{base: apiBase, cfg: cfg, http: &http.Client{Timeout: 15 * time.Second},
		dial: func(ctx context.Context, host string) (net.Conn, error) {
			return (&tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}}).DialContext(ctx, "tcp", host)
		}}
}

var errorCode = regexp.MustCompile(`^[a-z_]{1,64}$`)

func (c *client) call(ctx context.Context, method, token string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+method, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("slack %s: not reachable", method)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var status struct {
		OK    bool
		Error string
	}
	if err != nil || json.Unmarshal(answer, &status) != nil {
		return fmt.Errorf("slack %s answered %s", method, resp.Status)
	}
	if !status.OK {
		if !errorCode.MatchString(status.Error) {
			status.Error = "request refused"
		}
		return fmt.Errorf("slack %s: %s", method, status.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(answer, out)
}

// open finds the workspace of the bot and its direct message channel with the user.
func (c *client) open(ctx context.Context) (team, channel string, err error) {
	var who struct {
		Team string `json:"team_id"`
	}
	if err := c.call(ctx, "auth.test", c.cfg.BotToken, map[string]any{}, &who); err != nil {
		return "", "", err
	}
	var dm struct{ Channel struct{ ID string } }
	if err := c.call(ctx, "conversations.open", c.cfg.BotToken, map[string]any{"users": c.cfg.User}, &dm); err != nil {
		return "", "", err
	}
	if who.Team == "" || dm.Channel.ID == "" {
		return "", "", errors.New("slack gave no workspace or channel")
	}
	return who.Team, dm.Channel.ID, nil
}

func (c *client) post(ctx context.Context, channel string, blocks []any) (ts string, err error) {
	var out struct{ TS string }
	err = c.call(ctx, "chat.postMessage", c.cfg.BotToken, map[string]any{
		"channel": channel, "text": preview, "blocks": blocks, "unfurl_links": false, "unfurl_media": false}, &out)
	if err == nil && out.TS == "" {
		err = errors.New("slack chat.postMessage: no message")
	}
	return out.TS, err
}

func (c *client) update(ctx context.Context, channel, ts string, blocks []any) error {
	return c.call(ctx, "chat.update", c.cfg.BotToken, map[string]any{"channel": channel, "ts": ts, "text": preview, "blocks": blocks}, nil)
}

// silence is how long the socket may say nothing before it counts as dead.
const silence = 45 * time.Second

// patient moves the deadline on with every read.
type patient struct{ net.Conn }

func (p patient) Read(b []byte) (int, error) {
	_ = p.SetReadDeadline(time.Now().Add(silence))
	return p.Conn.Read(b)
}

// listen opens a Socket Mode connection, over which Slack reports clicks, and
// returns it with the ID of the app it is for.
func (c *client) listen(ctx context.Context) (*ws.Conn, string, error) {
	var out struct{ URL string }
	if err := c.call(ctx, "apps.connections.open", c.cfg.AppToken, map[string]any{}, &out); err != nil {
		return nil, "", err
	}
	u, err := url.Parse(out.URL)
	if err != nil || u.Scheme != "wss" {
		return nil, "", errors.New("slack gave no socket address")
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	raw, err := c.dial(ctx, host)
	if err != nil {
		return nil, "", errors.New("the slack socket is not reachable")
	}
	conn, err := ws.Dial(patient{raw}, u.Host, u.RequestURI())
	if err != nil {
		raw.Close()
		return nil, "", errors.New("the slack socket did not open")
	}
	var hello struct {
		Type       string
		Connection struct {
			App string `json:"app_id"`
		} `json:"connection_info"`
	}
	if data, err := conn.Read(); err != nil || json.Unmarshal(data, &hello) != nil || hello.Type != "hello" || hello.Connection.App == "" {
		conn.Close()
		return nil, "", errors.New("the slack socket sent no greeting")
	}
	return conn, hello.Connection.App, nil
}

// Check tries everything out and sends a test message.
func Check(ctx context.Context, cfg *Config) error { return check(ctx, newClient(cfg)) }

func check(ctx context.Context, c *client) error {
	_, channel, err := c.open(ctx)
	if err != nil {
		return err
	}
	conn, _, err := c.listen(ctx)
	if err != nil {
		return err
	}
	conn.Close()
	_, err = c.post(ctx, channel, []any{section("Open-Board can reach you here. Commands that need your approval will be shown in this chat.")})
	return err
}
