package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// sharedMessages is how many of the latest messages a shared board carries.
const sharedMessages = 500

// ErrNotBranch reports a channel that was not made by branching another.
var ErrNotBranch = errors.New("this is not a branch of the channel")

const (
	branchOf    = "branch_of"
	branchSince = "branch_since"
	// parentBase is the base that a branch shares with its parent.
	parentBase = "parent"
)

// Share says what to merge with the board and how.
type Share struct {
	// Name is the other side's, such as a remote. The state both sides last had
	// in common is kept under it.
	Name string
	// Project limits it to one repository. Empty takes the whole board.
	Project string
	// Messages shares what was said too; Since leaves out what is older.
	Messages bool
	Since    int64
	Theirs   Doc
	Dry      bool
}

func queryAll[T any](tx *sql.Tx, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func export(tx *sql.Tx, s Share) (doc Doc, err error) {
	doc = Doc{Format: docFormat, Tasks: []DocTask{}}
	list, err := queryAll(tx, func(r *sql.Rows) (Task, error) { return scanTask(r) },
		`SELECT `+taskColumns+` FROM tasks WHERE ? = '' OR project = ?`, s.Project, s.Project)
	if err != nil {
		return doc, err
	}
	for _, t := range list {
		state := t.State
		if state != StateDone && state != StateFailed {
			state = StateQueued
		}
		doc.Tasks = append(doc.Tasks, DocTask{ID: t.ID, Thread: t.Thread, Title: t.Title, Contract: t.ContractInterface, Caps: t.RequiredCaps,
			Depends: t.DependsOn, State: state, Priority: t.Priority, Assignee: t.Assignee, Project: t.Project, Author: t.Author, Due: t.Due,
			Link: t.Link, Created: t.CreatedAt.UnixMilli(), Updated: t.UpdatedAt.UnixMilli()})
	}
	doc.Notes, err = queryAll(tx, func(r *sql.Rows) (n DocNote, err error) {
		return n, r.Scan(&n.Project, &n.Key, &n.Text, &n.Author)
	}, `SELECT project, key, text, author FROM memories WHERE ? = '' OR project = ?`, s.Project, s.Project)
	if err != nil {
		return doc, err
	}
	if s.Project == "" {
		doc.Goals, err = queryAll(tx, func(r *sql.Rows) (g Goal, err error) {
			return g, r.Scan(&g.Thread, &g.Agent, &g.Text, &g.Met, &g.Author)
		}, `SELECT thread, agent, text, met, author FROM goals`)
		if err != nil {
			return doc, err
		}
	}
	if s.Messages {
		limit := -1
		if s.Project != "" {
			limit = sharedMessages
		}
		// Of a project: rooms where all work is on it.
		doc.Messages, err = queryAll(tx, func(r *sql.Rows) (m DocMessage, err error) {
			return m, r.Scan(&m.Thread, &m.Actor, &m.Type, &m.Content, &m.Created)
		}, `SELECT thread, actor_id, event_type, content, created_at FROM events
			WHERE created_at >= ? AND (? = '' OR thread IN (SELECT thread FROM tasks GROUP BY thread HAVING MIN(project) = ? AND MAX(project) = ?))
			ORDER BY created_at DESC, id DESC LIMIT ?`, s.Since, s.Project, s.Project, s.Project, limit)
		slices.Reverse(doc.Messages)
	}
	doc.sort()
	return doc, err
}

// apply turns the board from before into after, and reports the tasks it closed
// under someone.
func apply(tx *sql.Tx, channel string, before, after Doc) (stopped []Held, err error) {
	old := byID(before.Tasks)
	for _, t := range after.Tasks {
		o, known := old[t.ID]
		if known && o == t {
			continue
		}
		if !known {
			if _, err := tx.Exec(`INSERT INTO tasks (id, channel, thread, title, contract_interface, required_caps, depends_on, state, created_at, updated_at, priority, assignee, project, author, due, link)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, t.ID, channel, t.Thread, t.Title, t.Contract, t.Caps, t.Depends, t.State,
				t.Created, t.Updated, t.Priority, t.Assignee, t.Project, t.Author, t.Due, t.Link); err != nil {
				return nil, err
			}
			continue
		}
		if o.State != t.State {
			now, err := scanTask(tx.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE id = ?`, t.ID))
			if err != nil {
				return nil, err
			}
			if now.Owner != nil && (now.State == StateClaimed || now.State == StateWorking) {
				stopped = append(stopped, Held{Task: now, Owner: *now.Owner})
			}
			if _, err := tx.Exec(`UPDATE tasks SET state = ?, owner = NULL, lease_until = NULL, offered = '', due_at = NULL, lost = 0 WHERE id = ?`, t.State, t.ID); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(`DELETE FROM file_locks WHERE owner_task = ?`, t.ID); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(`UPDATE tasks SET thread = ?, title = ?, contract_interface = ?, required_caps = ?, depends_on = ?, priority = ?,
			assignee = ?, project = ?, due = ?, link = ?, version = version + 1, updated_at = ? WHERE id = ?`,
			t.Thread, t.Title, t.Contract, t.Caps, t.Depends, t.Priority, t.Assignee, t.Project, t.Due, t.Link, t.Updated, t.ID); err != nil {
			return nil, err
		}
	}

	notes := map[string]DocNote{}
	for _, n := range before.Notes {
		notes[noteID(n)] = n
	}
	for _, n := range after.Notes {
		if o, ok := notes[noteID(n)]; !ok || o != n {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO memories (project, key, text, author) VALUES (?, ?, ?, ?)`, n.Project, n.Key, n.Text, n.Author); err != nil {
				return nil, err
			}
		}
		delete(notes, noteID(n))
	}
	for _, n := range notes {
		if _, err := tx.Exec(`DELETE FROM memories WHERE project = ? AND key = ?`, n.Project, n.Key); err != nil {
			return nil, err
		}
	}
	goals := map[string]Goal{}
	for _, g := range before.Goals {
		goals[goalID(g)] = g
	}
	for _, g := range after.Goals {
		if o, ok := goals[goalID(g)]; !ok || o != g {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO goals (thread, agent, text, met, author) VALUES (?, ?, ?, ?, ?)`, g.Thread, g.Agent, g.Text, g.Met, g.Author); err != nil {
				return nil, err
			}
		}
		delete(goals, goalID(g))
	}
	for _, g := range goals {
		if _, err := tx.Exec(`DELETE FROM goals WHERE thread = ? AND agent = ?`, g.Thread, g.Agent); err != nil {
			return nil, err
		}
	}
	// They keep the time they were said at but mention nobody: a name may be
	// someone else's here, and old words should wake no one.
	for _, m := range newMessages(before, after) {
		if _, err := tx.Exec(`INSERT INTO events (channel, thread, actor_id, event_type, content, created_at) SELECT ?, ?, ?, ?, ?, ?
			WHERE NOT EXISTS (SELECT 1 FROM events WHERE created_at = ? AND thread = ? AND actor_id = ? AND content = ?)`,
			channel, m.Thread, m.Actor, m.Type, m.Content, m.Created, m.Created, m.Thread, m.Actor, m.Content); err != nil {
			return nil, err
		}
	}
	return stopped, nil
}

