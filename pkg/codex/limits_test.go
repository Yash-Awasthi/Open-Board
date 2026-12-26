package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNearLimit(t *testing.T) {
	now := time.Now()
	line := func(five, week float64, resets time.Time) string {
		return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":%v,"window_minutes":300,"resets_at":%d},"secondary":{"used_percent":%v,"window_minutes":10080,"resets_at":%d}}}}`+"\n",
			five, resets.Unix(), week, resets.Unix())
	}
	later := now.Add(time.Hour)
	for name, tc := range map[string]struct {
		text string
		want string
		used int
	}{
		"latest counts": {line(99, 10, later) + line(12, 40, later), "", 0},
		"five hours":    {line(12, 40, later) + line(91.6, 85, later) + `{"payload":{"type":"other"}}`, "5-hour", 91},
		"weekly":        {line(12, 96, later), "weekly", 96},
		"already reset": {line(95, 95, now.Add(-time.Minute)), "", 0},
		"long file":     {strings.Repeat("x", 300<<10) + "\n" + line(85, 0, later), "5-hour", 85},
		"nothing noted": {`{"payload":{"type":"token_count","rate_limits":null}}`, "", 0},
	} {
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
			t.Fatal(err)
		}
		got := NearLimit(path, now)
		if (got == nil) != (tc.want == "") || got != nil && (got.Name != tc.want || got.Used != tc.used) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if NearLimit(filepath.Join(t.TempDir(), "missing"), now) != nil {
		t.Error("a missing transcript has no limits")
	}
}
