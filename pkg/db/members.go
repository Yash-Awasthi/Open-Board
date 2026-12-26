package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	// RoleLead may change the other members, the goals, and tasks of others.
	RoleLead = "lead"
	// RoleHelper marks a cheap agent for routine work, and RoleWeb a website,
	// which can search but sees no files. Work and messages can go to either as
	// a group.
	RoleHelper = "helper"
	RoleWeb    = "web"
)

// IsGroup reports a role that work can be meant for.
func IsGroup(name string) bool { return name == RoleHelper || name == RoleWeb }

var (
	ErrNoMember   = errors.New("nobody on the board has that name")
	ErrNameTaken  = errors.New("that name is taken")
	ErrBadInvite  = errors.New("that join code is unknown, used or expired")
	ErrStillThere = errors.New("that member is running")
)

// Standing is what became of a name.
type Standing struct {
	Name    string `json:"name"`
	Retired bool   `json:"retired,omitempty"`
	// Replaced means that another session has taken the name from the process asked about.
	Replaced bool `json:"replaced,omitempty"`
}

// Standing follows a name that was changed. pid is the process that goes by it,
// or 0 where that is not known.
func (d *DB) Standing(name string, pid int) (Standing, error) {
	s := Standing{Name: name}
	err := d.conn.QueryRow(`SELECT name FROM aliases WHERE old = ?`, name).Scan(&s.Name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return s, err
	}
	err = d.conn.QueryRow(`SELECT retired, ousted <> 0 AND ousted = ? FROM agents WHERE name = ?`, pid, s.Name).Scan(&s.Retired, &s.Replaced)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return s, err
}

