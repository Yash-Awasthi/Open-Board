// Package station shares the machine's cores among builds and test suites that
// several sessions start at once. Nothing is stored: a turn lasts as long as the
// connection that asked for it.
package station

import (
	"errors"
	"runtime"
	"slices"
	"sync"
	"time"
)

const (
	maxRuns = 64
	// minFree is the percentage of memory below which no further run starts.
	minFree = 10
	// memoryPatience is how long low memory holds up a run while no other is
	// running. What else uses the memory is not ours to wait for.
	memoryPatience = time.Minute
)

// ErrTooMany refuses a run when the queue is full.
var ErrTooMany = errors.New("too many runs are waiting")

// Station hands out cores, first come first served. A large request at the head
// holds up the smaller ones behind it, or it might never get its turn.
type Station struct {
	budget int
	free   func() (percent int, ok bool)

	mu      sync.Mutex
	running []*Run
	waiting []*Run
	starved time.Time // since when memory alone has held up the head
}

// Run is one command that has its cores or waits for them.
type Run struct {
	Label  string
	Folder string
	Cores  int

	since   time.Time
	granted bool
	changed chan struct{}
}

// Changed gets a signal when the run may have moved up or got its cores.
func (r *Run) Changed() <-chan struct{} { return r.changed }

// New makes a station for a machine with cores cores, and leaves some of them to
// everything else. free tells how much memory is available.
func New(cores int, free func() (int, bool)) *Station {
	return &Station{budget: max(1, cores-max(2, cores/4)), free: free}
}

// Local is the station of this machine.
func Local() *Station { return New(runtime.NumCPU(), freeMemory) }

// Ask queues a run. Without a number of cores it gets half of what there is.
// started means that it already runs, under a broker that has since stopped.
func (s *Station) Ask(label, folder string, cores int, started bool) (*Run, error) {
	if cores <= 0 {
		cores = (s.budget + 1) / 2
	}
	r := &Run{Label: label, Folder: folder, Cores: min(cores, s.budget), since: time.Now(), changed: make(chan struct{}, 1)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waiting) >= maxRuns {
		return nil, ErrTooMany
	}
	if started {
		r.granted = true
		s.running = append(s.running, r)
		return r, nil
	}
	s.waiting = append(s.waiting, r)
	s.admit()
	return r, nil
}

// Leave ends a run or its wait.
func (s *Station) Leave(r *Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	is := func(o *Run) bool { return o == r }
	s.running, s.waiting = slices.DeleteFunc(s.running, is), slices.DeleteFunc(s.waiting, is)
	s.admit()
}

// Place tells how a run stands. Asking also looks again whether memory has come
// free, which nothing announces.
type Place struct {
	Granted int    `json:"granted,omitempty"` // cores, once it may start
	Place   int    `json:"place,omitempty"`   // in the queue, from 1
	Cores   int    `json:"cores,omitempty"`
	Used    int    `json:"used,omitempty"`
	Budget  int    `json:"budget,omitempty"`
	Why     string `json:"why,omitempty"` // cores or memory
}

func (s *Station) Place(r *Run) Place {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admit()
	if r.granted {
		return Place{Granted: r.Cores}
	}
	p := Place{Place: slices.Index(s.waiting, r) + 1, Cores: r.Cores, Used: s.used(), Budget: s.budget, Why: "cores"}
	if s.fits(s.waiting[0]) {
		p.Why = "memory"
	}
	return p
}

// Listed is a run as shown to others.
type Listed struct {
	Label   string `json:"label"`
	Folder  string `json:"folder,omitempty"`
	Cores   int    `json:"cores"`
	Waiting bool   `json:"waiting,omitempty"`
	Seconds int    `json:"seconds"`
}

// List shows the runs in progress and then the queue.
func (s *Station) List() []Listed {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Listed
	for _, r := range slices.Concat(s.running, s.waiting) {
		out = append(out, Listed{r.Label, r.Folder, r.Cores, !r.granted, int(time.Since(r.since).Seconds())})
	}
	return out
}

func (s *Station) used() (n int) {
	for _, r := range s.running {
		n += r.Cores
	}
	return n
}

func (s *Station) fits(r *Run) bool { return s.used()+r.Cores <= s.budget }

// admit starts the runs at the head of the queue that fit, and signals the rest.
func (s *Station) admit() {
	before := len(s.waiting)
	for len(s.waiting) > 0 && s.fits(s.waiting[0]) && s.memoryAllows() {
		r := s.waiting[0]
		s.waiting = s.waiting[1:]
		r.granted, r.since = true, time.Now()
		s.running = append(s.running, r)
		signal(r)
	}
	if len(s.waiting) != before {
		for _, r := range s.waiting {
			signal(r)
		}
	}
}

func signal(r *Run) {
	select {
	case r.changed <- struct{}{}:
	default: // one is pending and will find the latest state
	}
}

func (s *Station) memoryAllows() bool {
	percent, ok := s.free()
	if !ok || percent >= minFree {
		s.starved = time.Time{}
		return true
	}
	if len(s.running) > 0 {
		s.starved = time.Time{}
		return false
	}
	if s.starved.IsZero() {
		s.starved = time.Now()
	}
	if time.Since(s.starved) < memoryPatience {
		return false
	}
	s.starved = time.Time{}
	return true
}
