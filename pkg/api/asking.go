package api

import (
	"strings"
	"sync"
	"time"
)

// askingFor is how long a question to the user is believed to be open. A user
// who dismisses it causes no event.
const askingFor = time.Hour

// asking remembers which agents have stopped to ask their user something: until
// it is answered they read nothing.
type asking struct {
	mu    sync.Mutex
	since map[string]time.Time // by channel/agent
}

func (a *asking) set(key string, on bool, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !on {
		delete(a.since, key)
		return
	}
	if a.since == nil {
		a.since = map[string]time.Time{}
	}
	a.since[key] = now
}

func (a *asking) is(key string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.since[key]
	return ok && now.Sub(at) < askingFor
}

// askingAmong lists the mentioned agents that are asking their user something.
func (s *Server) askingAmong(channel string, mentions []string) (names []string) {
	for _, m := range mentions {
		if name := strings.ToLower(strings.TrimPrefix(m, "@")); s.asking.is(channel+"/"+name, time.Now()) {
			names = append(names, name)
		}
	}
	return names
}
