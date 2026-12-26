package agents

import (
	"os"
	"slices"
	"testing"
)

func TestAncestors(t *testing.T) {
	got := Ancestors(os.Getpid(), 6)
	if len(got) < 2 || got[0] != os.Getpid() || got[1] != os.Getppid() {
		t.Fatalf("pid %d under %d: %v", os.Getpid(), os.Getppid(), got)
	}
	if got := Ancestors(os.Getpid(), 1); !slices.Equal(got, []int{os.Getpid()}) {
		t.Errorf("limit: %v", got)
	}
	if got := Ancestors(0, 6); got != nil {
		t.Errorf("no process: %v", got)
	}
}

func TestFindSession(t *testing.T) {
	a, b := Session{"a", "s1", 7}, Session{"b", "", 7}
	c, d := Session{"c", "", 7}, Session{"d", "s4", 9}
	for _, tc := range []struct {
		list  []Session
		id    string
		hosts []int
		want  string
		app   string
	}{
		{[]Session{a, b, d}, "s4", []int{7}, "d", ""},      // the id wins over the process
		{[]Session{a, d}, "new", []int{7}, "a", ""},        // after /clear
		{[]Session{a, b}, "s2", []int{3, 7}, "b", ""},      // the other is spoken for
		{[]Session{b, c}, "s2", []int{3, 7}, "", ""},       // either could be it
		{[]Session{d}, "s2", []int{3, 7}, "", ""},          // another app
		{[]Session{{"e", "", 0}}, "", []int{0, 1}, "", ""}, // a person at the command line
		{[]Session{{"cursor", "", 5}, d}, "s2", []int{3}, "cursor", "cursor"},
		{[]Session{{"cursor", "", 5}, {"cursor-2", "", 6}}, "s2", []int{3}, "", "cursor"},
	} {
		if got := FindSession(tc.list, tc.id, tc.hosts, tc.app); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}
