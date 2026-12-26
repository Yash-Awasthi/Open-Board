package station

import (
	"errors"
	"testing"
	"time"
)

func enough() (int, bool) { return 50, true }

func ask(t *testing.T, s *Station, label string, cores int) *Run {
	t.Helper()
	r, err := s.Ask(label, "repo", cores, false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestQueueIsFirstComeFirstServed(t *testing.T) {
	s := New(16, enough) // 12 to share
	half := ask(t, s, "half", 0)
	if got := s.Place(half); got.Granted != 6 {
		t.Fatalf("default share: %+v", got)
	}
	all, small := ask(t, s, "all", 99), ask(t, s, "small", 1)
	if got := s.Place(all); got.Place != 1 || got.Cores != 12 || got.Used != 6 || got.Why != "cores" {
		t.Fatalf("a request beyond the budget: %+v", got)
	}
	if got := s.Place(small); got.Place != 2 {
		t.Fatalf("a small run overtook the head: %+v", got)
	}
	s.Leave(half)
	select {
	case <-all.Changed():
	default:
		t.Fatal("the head was not told of its turn")
	}
	if s.Place(all).Granted != 12 || s.Place(small).Place != 1 {
		t.Fatal("the queue did not move up")
	}
	s.Leave(small)
	s.Leave(all)
	s.Leave(all)
	if list := s.List(); len(list) != 0 {
		t.Fatalf("left over: %+v", list)
	}
}

func TestLowMemoryHoldsRunsBack(t *testing.T) {
	free := 5
	s := New(8, func() (int, bool) { return free, true })
	r := ask(t, s, "build", 1)
	if got := s.Place(r); got.Granted != 0 || got.Why != "memory" {
		t.Fatalf("started without memory: %+v", got)
	}
	s.starved = time.Now().Add(-2 * memoryPatience)
	if s.Place(r).Granted != 1 {
		t.Fatal("a lone run must start in the end")
	}
	next := ask(t, s, "next", 1)
	s.starved = time.Now().Add(-2 * memoryPatience)
	if s.Place(next).Granted != 0 {
		t.Fatal("the running one will free memory, so the next waits")
	}
	free = 50
	if s.Place(next).Granted != 1 {
		t.Fatal("memory came free")
	}
}

func TestStartedRunsCountOverBudget(t *testing.T) {
	s := New(2, enough)
	ask(t, s, "one", 0)
	r, err := s.Ask("reconnected", "", 1, true)
	if err != nil || s.Place(r).Granted != 1 {
		t.Fatalf("a run in progress was made to wait: %v", err)
	}
	for range maxRuns {
		ask(t, s, "more", 1)
	}
	if _, err := s.Ask("too many", "", 1, false); !errors.Is(err, ErrTooMany) {
		t.Fatalf("queue without a bound: %v", err)
	}
}

func TestFreeMemory(t *testing.T) {
	if percent, ok := freeMemory(); ok && (percent < 0 || percent > 100) {
		t.Fatalf("%d%% of memory free", percent)
	}
}
