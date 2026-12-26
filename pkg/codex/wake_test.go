package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/ws"
)

// server plays an app server with the given open sessions, and returns its
// address and the methods it was asked for.
func server(t *testing.T, status string, open ...string) (string, func() []string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	calls := make(chan []string, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var asked []string
		defer func() { calls <- asked }()
		r := bufio.NewReader(conn)
		req, err := http.ReadRequest(r)
		if err != nil {
			return
		}
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			ws.AcceptKey(req.Header.Get("Sec-WebSocket-Key")))
		frame := func(first byte, data string) {
			head := []byte{first, byte(len(data))}
			if len(data) > 125 {
				head = []byte{first, 126, byte(len(data) >> 8), byte(len(data))}
			}
			_, _ = conn.Write(append(head, data...))
		}
		for {
			data, err := readMasked(r)
			if err != nil {
				return
			}
			var m struct {
				ID     int
				Method string
				Params struct {
					Cursor, ThreadID string
					Input            []struct{ Type, Text string }
				}
			}
			if json.Unmarshal(data, &m) != nil {
				continue // the answer to a ping
			}
			asked = append(asked, strings.TrimSpace(m.Method+" "+m.Params.Cursor))
			var result string
			switch m.Method {
			case "thread/loaded/list":
				if m.Params.Cursor == "" {
					result = `{"data":["elsewhere"],"nextCursor":"p2"}`
					break
				}
				list, _ := json.Marshal(open)
				result = `{"data":` + string(list) + `,"nextCursor":null}`
			case "thread/resume":
				result = `{"thread":{"id":"s1","status":{"type":"` + status + `"},"pad":"` + strings.Repeat("x", 300) + `"}}`
			case "turn/start":
				asked = append(asked, m.Params.ThreadID+": "+m.Params.Input[0].Text)
				result = `{"turn":{"id":"t1"}}`
			case "initialized":
				continue
			default:
				result = `{}`
			}
			// Noise a real server sends: a ping, a notification, a request for approval
			// under the same id, and an answer in two parts.
			frame(0x89, "hi")
			frame(0x81, `{"method":"thread/status/changed","params":{}}`)
			frame(0x81, fmt.Sprintf(`{"id":%d,"method":"item/fileChange/requestApproval","params":{}}`, m.ID))
			reply := fmt.Sprintf(`{"id":%d,"result":%s}`, m.ID, result)
			frame(0x01, reply[:9])
			frame(0x80, reply[9:])
		}
	}()
	return "ws://" + l.Addr().String(), func() []string { return <-calls }
}

func readMasked(r *bufio.Reader) ([]byte, error) {
	var head [2]byte
	for i := range head {
		b, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		head[i] = b
	}
	size := int(head[1] & 0x7f)
	if head[1]&0x80 == 0 {
		return nil, errors.New("a client must mask")
	}
	if size == 126 {
		hi, _ := r.ReadByte()
		lo, _ := r.ReadByte()
		size = int(hi)<<8 | int(lo)
	}
	data := make([]byte, size+4)
	for i := range data {
		b, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		data[i] = b
	}
	for i := range data[4:] {
		data[4+i] ^= data[i%4]
	}
	return data[4:], nil
}

func TestWake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	long := "Unread: 1 in chat. " + strings.Repeat("y", 200)

	url, asked := server(t, "idle", "s0", "s1")
	if err := Wake(ctx, url, "s1", long); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(asked(), ", "); got != "initialize, initialized, thread/loaded/list, thread/loaded/list p2, thread/resume, turn/start, s1: "+long {
		t.Errorf("asked: %s", got)
	}

	url, asked = server(t, "active", "s1")
	if err := Wake(ctx, url, "s1", long); !errors.Is(err, ErrBusy) {
		t.Errorf("a working session: %v", err)
	}
	if got := strings.Join(asked(), ", "); strings.Contains(got, "turn/start") {
		t.Errorf("it was disturbed: %s", got)
	}

	// Another process runs it, so it must not even be resumed.
	url, asked = server(t, "idle", "s2")
	if err := Wake(ctx, url, "s1", long); err == nil {
		t.Error("a session that is not open here was woken")
	}
	if got := strings.Join(asked(), ", "); strings.Contains(got, "resume") {
		t.Errorf("it was taken over: %s", got)
	}
}

func TestOnlyThisMachine(t *testing.T) {
	for address, ok := range map[string]bool{
		"ws://127.0.0.1:4500": true, "ws://localhost:1/x": true, "ws://[::1]:4500": true,
		"ws://example.com:80": false, "wss://127.0.0.1:1": false, "http://127.0.0.1:1": false, "ws://127.0.0.1.evil.com:1": false,
	} {
		if _, err := hostOf(address); (err == nil) != ok {
			t.Errorf("%s: %v", address, err)
		}
	}
}
