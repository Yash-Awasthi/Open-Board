package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPostNamesAgentsThatIgnoreTheirMail(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(NewServer(store, "default").Handler(nil))
	defer func() { ts.Close(); store.Close() }()
	send := func(path, body string) (out struct{ Quiet []string }) {
		t.Helper()
		resp, err := http.Post(ts.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	send("/api/agents", fmt.Sprintf(`{"name":"beta","pid":%d}`, os.Getpid()))
	if got := send("/api/post", `{"thread":"s","actor":"amy","content":"@beta one"}`); len(got.Quiet) != 0 {
		t.Fatalf("fresh mail is not ignored mail: %v", got.Quiet)
	}
	defer func(d time.Duration) { quietAfter = d }(quietAfter)
	quietAfter = 0
	time.Sleep(5 * time.Millisecond)
	if got := send("/api/post", `{"thread":"s","actor":"amy","content":"@beta two"}`); len(got.Quiet) != 1 || got.Quiet[0] != "beta" {
		t.Fatalf("quiet: %v", got.Quiet)
	}
	send("/api/ack", `{"agent":"beta","thread":"s","cursor":99}`)
	if d, _ := store.Get("default"); d != nil {
		if at, err := d.UnreadSince("beta"); err != nil || !at.IsZero() {
			t.Fatalf("read mail is not unread: %v %v", at, err)
		}
	}
}
