package api

import (
	"strings"
	"sync"
	"time"
)

// Limit is how much of a usage limit an app has spent. Past it the app stops
// answering without a word, so others should know before they rely on it.
type Limit struct {
	Name   string    `json:"name"` // such as 5-hour
	Used   int       `json:"used"` // percent
	Resets time.Time `json:"resets"`
}

// limits remembers what the hooks last reported. It lives in memory.
type limits struct {
	mu sync.Mutex
	by map[string]Limit // by channel/agent
}

func (l *limits) set(key string, limit Limit) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.by == nil {
		l.by = map[string]Limit{}
	}
	l.by[key] = limit
}

func (l *limits) of(key string, now time.Time) *Limit {
	l.mu.Lock()
	defer l.mu.Unlock()
	limit, ok := l.by[key]
	if !ok || !limit.Resets.After(now) {
		return nil
	}
	return &limit
}

func (l *limits) among(channel string, mentions []string, now time.Time) map[string]Limit {
	out := map[string]Limit{}
	for _, m := range mentions {
		name := strings.ToLower(strings.TrimPrefix(m, "@"))
		if limit := l.of(channel+"/"+name, now); limit != nil {
			out[name] = *limit
		}
	}
	return out
}
