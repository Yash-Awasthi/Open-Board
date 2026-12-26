// Package api serves the board protocol over local HTTP and SSE, and hosts
// the embedded inspector.
package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/db"
)

var channelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidChannel reports whether a channel name is safe to use as a directory.
func ValidChannel(name string) bool {
	return channelPattern.MatchString(name) && !strings.Contains(name, "..")
}

// Store keeps one SQLite database per channel, opened on demand.
type Store struct {
	dir string
	// Logf, when set, is told about damaged boards and failed backups.
	Logf func(format string, args ...any)

	mu  sync.Mutex
	dbs map[string]*db.DB
}

// NewStore mounts a board directory.
func NewStore(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("create board directory: %w", err)
	}
	return &Store{dir: abs, dbs: map[string]*db.DB{}}, nil
}

// Dir returns the absolute board directory.
func (s *Store) Dir() string { return s.dir }

// Get returns a channel's database, opening it if needed.
func (s *Store) Get(channel string) (*db.DB, error) {
	if channel == "" {
		channel = "default"
	}
	if !ValidChannel(channel) {
		return nil, fmt.Errorf("invalid channel %q: use letters, digits, dot, dash or underscore", channel)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.dbs[channel]; ok {
		return d, nil
	}
	d, rebuilt, err := db.OpenRecover(s.dir, channel)
	if err != nil {
		return nil, err
	}
	if rebuilt != nil {
		s.logf("channel %s: %s; damaged file kept at %s", channel, rebuilt, rebuilt.Damaged)
		if _, err := d.AppendEvent(channel, db.HomeThread, "open-board", "note", rebuilt.String(), nil, ""); err != nil {
			s.logf("channel %s: %v", channel, err)
		}
	}
	s.dbs[channel] = d
	return d, nil
}

func (s *Store) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// Backup checks every open board and copies those that changed. One damaged while
// in use is closed, and rebuilt when it is opened again.
func (s *Store) Backup() {
	s.mu.Lock()
	open := maps.Clone(s.dbs)
	s.mu.Unlock()
	for channel, d := range open {
		err := d.Check()
		if errors.Is(err, db.ErrDamaged) {
			s.logf("channel %s: %v", channel, err)
			s.mu.Lock()
			delete(s.dbs, channel)
			s.mu.Unlock()
			_ = d.Close()
			_, err = s.Get(channel)
		} else if err == nil {
			err = d.Backup()
		}
		if err != nil {
			s.logf("channel %s: backup: %v", channel, err)
		}
	}
}

// RunBackups backs up a minute after the start, since a broker may not live for
// an hour, and then hourly.
func (s *Store) RunBackups(ctx context.Context) {
	for wait := time.Minute; ; wait = time.Hour {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			s.Backup()
		}
	}
}

// Branch copies a channel into a new one.
func (s *Store) Branch(parent, name string) (*db.DB, error) {
	if !ValidChannel(name) {
		return nil, badRequest("a branch name holds letters, digits, dot, dash or underscore")
	}
	from, err := s.Get(parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.dir, name)
	if _, err := os.Stat(dir); err == nil {
		return nil, badRequest("%s already exists", name)
	}
	// It becomes a channel only once it is complete.
	tmp := filepath.Join(s.dir, ".branch-"+name)
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "board.sqlite")
	if err := from.SnapshotTo(file); err != nil {
		return nil, err
	}
	d, err := db.OpenFile(file)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(d.StartBranch(parent, name), d.Close()); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return nil, err
	}
	d, err = db.Open(s.dir, name)
	if err == nil {
		s.dbs[name] = d
	}
	return d, err
}

// Drop deletes a channel for good.
func (s *Store) Drop(name string) error {
	if !ValidChannel(name) {
		return badRequest("invalid channel %q", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.dbs[name]; ok {
		delete(s.dbs, name)
		if err := d.Close(); err != nil {
			return err
		}
	}
	return os.RemoveAll(filepath.Join(s.dir, name))
}

// Channels lists channels on disk plus any opened in memory, sorted.
func (s *Store) Channels() []string {
	seen := map[string]bool{}
	entries, err := os.ReadDir(s.dir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() && ValidChannel(e.Name()) {
				seen[e.Name()] = true
			}
		}
	}
	s.mu.Lock()
	for name := range s.dbs {
		seen[name] = true
	}
	s.mu.Unlock()

	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Close closes every open channel.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for name, d := range s.dbs {
		if err := d.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(s.dbs, name)
	}
	return firstErr
}
