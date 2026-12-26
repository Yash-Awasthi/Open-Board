package locks_test

import (
	"testing"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/locks"
)

func TestHeldErrorSaysForHowLong(t *testing.T) {
	for ago, want := range map[time.Duration]string{
		10 * time.Second:                "path is locked by a",
		12*time.Minute + 5*time.Second:  "path is locked by a, for 12m",
		125*time.Minute + 5*time.Second: "path is locked by a, for 2h5m",
	} {
		e := locks.HeldError{Holder: &db.FileLock{OwnerAgent: "a", AcquiredAt: time.Now().Add(-ago)}}
		if got := e.Error(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
