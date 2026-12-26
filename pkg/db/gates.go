package db

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// A gate stands among the ids a task depends on, for something that happens off
// the board: pr:owner/repo#12 is merged, run:owner/repo/123 of GitHub Actions
// has passed, or a time such as until:2027-01-02T15:04:05Z has come.
const (
	gatePR    = "pr:"
	gateRun   = "run:"
	gateUntil = "until:"
)

// IsGate tells a gate from a task id.
func IsGate(id string) bool {
	return strings.HasPrefix(id, gatePR) || strings.HasPrefix(id, gateRun) || strings.HasPrefix(id, gateUntil)
}

var (
	prForm  = regexp.MustCompile(`^pr:(?:([\w.-]+/[\w.-]+)?#)?(\d+)$`)
	runForm = regexp.MustCompile(`^run:(?:([\w.-]+/[\w.-]+)/)?(\d+)$`)
)

// ParseGate completes a gate as somebody typed it: project stands in for a
// repository left out, and +6h counts from now.
func ParseGate(id, project string, now time.Time) (string, error) {
	if at, ok := strings.CutPrefix(id, gateUntil); ok {
		if d, err := time.ParseDuration(strings.TrimPrefix(at, "+")); err == nil && d > 0 {
			return gateUntil + now.Add(d).UTC().Format(time.RFC3339), nil
		}
		for _, layout := range []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02"} {
			if t, err := time.ParseInLocation(layout, at, time.Local); err == nil {
				return gateUntil + t.UTC().Format(time.RFC3339), nil
			}
		}
		return "", fmt.Errorf("%q is no time; use until:+6h or until:2027-01-31T09:00", id)
	}
	kind, sep, m := gatePR, "#", prForm.FindStringSubmatch(id)
	if m == nil {
		kind, sep, m = gateRun, "/", runForm.FindStringSubmatch(id)
	}
	if m == nil {
		return "", fmt.Errorf("%q is not pr:owner/repo#12 or run:owner/repo/123", id)
	}
	repo := m[1]
	if repo == "" {
		repo = project
	}
	if strings.Count(repo, "/") != 1 {
		return "", fmt.Errorf("%q needs its repository, as in %sowner/repo%s%s", id, kind, sep, m[2])
	}
	return kind + repo + sep + m[2], nil
}

// OnGitHub takes a complete pr: or run: gate apart.
func OnGitHub(id string) (kind, repo, number string, ok bool) {
	if m := prForm.FindStringSubmatch(id); m != nil {
		return "pr", m[1], m[2], true
	}
	if m := runForm.FindStringSubmatch(id); m != nil {
		return "run", m[1], m[2], true
	}
	return "", "", "", false
}

func gateMet(q interface {
	QueryRow(string, ...any) *sql.Row
}, id string) (met bool, err error) {
	if at, ok := strings.CutPrefix(id, gateUntil); ok {
		t, err := time.Parse(time.RFC3339, at)
		return err == nil && !t.After(time.Now()), nil
	}
	err = q.QueryRow(`SELECT met FROM gates WHERE id = ?`, id).Scan(&met)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return met, err
}

// SetGate notes how a gate stands, and reports whether that is news.
func (d *DB) SetGate(id string, met bool, note string) (news bool, err error) {
	res, err := d.conn.Exec(`INSERT INTO gates (id, met, note) VALUES (?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET met = excluded.met, note = excluded.note WHERE met <> excluded.met OR note <> excluded.note`, id, met, note)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
