package db

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseGate(t *testing.T) {
	now := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for in, want := range map[string]string{
		"pr:12":                      "pr:me/app#12",
		"pr:#12":                     "pr:me/app#12",
		"pr:you/lib.go#7":            "pr:you/lib.go#7",
		"run:99":                     "run:me/app/99",
		"run:you/lib/99":             "run:you/lib/99",
		"until:+6h":                  "until:2027-01-02T09:04:05Z",
		"until:90m":                  "until:2027-01-02T04:34:05Z",
		"until:2027-02-01T00:00:00Z": "until:2027-02-01T00:00:00Z",
		"pr:x":                       "",
		"pr:--repo#1":                "",
		"run:you/99":                 "",
		"until:soon":                 "",
		"until:-6h":                  "",
	} {
		got, err := ParseGate(in, "me/app", now)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("%s: %q, %v", in, got, err)
		}
	}
	if _, err := ParseGate("pr:1", "folder", now); err == nil || !strings.Contains(err.Error(), "needs its repository") {
		t.Errorf("without a repository on GitHub: %v", err)
	}
	if IsGate("chat.T1") || !IsGate("pr:1") {
		t.Error("IsGate")
	}
}

func TestTasksWaitAtGates(t *testing.T) {
	d := memberBoard(t)
	past, future := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for id, after := range map[string]string{"pr": "pr:me/app#1,until:" + past, "later": "until:" + future} {
		_, err := d.CreateTask(id, "default", "s", id, "", "", after)
		ok(t, err)
	}
	for _, id := range []string{"pr", "later"} {
		if _, err := d.ClaimTask(id, "amy", 60); !errors.Is(err, ErrTaskBlocked) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	list, err := d.ListTasks("", StateQueued)
	ok(t, err)
	ok(t, d.FillWaiting(list))
	for _, task := range list {
		if task.ID == "pr" && !slices.Equal(task.WaitingOn, []string{"pr:me/app#1"}) {
			t.Fatalf("waits on %v", task.WaitingOn)
		}
	}
	for i, news := range []bool{true, false} {
		if got, err := d.SetGate("pr:me/app#1", true, ""); err != nil || got != news {
			t.Fatalf("round %d: %v %v", i, got, err)
		}
	}
	_, err = d.ClaimTask("pr", "amy", 60)
	ok(t, err)
}

func TestMemories(t *testing.T) {
	d := memberBoard(t)
	ok(t, d.Remember("me/app", Memory{Key: "auth", Text: "old", Author: "amy"}))
	ok(t, d.Remember("me/app", Memory{Key: "auth", Text: strings.Repeat("ä", 700), Author: "bob"}))
	ok(t, d.Remember("me/other", Memory{Key: "auth", Text: "theirs", Author: "amy"}))
	if err := d.Remember("me/app", Memory{Key: "more", Text: strings.Repeat("x", memoryBudget-1404+1-len("more"))}); !errors.Is(err, ErrMemoryFull) {
		t.Fatalf("one byte over: %v", err)
	}
	ok(t, d.Remember("me/app", Memory{Key: "more", Text: strings.Repeat("x", memoryBudget-1404-len("more"))}))
	ok(t, d.Remember("me/app", Memory{Key: "more", Text: "replaced", Author: "amy"}))
	list, err := d.Memories("me/app")
	if err != nil || len(list) != 2 || list[0].Author != "bob" || list[1].Text != "replaced" {
		t.Fatalf("%+v %v", list, err)
	}
	for _, want := range []bool{true, false} {
		if got, err := d.Forget("me/app", "auth"); err != nil || got != want {
			t.Fatalf("forget: %v %v", got, err)
		}
	}
	if other, _ := d.Memories("me/other"); len(other) != 1 {
		t.Fatal("another project lost its notes")
	}
}
