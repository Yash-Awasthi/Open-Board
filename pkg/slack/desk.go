package slack

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Yash-Awasthi/open-board/pkg/ws"
)

const (
	// preview is what notifications show, so it never holds the command.
	preview = "A command is waiting for your decision"
	// maxCommand keeps a command within one text block of a message. A longer one
	// could not be shown whole.
	maxCommand = 2500
	// offline is how long clicks may fail to arrive before a waiting prompt goes
	// back to its app.
	offline = 10 * time.Second
)

// Answers.
const (
	Allow = "allow"
	Deny  = "deny"
)

// Request is a command that an app wants to run.
type Request struct {
	App     string `json:"app"`
	Folder  string `json:"cwd"`
	Command string `json:"command"`
}

type card struct {
	ts     string
	answer chan string
}

// Desk holds the open questions. They live in memory: when the broker stops, the
// connections of the waiting hooks end, and the apps ask by themselves.
type Desk struct {
	path string
	c    *client
	logf func(string, ...any)
	now  func() time.Time // guarded by mu

	mu      sync.Mutex
	team    string
	channel string
	app     string    // the app whose socket is open, or "" when none is
	down    time.Time // since when none is
	open    map[string]*card
}

// NewDesk reads the configuration at path. It gives nil when there is none.
func NewDesk(path string, logf func(string, ...any)) (*Desk, error) {
	cfg, err := Load(path)
	if cfg == nil || err != nil {
		return nil, err
	}
	return &Desk{path: path, c: newClient(cfg), logf: logf, now: time.Now, open: map[string]*card{}}, nil
}

// Run keeps the socket open until ctx ends.
func (d *Desk) Run(ctx context.Context) {
	for pause := time.Second; ctx.Err() == nil; pause = min(2*pause, time.Minute) {
		started := time.Now()
		err := d.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			pause = time.Second
		}
		d.logf("slack: connecting again in %s: %v", pause, err)
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

func (d *Desk) session(ctx context.Context) error {
	team, channel, err := d.c.open(ctx)
	if err != nil {
		return err
	}
	conn, app, err := d.c.listen(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	d.mu.Lock()
	d.team, d.channel, d.app = team, channel, app
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.app, d.down = "", time.Now()
		d.mu.Unlock()
		conn.Close()
	}()
	d.logf("slack: ready")
	go func() {
		tick := time.NewTicker(silence / 3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				_ = conn.Ping()
			}
		}
	}()
	return d.read(ctx, conn)
}