// Aliases maps former names to the present ones.
func (d *DB) Aliases() (map[string]string, error) {
	rows, err := d.conn.Query(`SELECT old, name FROM aliases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var old, name string
		if err := rows.Scan(&old, &name); err != nil {
			return nil, err
		}
		out[old] = name
	}
	return out, rows.Err()
}

func exists(tx *sql.Tx, query string, args ...any) (found bool, err error) {
	err = tx.QueryRow(`SELECT EXISTS (`+query+`)`, args...).Scan(&found)
	return found, err
}

func execAll(tx *sql.Tx, args []any, statements ...string) error {
	for _, q := range statements {
		if _, err := tx.Exec(q, args...); err != nil {
			return err
		}
	}
	return nil
}

// holdings are what an agent has in hand, as opposed to what it wrote and read.
var holdings = []string{
	`UPDATE tasks SET owner = ?2 WHERE owner = ?1 AND ` + heldTask,
	`UPDATE file_locks SET owner_agent = ?2 WHERE owner_agent = ?1`,
}

// Rename gives a member another name. Its messages, unread mail, tasks and locks
// follow, and the old name leads to the new one.
func (d *DB) Rename(old, name string) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if found, err := exists(tx, `SELECT 1 FROM agents WHERE name = ?`, old); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("%w: %s", ErrNoMember, old)
	}
	// A name that leads to somebody else is in use too.
	taken, err := exists(tx, `SELECT 1 FROM agents WHERE name = ?1 UNION SELECT 1 FROM aliases WHERE old = ?1 AND name <> ?2`, name, old)
	if err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("%w: %s", ErrNameTaken, name)
	}
	// Mail for a name that somebody used before is not for its new bearer, but its
	// place in a room must not get in the way.
	if err := execAll(tx, []any{old, name},
		`DELETE FROM agent_cursors WHERE agent_name = ?2 AND ?1 <> ?2`,
		`DELETE FROM goals WHERE agent = ?2 AND ?1 <> ?2`,
		`UPDATE agents SET name = ?2 WHERE name = ?1`,
		`UPDATE agent_cursors SET agent_name = ?2 WHERE agent_name = ?1`,
		`UPDATE goals SET agent = ?2 WHERE agent = ?1`,
		`UPDATE events SET actor_id = ?2 WHERE actor_id = ?1`,
		`UPDATE events SET mentions = replace(mentions, ',@' || lower(?1) || ',', ',@' || ?2 || ',') WHERE instr(mentions, ',@' || lower(?1) || ',') > 0`,
		`UPDATE tasks SET owner = ?2 WHERE owner = ?1`,
		`UPDATE tasks SET assignee = ?2 WHERE assignee = ?1`,
		`UPDATE tasks SET offered = ?2 WHERE offered = ?1`,
		`UPDATE tasks SET author = ?2 WHERE author = ?1`,
		`DELETE FROM aliases WHERE old = ?2 AND ?1 <> ?2`,
		`UPDATE aliases SET name = ?2 WHERE name = ?1`,
		`INSERT INTO aliases (old, name) VALUES (?1, ?2)`,
		`UPDATE file_locks SET owner_agent = ?2 WHERE owner_agent = ?1`); err != nil {
		return err
	}
	return tx.Commit()
}

// Retire takes a member off the board. Its tasks go back to the queue and its
// locks are freed. The name stays taken.
func (d *DB) Retire(name string) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE agents SET retired = 1, role = '' WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s", ErrNoMember, name)
	}
	if err := execAll(tx, []any{name, nowMS()},
		`UPDATE tasks SET state = 'queued', owner = NULL, lease_until = NULL, lost = 0, version = version + 1, updated_at = ?2,
			assignee = offered, offered = '' WHERE owner = ?1 AND `+heldTask,
		`UPDATE tasks SET assignee = '' WHERE assignee = ?1 AND ?2 AND NOT `+closedTask,
		`UPDATE tasks SET offered = '', version = version + 1 WHERE offered = ?1 AND ?2`,
		`DELETE FROM file_locks WHERE owner_agent = ?1 AND ?2`,
		`DELETE FROM goals WHERE agent = ?1 AND ?2`); err != nil {
		return err
	}
	return tx.Commit()
}

// Restore brings a retired member back.
func (d *DB) Restore(name string) error { return d.member(name, `retired = 0`) }

// SetRole makes a member a lead, or with "" an ordinary member again.
func (d *DB) SetRole(name, role string) error { return d.member(name, `role = ?`, role) }

func (d *DB) member(name, set string, args ...any) error {
	res, err := d.conn.Exec(`UPDATE agents SET `+set+` WHERE name = ?`, append(args, name)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s", ErrNoMember, name)
	}
	return nil
}

// Leads names the leads.
func (d *DB) Leads() (names []string, err error) {
	rows, err := d.conn.Query(`SELECT name FROM agents WHERE role = 'lead' AND NOT retired ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// Invite is a place on the board kept for whoever has its code.
type Invite struct {
	Name string `json:"name"`
	Role string `json:"role,omitempty"`
	Room string `json:"room,omitempty"`
	Note string `json:"note,omitempty"`
	By   string `json:"by,omitempty"`
}

// AddInvite stores an invitation under a digest of its code. An earlier one for
// the same name ends.
func (d *DB) AddInvite(code string, i Invite, expires time.Time) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM invites WHERE name = ? OR expires < ?`, i.Name, nowMS()); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO invites (code, name, role, room, note, by, expires) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		code, i.Name, i.Role, i.Room, i.Note, i.By, expires.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// Join uses up a code and moves the session now called from to the name it is
// for. What from holds goes along; its messages stay, since other sessions of the
// app may have gone by that name before. Whoever had the name loses it.
func (d *DB) Join(code, from string, session Agent) (*Invite, error) {
	tx, err := d.conn.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var i Invite
	err = tx.QueryRow(`DELETE FROM invites WHERE code = ? AND expires >= ? RETURNING name, role, room, note, by`, code, nowMS()).
		Scan(&i.Name, &i.Role, &i.Room, &i.Note, &i.By)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBadInvite
	}
	if err != nil {
		return nil, err
	}
	if from != i.Name {
		if err := execAll(tx, []any{from, i.Name}, append(holdings, `DELETE FROM agents WHERE name = ?1 AND ?1 <> ?2`)...); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`
		INSERT INTO agents (name, capabilities, pid, state, last_seen, session, host_pid, folder, role)
		VALUES (?1, ?2, ?3, 'idle', ?4, ?5, ?6, ?7, ?8)
		ON CONFLICT(name) DO UPDATE SET ousted = CASE WHEN agents.pid = excluded.pid THEN 0 ELSE agents.pid END,
			pid = excluded.pid, last_seen = excluded.last_seen, session = excluded.session, host_pid = excluded.host_pid,
			folder = excluded.folder, retired = 0, role = CASE WHEN excluded.role <> '' THEN excluded.role ELSE agents.role END`,
		i.Name, session.Capabilities, session.PID, nowMS(), session.Session, session.HostPID, session.Folder, i.Role); err != nil {
		return nil, err
	}
	return &i, tx.Commit()
}

// Goal is an outcome that outlasts a task: a room's, or one member's in it.
type Goal struct {
	Thread string `json:"thread"`
	Agent  string `json:"agent,omitempty"`
	Text   string `json:"text"`
	Met    bool   `json:"met,omitempty"`
	Author string `json:"author"`
}

// SetGoal sets a goal in place of the earlier one.
func (d *DB) SetGoal(g Goal) error {
	_, err := d.conn.Exec(`INSERT INTO goals (thread, agent, text, author) VALUES (?, ?, ?, ?)
		ON CONFLICT(thread, agent) DO UPDATE SET text = excluded.text, author = excluded.author, met = 0`, g.Thread, g.Agent, g.Text, g.Author)
	return err
}

// EndGoal marks a goal as met, or drops it, and reports whether there was one.
func (d *DB) EndGoal(thread, agent string, met bool) (bool, error) {
	q := `DELETE FROM goals WHERE thread = ? AND agent = ?`
	if met {
		q = `UPDATE goals SET met = 1 WHERE thread = ? AND agent = ?`
	}
	res, err := d.conn.Exec(q, thread, agent)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Goals lists all goals, each room's own before those of its members.
func (d *DB) Goals() ([]Goal, error) {
	rows, err := d.conn.Query(`SELECT thread, agent, text, met, author FROM goals ORDER BY thread, agent`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Goal
	for rows.Next() {
		var g Goal
		if err := rows.Scan(&g.Thread, &g.Agent, &g.Text, &g.Met, &g.Author); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
