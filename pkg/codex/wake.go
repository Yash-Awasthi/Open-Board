// Package codex starts a turn in an idle Codex session, through the app server
// that the session runs in.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"slices"
	"strings"

	"github.com/Yash-Awasthi/open-board/pkg/ws"
)

// ErrBusy means the session is at work already, so its hooks will tell it.
var ErrBusy = errors.New("the session is at work")

// Wake starts a turn with text in an idle session. address is the ws:// address
// of an app server; without one the shared server of the codex program is used.
//
// Codex lets one process write a session. One that this server does not have
// open belongs to another process, and resuming it here could take it over, so
// it is left alone.
func Wake(ctx context.Context, address, session, text string) error {
	rw, host, err := connect(ctx, address)
	if err != nil {
		return err
	}
	defer rw.Close()
	stop := context.AfterFunc(ctx, func() { rw.Close() })
	defer stop()
	conn, err := ws.Dial(rw, host, "/")
	if err != nil {
		return err
	}
	c := &client{ws: conn}
	if err := c.call("initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "open-board", "title": "Open-Board", "version": "1"},
		"capabilities": map[string]any{"experimentalApi": true},
	}, nil); err != nil {
		return err
	}
	if err := c.send(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return err
	}

	for cursor := ""; ; {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []string
			NextCursor string
		}
		if err := c.call("thread/loaded/list", params, &page); err != nil {
			return err
		}
		if slices.Contains(page.Data, session) {
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			return fmt.Errorf("session %s is not open in this app server", session)
		}
		cursor = page.NextCursor
	}
	var resumed struct {
		Thread struct{ Status struct{ Type string } }
	}
	if err := c.call("thread/resume", map[string]any{"threadId": session, "excludeTurns": true}, &resumed); err != nil {
		return err
	}
	if resumed.Thread.Status.Type == "active" {
		return ErrBusy
	}
	return c.call("turn/start", map[string]any{
		"threadId": session, "input": []any{map[string]any{"type": "text", "text": text}},
	}, nil)
}

func connect(ctx context.Context, address string) (io.ReadWriteCloser, string, error) {
	if address != "" {
		host, err := hostOf(address)
		if err != nil {
			return nil, "", err
		}
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", host)
		return conn, host, err
	}
	cmd := exec.CommandContext(ctx, "codex", "app-server", "proxy")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	return &process{ReadCloser: out, in: in, cmd: cmd}, "127.0.0.1", nil
}

// process is a program's input and output as one connection.
type process struct {
	io.ReadCloser
	in  io.WriteCloser
	cmd *exec.Cmd
}

func (p *process) Write(b []byte) (int, error) { return p.in.Write(b) }

func (p *process) Close() error {
	_ = p.in.Close()
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	return nil
}

type client struct {
	ws *ws.Conn
	id int
}

func (c *client) send(message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return c.ws.Send(data)
}

func (c *client) call(method string, params, result any) error {
	c.id++
	if err := c.send(map[string]any{"id": c.id, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		data, err := c.ws.Read()
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		var reply struct {
			ID     json.RawMessage
			Method string
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		// Notifications, and requests that the session's own app answers, pass by.
		if json.Unmarshal(data, &reply) != nil || reply.Method != "" || string(reply.ID) != fmt.Sprint(c.id) {
			continue
		}
		if reply.Error != nil {
			return fmt.Errorf("%s: %s", method, reply.Error.Message)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(reply.Result, result)
	}
}

// hostOf returns the host of a ws:// address on this machine. Anything else is
// refused: what is sent there starts work.
func hostOf(address string) (string, error) {
	host, ok := strings.CutPrefix(address, "ws://")
	host, _, _ = strings.Cut(host, "/")
	name := host
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		name = host[:i]
	}
	if !ok || name != "127.0.0.1" && name != "localhost" && name != "[::1]" {
		return "", fmt.Errorf("%q is not a ws:// address on this machine", address)
	}
	return host, nil
}