func (d *Desk) read(ctx context.Context, conn *ws.Conn) error {
	for {
		data, err := conn.Read()
		if err != nil {
			return errors.New("the socket closed")
		}
		var envelope struct {
			Type    string          `json:"type"`
			ID      string          `json:"envelope_id"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(data, &envelope) != nil {
			continue
		}
		if envelope.Type == "disconnect" {
			return errors.New("slack asked for a new connection")
		}
		if envelope.ID != "" {
			ack, _ := json.Marshal(map[string]string{"envelope_id": envelope.ID})
			if err := conn.Send(ack); err != nil {
				return errors.New("the socket closed")
			}
		}
		if envelope.Type == "interactive" {
			d.click(ctx, envelope.Payload)
		}
	}
}

const (
	pressAllow = "ob_allow"
	pressDeny  = "ob_deny"
	pressApp   = "ob_app"
)

// click settles a question if the right person pressed a button of the very
// message that asked it.
func (d *Desk) click(ctx context.Context, payload json.RawMessage) {
	var p struct {
		Type      string              `json:"type"`
		App       string              `json:"api_app_id"`
		Team      struct{ ID string } `json:"team"`
		User      struct{ ID string } `json:"user"`
		Container struct {
			Channel string `json:"channel_id"`
			TS      string `json:"message_ts"`
		} `json:"container"`
		Actions []struct {
			ID    string `json:"action_id"`
			Value string `json:"value"`
		} `json:"actions"`
	}
	if json.Unmarshal(payload, &p) != nil || p.Type != "block_actions" || len(p.Actions) != 1 {
		return
	}
	answer, known := map[string]string{pressAllow: Allow, pressDeny: Deny, pressApp: ""}[p.Actions[0].ID]
	d.mu.Lock()
	ours := known && p.App == d.app && p.Team.ID == d.team && p.User.ID == d.c.cfg.User && p.Container.Channel == d.channel
	c := d.open[p.Actions[0].Value]
	if ours && c != nil && c.ts == p.Container.TS && d.current() {
		delete(d.open, p.Actions[0].Value) // the first click counts
		c.answer <- answer
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()
	if ours && c == nil {
		// Left over from a broker that has since stopped.
		go d.close(context.WithoutCancel(ctx), p.Container.TS, nil, "This no longer waits. Answer in the app.")
	}
}

// current reports whether the file still says what this desk was started with.
// Taking a folder off the list has to work at once.
func (d *Desk) current() bool {
	now, err := Load(d.path)
	return err == nil && now != nil && reflect.DeepEqual(now, d.c.cfg)
}

// Ask shows a command to the user and waits for the answer: Allow, Deny, or ""
// when the app has to ask by itself. ctx ends when the app no longer waits.
func (d *Desk) Ask(ctx context.Context, r Request) string {
	if !showable(r.Command) || !visible(r.Folder) || !d.current() {
		return ""
	}
	project := d.c.cfg.project(r.Folder)
	d.mu.Lock()
	ready, channel := d.app != "", d.channel
	d.mu.Unlock()
	if project == "" || !ready {
		return ""
	}
	hold := time.Duration(d.c.cfg.HoldSeconds) * time.Second
	if hold == 0 {
		hold = 2 * time.Minute
	}
	ends := d.clock().Add(hold)
	ref := rand.Text()
	about := []any{
		map[string]any{"type": "header", "text": plain(r.App + " asks to run a command")},
		section(r.Command),
		section("In " + r.Folder),
	}
	c := &card{answer: make(chan string, 1)}
	posting, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	d.mu.Lock() // a click must find the message it belongs to
	d.open[ref] = c
	d.mu.Unlock()
	ts, err := d.c.post(posting, channel, append(about[:len(about):len(about)], buttons(ref, ends)...))
	if err != nil {
		d.take(ref)
		d.logf("slack: not asked: %v", err)
		return ""
	}
	d.mu.Lock()
	c.ts = ts
	d.mu.Unlock()

	answer, outcome := d.await(ctx, c, ends)
	if late := d.take(ref); !late && outcome != "" && answer == "" {
		// A click came in at the last moment, and nobody waits for it any more.
		outcome = "Too late. " + outcome
	}
	switch {
	case answer == Allow:
		outcome = "Allowed once"
	case answer == Deny:
		outcome = "Denied"
	case outcome == "":
		outcome = "Answer in " + r.App
	}
	d.logf("slack: %s: %s", filepath.Base(project), outcome)
	go d.close(context.WithoutCancel(ctx), ts, about, outcome)
	return answer
}

// await returns the answer, or why there is none.
func (d *Desk) await(ctx context.Context, c *card, ends time.Time) (answer, outcome string) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case answer = <-c.answer:
			if ctx.Err() != nil {
				return "", "The app no longer waits"
			}
			return answer, ""
		case <-ctx.Done():
			return "", "Settled in the app"
		case <-tick.C:
			d.mu.Lock()
			lost := d.app == "" && time.Since(d.down) > offline
			d.mu.Unlock()
			switch {
			case d.clock().After(ends):
				return "", "Expired. Answer in the app"
			case lost:
				return "", "Slack was not reachable. Answer in the app"
			case !d.current():
				return "", "The settings changed. Answer in the app"
			}
		}
	}
}

func (d *Desk) clock() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.now()
}

// take removes a question and reports whether it was still open.
func (d *Desk) take(ref string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.open[ref]
	delete(d.open, ref)
	return ok
}

// close replaces the buttons of a message by what became of it.
func (d *Desk) close(ctx context.Context, ts string, about []any, outcome string) {
	d.mu.Lock()
	channel := d.channel
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for pause := time.Second; ; pause *= 2 {
		err := d.c.update(ctx, channel, ts, append(about[:len(about):len(about)], section(outcome)))
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			d.logf("slack: a message kept its buttons, which do nothing now: %v", err)
			return
		case <-time.After(pause):
		}
	}
}

func plain(text string) map[string]any {
	return map[string]any{"type": "plain_text", "text": text, "emoji": false}
}

func section(text string) map[string]any {
	return map[string]any{"type": "section", "text": plain(text)}
}

func buttons(ref string, ends time.Time) []any {
	button := func(label, id, style string) map[string]any {
		b := map[string]any{"type": "button", "text": plain(label), "action_id": id, "value": ref}
		if style != "" {
			b["style"] = style
		}
		return b
	}
	return []any{
		section(fmt.Sprintf("For this one command, until %s", ends.Local().Format("15:04:05"))),
		map[string]any{"type": "actions", "elements": []any{
			button("Allow once", pressAllow, "primary"), button("Deny", pressDeny, "danger"), button("Answer in app", pressApp, ""),
		}},
	}
}

// showable accepts what the message can show exactly as it will run.
func showable(command string) bool {
	return command != "" && len(command) <= maxCommand && visible(command)
}

func visible(text string) bool {
	if !utf8.ValidString(text) || len(text) > maxCommand {
		return false
	}
	for _, r := range text {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError) {
			return false
		}
	}
	return true
}
