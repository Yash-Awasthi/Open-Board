package cloud

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Yash-Awasthi/open-board/pkg/db"
)

// Two sprints can close in the same second.
func TestSnapshotsAtOnceAreAllWhole(t *testing.T) {
	const n = 6
	bodies := make(chan []byte, n)
	r2 := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
	}))
	defer r2.Close()
	d, err := db.Open(t.TempDir(), "default")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c := Config{Endpoint: r2.URL, Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s", Prefix: "snapshots", Passphrase: "correct horse battery"}

	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if _, err := c.Snapshot(context.Background(), d, "default", false); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(bodies)
	count := 0
	for body := range bodies {
		count++
		plain, err := DecryptSnapshot(c.Passphrase, body)
		if err != nil {
			t.Fatal(err)
		}
		gz, err := gzip.NewReader(bytes.NewReader(plain))
		if err != nil {
			t.Fatalf("snapshot %d: %v", count, err)
		}
		if raw, err := io.ReadAll(gz); err != nil || !bytes.HasPrefix(raw, []byte("SQLite format 3")) {
			t.Fatalf("snapshot %d is not a whole database: %v", count, err)
		}
	}
	if count != n {
		t.Fatalf("%d uploads, want %d", count, n)
	}
}