func setBase(q interface {
	Exec(string, ...any) (sql.Result, error)
}, name string, doc Doc) error {
	doc.Messages = nil // these only ever add up
	data, err := json.Marshal(doc)
	if err == nil {
		_, err = q.Exec(`INSERT OR REPLACE INTO bases (name, at, doc) VALUES (?, ?, ?)`, name, nowMS(), string(data))
	}
	return err
}

// SetBase records the state that the board now has in common with another side.
func (d *DB) SetBase(name string, doc Doc) error { return setBase(d.conn, name, doc) }

// renameTask gives a task another id wherever the board refers to it.
func renameTask(tx *sql.Tx, from, to string) error {
	return execAll(tx, []any{to, from}, `UPDATE tasks SET id = ? WHERE id = ?`,
		`UPDATE file_locks SET owner_task = ? WHERE owner_task = ?`, `UPDATE task_log SET task_id = ? WHERE task_id = ?`)
}

// Merge brings in the other side's changes since the two last met and returns
// what the other side should now become.
func (d *DB) Merge(channel string, s Share) (Doc, *MergeReport, error) {
	fail := func(err error) (Doc, *MergeReport, error) { return Doc{}, nil, err }
	if err := s.Theirs.Check(); err != nil {
		return fail(err)
	}
	if s.Project != "" {
		s.Theirs = s.Theirs.of(s.Project)
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	// Without a wish for messages, those of others are passed on as they are.
	passed := s.Theirs.Messages
	if !s.Messages {
		s.Theirs.Messages = nil
	}
	var base Doc
	var stored string
	if err := tx.QueryRow(`SELECT doc FROM bases WHERE name = ?`, s.Name).Scan(&stored); err == nil {
		err = json.Unmarshal([]byte(stored), &base)
		if err != nil {
			return fail(err)
		}
		if s.Project != "" {
			base = base.of(s.Project)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fail(err)
	}
	ours, err := export(tx, s)
	if err != nil {
		return fail(err)
	}
	taken := map[string]bool{}
	for _, t := range s.Theirs.Tasks {
		taken[t.ID] = true
	}
	names := map[string]string{} // their ids to ours, where these differ
	everything := ours
	if s.Project != "" {
		if everything, err = export(tx, Share{}); err != nil {
			return fail(err)
		}
	}
	for _, t := range everything.Tasks {
		taken[t.ID] = true
	}
	if s.Project != "" {
		names = localNames(everything.Tasks, s.Theirs, s.Project, taken)
	}
	theirs := s.Theirs.renamed(names)
	report := &MergeReport{Renamed: clashes(ours, theirs, taken)}
	if len(report.Renamed) > 0 {
		for from, to := range report.Renamed {
			if err := renameTask(tx, from, to); err != nil {
				return fail(err)
			}
		}
		// Work on other projects may wait for them too.
		all, err := queryAll(tx, func(r *sql.Rows) (t [2]string, err error) { return t, r.Scan(&t[0], &t[1]) },
			`SELECT id, depends_on FROM tasks WHERE depends_on <> ''`)
		if err != nil {
			return fail(err)
		}
		for _, t := range all {
			if deps := renameDeps(t[1], report.Renamed); deps != t[1] {
				if _, err := tx.Exec(`UPDATE tasks SET depends_on = ? WHERE id = ?`, deps, t[0]); err != nil {
					return fail(err)
				}
			}
		}
		if ours, err = export(tx, s); err != nil {
			return fail(err)
		}
	}
	merged, conflicts := merge(base.renamed(names), ours, theirs)
	if over := len(merged.Messages) - sharedMessages; s.Project != "" && over > 0 {
		merged.Messages = merged.Messages[over:]
	}
	report.Conflicts = conflicts
	report.Received, report.Sent = Diff(ours, merged), Diff(theirs, merged)
	back := map[string]string{}
	for their, our := range names {
		back[our] = their
	}
	outgoing := merged.renamed(back)
	if !s.Messages {
		outgoing.Messages = passed
	}
	if s.Project != "" {
		outgoing = outgoing.of("")
	}
	if s.Dry {
		return outgoing, report, nil
	}
	if report.Stopped, err = apply(tx, channel, ours, merged); err != nil {
		return fail(err)
	}
	if err := setBase(tx, s.Name, s.Theirs); err != nil {
		return fail(err)
	}
	return outgoing, report, tx.Commit()
}

// StartBranch turns a fresh copy of parent's database into a branch of it.
// Nobody holds anything there.
func (d *DB) StartBranch(parent, name string) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := execAll(tx, nil, `DELETE FROM file_locks`, `DELETE FROM invites`, `DELETE FROM bases`, `DELETE FROM settings`,
		`UPDATE tasks SET state = 'queued', owner = NULL, lease_until = NULL, due_at = NULL, offered = '' WHERE state IN ('claimed', 'working')`); err != nil {
		return err
	}
	if err := execAll(tx, []any{name}, `UPDATE tasks SET channel = ?`, `UPDATE events SET channel = ?`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?), (?, ?)`, branchOf, parent, branchSince, fmt.Sprint(nowMS())); err != nil {
		return err
	}
	doc, err := export(tx, Share{})
	if err != nil {
		return err
	}
	if err := setBase(tx, parentBase, doc); err != nil {
		return err
	}
	return tx.Commit()
}

// Parent names the channel that this one is a branch of.
func (d *DB) Parent() (string, error) {
	var name string
	err := d.conn.QueryRow(`SELECT value FROM settings WHERE key = ?`, branchOf).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return name, err
}

// MergeBranch merges branch into d, its parent. The branch takes in what the
// parent has become first, so afterwards both are the same.
func (d *DB) MergeBranch(channel string, branch *DB, branchChannel string, dry bool) (*MergeReport, error) {
	parent, err := branch.Parent()
	if err != nil {
		return nil, err
	}
	if parent != channel {
		return nil, ErrNotBranch
	}
	share := Share{Name: parentBase, Messages: true, Dry: dry}
	if err := branch.conn.QueryRow(`SELECT CAST(value AS INTEGER) FROM settings WHERE key = ?`, branchSince).Scan(&share.Since); err != nil {
		return nil, err
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if share.Theirs, err = export(tx, share); err != nil {
		return nil, err
	}
	before := share.Theirs
	merged, report, err := branch.Merge(branchChannel, share)
	if err != nil || dry {
		return report, err
	}
	if report.Stopped, err = apply(tx, channel, before, merged); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return report, branch.SetBase(parentBase, merged)
}
