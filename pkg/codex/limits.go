package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

// nearLimit is the percentage from which a limit is worth a warning.
const nearLimit = 80

// Limit is a usage limit of the account and how much of it is spent.
type Limit struct {
	Name   string    `json:"name"`
	Used   int       `json:"used"`
	Resets time.Time `json:"resets"`
}

// NearLimit reads the end of a session's transcript, where Codex notes its limits
// after each answer, and returns the one that is nearest to being used up, if any
// is near.
func NearLimit(transcript string, now time.Time) *Limit {
	f, err := os.Open(transcript)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil {
		_, _ = f.Seek(max(0, info.Size()-128<<10), io.SeekStart)
	}
	tail, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil
	}
	type window struct {
		Used    float64 `json:"used_percent"`
		Minutes int     `json:"window_minutes"`
		Resets  int64   `json:"resets_at"`
	}
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		var entry struct {
			Payload struct {
				Type   string `json:"type"`
				Limits *struct {
					Primary, Secondary *window
				} `json:"rate_limits"`
			} `json:"payload"`
		}
		if !bytes.Contains(lines[i], []byte(`"rate_limits"`)) || json.Unmarshal(lines[i], &entry) != nil ||
			entry.Payload.Type != "token_count" || entry.Payload.Limits == nil {
			continue
		}
		var near *Limit
		for _, w := range []*window{entry.Payload.Limits.Primary, entry.Payload.Limits.Secondary} {
			if w == nil || w.Used < nearLimit || w.Resets <= now.Unix() || near != nil && int(w.Used) <= near.Used {
				continue
			}
			near = &Limit{Name: windowName(w.Minutes), Used: int(w.Used), Resets: time.Unix(w.Resets, 0)}
		}
		return near
	}
	return nil
}

func windowName(minutes int) string {
	switch {
	case minutes == 7*24*60:
		return "weekly"
	case minutes%(24*60) == 0 && minutes > 0:
		return fmt.Sprintf("%d-day", minutes/(24*60))
	case minutes%60 == 0 && minutes > 0:
		return fmt.Sprintf("%d-hour", minutes/60)
	}
	return "usage"
}
