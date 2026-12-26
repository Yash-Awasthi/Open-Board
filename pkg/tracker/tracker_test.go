package tracker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// exercise takes a tracker with an open issue and a closed one through everything.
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
	tr, err := GitHub("own/repo")
	if err != nil {
		t.Fatal(err)
	}
	link := "https://github.com/Own/repo/issues/"
	exercise(t, tr, Issue{Key: "1", Link: link + "1", Title: "t", Text: "b", Priority: level(1)}, Issue{Key: "2", Link: link + "2", Title: "t", Text: "b", Priority: level(1), Closed: true})
	if !slices.Contains(ran, "issue close 1 --repo own/repo < ") || !slices.Contains(ran, "issue create --repo own/repo --title=new one --body-file - < line\n<b>") {
		t.Errorf("ran %q", ran)
	}
}

func TestGitHubNeedsARepository(t *testing.T) {
	for _, repo := range []string{"", "shop", "a/b/c", "a/b?x"} {
		if _, err := GitHub(repo); err == nil {
			t.Errorf("%q opened", repo)
		}
	}
}
