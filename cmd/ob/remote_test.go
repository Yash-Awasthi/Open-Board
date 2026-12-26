package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yash-Awasthi/open-board/pkg/api"
	"github.com/Yash-Awasthi/open-board/pkg/mcp"
)

// Websites reach the public handler, so it must not read files off this machine.
func TestOnlyLocalClientsCanReadFiles(t *testing.T) {
	store, err := api.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	broker := httptest.NewServer(api.NewServer(store, "default").Handler(nil))
	defer func() { broker.Close(); store.Close() }()
	file := filepath.Join(t.TempDir(), "keys.txt")
	if err := os.WriteFile(file, []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"path": file})

	for name, h := range map[string]*mcp.HTTPHandler{
		"public": publicMCP(broker.URL, "default", "tok", false, false),
		"local":  {BaseURL: broker.URL, Channel: "default", Token: "tok"},
	} {
		ts := httptest.NewServer(h)
		ask := func(method, params string) string {
			resp, err := http.Post(ts.URL+"/mcp/tok/web", "application/json",
				strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out json.RawMessage
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
			return string(out)
		}
		listed := strings.Contains(ask("tools/list", `{}`), "board_slice")
		read := strings.Contains(ask("tools/call", `{"name":"board_slice","arguments":`+string(args)+`}`), "private")
		if local := name == "local"; listed != local || read != local {
			t.Errorf("%s: listed %v, read %v", name, listed, read)
		}
		if got := ask("tools/call", `{"name":"chat_send","arguments":{"message":"hi"}}`); !strings.Contains(got, "sent #") {
			t.Errorf("%s: chat should still work: %s", name, got)
		}
		ts.Close()
	}
}
