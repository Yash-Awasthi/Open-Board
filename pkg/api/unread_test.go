package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type unreadReply struct {
	Threads []struct {
		Thread string
		Unread int
	}
	Replaced bool
}

func unreadBoard(t *testing.T) (post func(actor, thread, text string), unread func(query string) unreadReply) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(NewServer(store, "default").Handler(nil))
	t.Cleanup(func() { ts.Close(); store.Close() })
	defer func(d time.Duration) { t.Cleanup(func() { wakeSettle = d }) }(wakeSettle)
	wakeSettle = 50 * time.Millisecond

	post = func(actor, thread, text string) {
		body, _ := json.Marshal(map[string]string{"actor": actor, "thread": thread, "content": text})
		resp, err := http.Post(ts.URL+"/api/post", "application/json", strings.NewReader(string(body)))
		if err != nil || resp.StatusCode != http.StatusCreated {
			t.Errorf("post: %v %v", resp, err)
			return
		}
		resp.Body.Close()
	}
	unread = func(query string) (out unreadReply) {
		resp, err := http.Get(ts.URL + "/api/" + query)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Error(err)
		}
		return out
	}
	return post, unread
}

func TestUnreadCountsEveryThread(t *testing.T) {
	post, unread := unreadBoard(t)
	post("bob", "s1", "@amy one")
	post("bob", "chat", "@amy two")
	post("bob", "chat", "@all three")
	post("bob", "old", "@all from before amy")
	post("amy", "chat", "@amy note to self")

	got := unread("unread?agent=amy").Threads
	if len(got) != 2 || got[0].Thread != "chat" || got[0].Unread != 2 || got[1].Thread != "s1" || got[1].Unread != 1 {
		t.Fatalf("got %+v", got)
	}
	unread("inbox?agent=amy&thread=chat")
	if got := unread("unread?agent=amy").Threads; len(got) != 1 || got[0].Thread != "s1" {
		t.Fatalf("after reading chat: %+v", got)
	}
}

func TestUnreadOnceReportsOnlyNews(t *testing.T) {
	post, unread := unreadBoard(t)
	post("bob", "chat", "@amy one")
	for i, want := range []int{1, 0} {
		if got := unread("unread?agent=amy&once=1").Threads; len(got) != want {
			t.Fatalf("call %d: %+v", i, got)
		}
	}
	post("bob", "chat", "@amy two")
	if got := unread("unread?agent=amy&once=1").Threads; len(got) != 1 || got[0].Unread != 2 {
		t.Fatalf("new mail should be reported: %+v", got)
	}
}

func TestListenerWakesOnceForDirectMail(t *testing.T) {
	post, unread := unreadBoard(t)
	post("bob", "chat", "@all standup")
	got := make(chan unreadReply, 1)
	go func() { got <- unread("unread?agent=amy&wait=20") }()
	select {
	case r := <-got:
		t.Fatalf("a broadcast woke the listener: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	post("bob", "chat", "@amy hi")
	select {
	case r := <-got:
		if len(r.Threads) != 1 || r.Threads[0].Unread != 1 {
			t.Fatalf("got %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("direct mail did not wake the listener")
	}
	if r := unread("unread?agent=amy&wait=1"); len(r.Threads) != 0 || r.Replaced {
		t.Fatalf("the same mail woke it twice: %+v", r)
	}
}

func TestMailReadDuringTheSettleTimeDoesNotWake(t *testing.T) {
	post, unread := unreadBoard(t)
	wakeSettle = 400 * time.Millisecond
	got := make(chan unreadReply, 1)
	go func() { got <- unread("unread?agent=amy&wait=2") }()
	time.Sleep(100 * time.Millisecond)
	post("bob", "chat", "@amy hi")
	unread("inbox?agent=amy&thread=chat")
	if r := <-got; len(r.Threads) != 0 {
		t.Fatalf("woke for mail that was read: %+v", r)
	}
}

func TestANewListenerReplacesTheOld(t *testing.T) {
	_, unread := unreadBoard(t)
	first := make(chan unreadReply, 1)
	go func() { first <- unread("unread?agent=amy&wait=20") }()
	time.Sleep(200 * time.Millisecond)
	if r := unread("unread?agent=amy&wait=1"); r.Replaced {
		t.Fatal("the newer listener was replaced")
	}
	select {
	case r := <-first:
		if !r.Replaced {
			t.Fatalf("got %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the older listener kept waiting")
	}
}

func TestWakesAreLimitedPerHour(t *testing.T) {
	var n notices
	now := time.Now()
	for id := int64(1); id <= maxWakes; id++ {
		if !n.wake("amy", id, now) {
			t.Fatalf("wake %d refused", id)
		}
	}
	if n.wake("amy", maxWakes+1, now) {
		t.Fatal("no limit")
	}
	if !n.wake("bob", 1, now) || !n.wake("amy", maxWakes+1, now.Add(61*time.Minute)) {
		t.Fatal("the limit should be per agent and per hour")
	}
	if !n.tell("amy", 1, now) || n.tell("amy", 1, now.Add(time.Minute)) || !n.tell("amy", 1, now.Add(noticeRepeat)) {
		t.Fatal("a notice should repeat only after noticeRepeat")
	}
	ctx, done := n.listen(context.Background(), "amy")
	done()
	if ctx.Err() == nil || len(n.listeners) != 0 {
		t.Fatal("a finished listener was kept")
	}
}
