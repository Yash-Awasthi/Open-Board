// Package db is the board's persistence engine: one SQLite database per
// channel, in WAL mode, with an append-only event log and the task, lock,
// cursor and agent tables the broker keeps beside it.
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Task states.
const (
	StateQueued  = "queued"
	StateClaimed = "claimed"
	StateWorking = "working"
	StateDone    = "done"
	StateFailed  = "failed"
)

// Errors a caller can branch on.
var (
	ErrTaskNotFound = errors.New("task not found")
	ErrTaskTaken    = errors.New("task is held by another agent")
	ErrTaskBlocked  = errors.New("task is waiting on a dependency")
	ErrTaskNotOwned = errors.New("task is not yours")
	ErrTaskExists   = errors.New("task already exists")
	ErrTaskState    = errors.New("not possible for this task")
	ErrTaskChanged  = errors.New("the task changed since you last saw it")
	ErrPaused       = errors.New("the board is paused: no task is handed out until someone runs ob resume")
)

// Event is one immutable entry in a channel's log.
type Event struct {
	ID        int64     `json:"id"`
	Channel   string    `json:"channel"`
	Thread    string    `json:"thread"`
	ActorID   string    `json:"actor_id"`
	EventType string    `json:"event_type"`
	Content   string    `json:"content"`
	Mentions  []string  `json:"mentions,omitempty"`
	SliceRef  string    `json:"slice_ref,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Task is a unit of work with an explicit contract, held under a lease.
type Task struct {
	ID                string     `json:"id"`
	Channel           string     `json:"channel"`
	Thread            string     `json:"thread"`
	Title             string     `json:"title"`
	ContractInterface string     `json:"contract_interface"`
	RequiredCaps      string     `json:"required_caps"`
	DependsOn         string     `json:"depends_on,omitempty"`
	State             string     `json:"state"`
	Owner             *string    `json:"owner,omitempty"`
	LeaseUntil        *time.Time `json:"lease_until,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	// Priority runs from 0, the most urgent, to 3.
	Priority int `json:"priority"`
	// Assignee is the one it is meant for; claiming the next task skips it for others.
	Assignee string `json:"assignee,omitempty"`
	// Project is the repository it was added from, such as owner/repo.
	Project string `json:"project,omitempty"`
	// Offered is whom its owner wants to hand it to. It changes hands when they claim it.
	Offered string `json:"offered,omitempty"`
	// Version grows when the task changes hands, opens, closes or is redefined.
	Version int64 `json:"version"`
	// Author asked for it.
	Author string `json:"author,omitempty"`
	// Due is how many minutes the work may take once claimed, and DueAt when that ends.
	Due   int        `json:"due,omitempty"`
	DueAt *time.Time `json:"due_at,omitempty"`
	// Link is the issue in a tracker that it stands for.
	Link string `json:"link,omitempty"`
	// WaitingOn lists the unfinished tasks a queued one depends on; see FillWaiting.
	WaitingOn []string `json:"waiting_on,omitempty"`
}

// DefaultPriority is what a task gets when nobody says.
const DefaultPriority = 2

// FileLock is an exclusive claim on one path.
type FileLock struct {
	FilePath   string    `json:"file_path"`
	Key        string    `json:"key"`
	OwnerTask  string    `json:"owner_task"`
	OwnerAgent string    `json:"owner_agent"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// Agent is a registered participant.
type Agent struct {
	Name         string    `json:"name"`
	Capabilities string    `json:"capabilities"`
	PID          int       `json:"pid"`
	State        string    `json:"state"`
	LastSeen     time.Time `json:"last_seen"`
	// Session and HostPID tie the name to one client session, so a resumed
	// session keeps its name and a hook can tell who it runs for.
	Session string `json:"session,omitempty"`
	HostPID int    `json:"host_pid,omitempty"`
	// Folder is the name of the folder the session works in.
	Folder string `json:"folder,omitempty"`
	// Role is lead or empty.
	Role    string `json:"role,omitempty"`
	Retired bool   `json:"retired,omitempty"`
}

// ThreadSummary is one row of the channel's thread list.
type ThreadSummary struct {
	Thread    string    `json:"thread"`
	LastID    int64     `json:"last_id"`
	Events    int64     `json:"events"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Stats is the inspector's headline numbers.
type Stats struct {
	Events  int64          `json:"events"`
	Threads int64          `json:"threads"`
	Locks   int64          `json:"locks"`
	Agents  int64          `json:"agents"`
	Tasks   map[string]int `json:"tasks"`
}

// DB is one channel's database.
type DB struct {
	conn *sql.DB
	path string
}

// Open opens (and migrates) the database for a channel under dir.
func Open(dir, channel string) (*DB, error) {
	channelDir := filepath.Join(dir, channel)
	if err := os.MkdirAll(channelDir, 0o755); err != nil {
		return nil, fmt.Errorf("create channel directory: %w", err)
	}
	return OpenFile(filepath.Join(channelDir, "board.sqlite"))
}

// OpenFile opens (and migrates) the database at path.
func OpenFile(path string) (*DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	// Transactions here read, then write. Taking the write lock at the start
	// makes them wait their turn; upgrading later fails if anyone wrote since.
	dsn := abs + "?_txlock=immediate&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	// One writer at a time keeps SQLite's busy handling predictable.
	conn.SetMaxOpenConns(8)

	d := &DB{conn: conn, path: abs}
	if err := d.migrate(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return d, nil
}

// Path returns the database file's absolute path.
func (d *DB) Path() string { return d.path }

// Close closes the database.
func (d *DB) Close() error { return d.conn.Close() }

func nowMS() int64 { return time.Now().UnixMilli() }

func msToTime(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func (d *DB) migrate() error {
	var version int
	if err := d.conn.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}

	legacy := false
	if typ, ok := d.columnType("events", "created_at"); ok && !strings.EqualFold(typ, "INTEGER") {
		legacy = true
	}

	if legacy {
		if err := d.migrateLegacy(); err != nil {
			return err
		}
		_, err := d.conn.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
		return err
	}

	// A database already at the current version needs no DDL: reopening a
	// board must not replay every CREATE TABLE on each broker start.
	if version >= schemaVersion && d.tableExists("events") {
		return nil
	}

	// One transaction for the whole schema keeps first-start commit overhead to
	// a single WAL flush instead of one per statement.
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if version == 2 && d.tableExists("agents") {
		if _, err := tx.Exec(`
			ALTER TABLE agents ADD COLUMN session TEXT NOT NULL DEFAULT '';
			ALTER TABLE agents ADD COLUMN host_pid INTEGER NOT NULL DEFAULT 0;`); err != nil {
			return err
		}
	}
	if (version == 2 || version == 3) && d.tableExists("agents") {
		if _, err := tx.Exec(`ALTER TABLE agents ADD COLUMN folder TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if version >= 2 && version < 5 && d.tableExists("tasks") {
		if _, err := tx.Exec(`
			ALTER TABLE tasks ADD COLUMN priority INTEGER NOT NULL DEFAULT 2;
			ALTER TABLE tasks ADD COLUMN assignee TEXT NOT NULL DEFAULT '';
			ALTER TABLE tasks ADD COLUMN project TEXT NOT NULL DEFAULT '';`); err != nil {
			return err
		}
	}
	if version >= 2 && version < 6 && d.tableExists("tasks") {
		if _, err := tx.Exec(`ALTER TABLE tasks ADD COLUMN lost INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if version >= 2 && version < 7 && d.tableExists("tasks") {
		if _, err := tx.Exec(`
			ALTER TABLE tasks ADD COLUMN offered TEXT NOT NULL DEFAULT '';
			ALTER TABLE tasks ADD COLUMN version INTEGER NOT NULL DEFAULT 1;`); err != nil {
			return err
		}
	}
	if version >= 2 && version < 8 && d.tableExists("tasks") {
		if _, err := tx.Exec(`
			ALTER TABLE tasks ADD COLUMN author TEXT NOT NULL DEFAULT '';
			ALTER TABLE tasks ADD COLUMN due INTEGER NOT NULL DEFAULT 0;
			ALTER TABLE tasks ADD COLUMN due_at INTEGER;
			ALTER TABLE tasks ADD COLUMN late INTEGER NOT NULL DEFAULT 0;`); err != nil {
			return err
		}
	}
	if version >= 2 && version < 9 && d.tableExists("agents") {
		if _, err := tx.Exec(`
			ALTER TABLE agents ADD COLUMN role TEXT NOT NULL DEFAULT '';
			ALTER TABLE agents ADD COLUMN retired INTEGER NOT NULL DEFAULT 0;
			ALTER TABLE agents ADD COLUMN ousted INTEGER NOT NULL DEFAULT 0;`); err != nil {
			return err
		}
	}
	if version >= 2 && version < 11 && d.tableExists("tasks") {
		if _, err := tx.Exec(`ALTER TABLE tasks ADD COLUMN link TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(schemaV2 + indexV2); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) tableExists(table string) bool {
	var name string
	err := d.conn.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
	return err == nil
}

func (d *DB) columnType(table, column string) (string, bool) {
	rows, err := d.conn.Query(`PRAGMA table_info(` + quoteIdent(table) + `)`)
	if err != nil {
		return "", false
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notNull   int
			dflt      sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return "", false
		}
		if name == column {
			return typ, true
		}
	}
	return "", false
}

// migrateLegacy rebuilds a v1 schema (TEXT timestamps, no mentions or
// dependencies) as v2, copying every row across.
func (d *DB) migrateLegacy() error {
	var legacy []string
	for _, t := range []string{"events", "tasks", "file_locks", "agents"} {
		if d.tableExists(t) {
			legacy = append(legacy, t)
		}
	}

	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, t := range legacy {
		if _, err := tx.Exec(`ALTER TABLE ` + t + ` RENAME TO ` + t + `_legacy`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(schemaV2); err != nil {
		return err
	}

	now := nowMS()
	for _, copyStmt := range []string{
		`INSERT INTO events (id, channel, thread, actor_id, event_type, content, mentions, slice_ref, created_at)
		 SELECT id, channel, thread, actor_id, event_type, content, '', COALESCE(slice_ref, ''),
		   COALESCE(CAST(strftime('%s', created_at) AS INTEGER) * 1000, ` + fmt.Sprint(now) + `)
		 FROM events_legacy`,
		`INSERT INTO tasks (id, channel, thread, title, contract_interface, required_caps, depends_on, state, owner, lease_until, created_at, updated_at)
		 SELECT id, channel, thread, title, COALESCE(contract_interface, ''), COALESCE(required_caps, ''), '',
		   COALESCE(state, 'queued'), owner,
		   CASE WHEN lease_until IS NULL OR lease_until = '' THEN NULL
		        ELSE CAST(strftime('%s', lease_until) AS INTEGER) * 1000 END,
		   COALESCE(CAST(strftime('%s', created_at) AS INTEGER) * 1000, ` + fmt.Sprint(now) + `),
		   COALESCE(CAST(strftime('%s', created_at) AS INTEGER) * 1000, ` + fmt.Sprint(now) + `)
		 FROM tasks_legacy`,
		`INSERT INTO agents (name, capabilities, pid, state, last_seen)
		 SELECT name, COALESCE(capabilities, ''), COALESCE(pid, 0), COALESCE(state, 'idle'),
		   COALESCE(CAST(strftime('%s', last_seen) AS INTEGER) * 1000, ` + fmt.Sprint(now) + `)
		 FROM agents_legacy`,
		`INSERT INTO file_locks (lock_key, file_path, owner_task, owner_agent, acquired_at)
		 SELECT lower(file_path), file_path, COALESCE(owner_task, ''), owner_agent,
		   COALESCE(CAST(strftime('%s', acquired_at) AS INTEGER) * 1000, ` + fmt.Sprint(now) + `)
		 FROM file_locks_legacy`,
	} {
		if !contains(legacy, tableOfCopy(copyStmt)) {
			continue
		}
		if _, err := tx.Exec(copyStmt); err != nil {
			return err
		}
	}

	for _, t := range legacy {
		if _, err := tx.Exec(`DROP TABLE ` + t + `_legacy`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(indexV2); err != nil {
		return err
	}
	return tx.Commit()
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// tableOfCopy names the table a legacy copy statement reads from.
func tableOfCopy(stmt string) string {
	switch {
	case strings.Contains(stmt, "events_legacy"):
		return "events"
	case strings.Contains(stmt, "tasks_legacy"):
		return "tasks"
	case strings.Contains(stmt, "agents_legacy"):
		return "agents"
	case strings.Contains(stmt, "file_locks_legacy"):
		return "file_locks"
	}
	return ""
}

// SnapshotTo writes a consistent copy of the database to path.
func (d *DB) SnapshotTo(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_ = os.Remove(path)
	stmt := `VACUUM INTO '` + strings.ReplaceAll(path, "'", "''") + `'`
	_, err := d.conn.Exec(stmt)
	return err
}

// AppendEvent appends one event and returns it.
func (d *DB) AppendEvent(channel, thread, actorID, eventType, content string, mentions []string, sliceRef string) (*Event, error) {
	created := nowMS()
	res, err := d.conn.Exec(`
		INSERT INTO events (channel, thread, actor_id, event_type, content, mentions, slice_ref, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, channel, thread, actorID, eventType, content, encodeMentions(mentions), sliceRef, created)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &Event{
		ID:        id,
		Channel:   channel,
		Thread:    thread,
		ActorID:   actorID,
		EventType: eventType,
		Content:   content,
		Mentions:  mentions,
		SliceRef:  sliceRef,
		CreatedAt: msToTime(created),
	}, nil
}

// SentAlready finds the same words from actor since a time, unless actor has
// read something newer from someone else: then the words answer that. It returns
// nil when there is none.
func (d *DB) SentAlready(thread, actor, content string, since time.Time) (*Event, error) {
	cursor, err := d.GetCursor(actor, thread)
	if err != nil {
		return nil, err
	}
	e, err := scanEvent(d.conn.QueryRow(`
		SELECT id, channel, thread, actor_id, event_type, content, mentions, slice_ref, created_at FROM events e
		WHERE thread = ? AND actor_id = ? AND created_at >= ? AND content = ? AND NOT EXISTS (
			SELECT 1 FROM events o WHERE o.thread = e.thread AND o.id > e.id AND o.id <= ? AND o.actor_id <> e.actor_id)
		ORDER BY id DESC LIMIT 1
	`, thread, actor, since.UnixMilli(), content, cursor))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func encodeMentions(mentions []string) string {
	if len(mentions) == 0 {
		return ""
	}
	return "," + strings.Join(mentions, ",") + ","
}

func decodeMentions(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(strings.Trim(raw, ","), ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

const eventColumns = `id, channel, thread, actor_id, event_type, content, COALESCE(mentions, ''), COALESCE(slice_ref, ''), created_at`

func scanEvent(row interface{ Scan(...any) error }) (Event, error) {
	var (
		e         Event
		mentions  string
		createdAt int64
	)
	err := row.Scan(&e.ID, &e.Channel, &e.Thread, &e.ActorID, &e.EventType, &e.Content, &mentions, &e.SliceRef, &createdAt)
	if err != nil {
		return Event{}, err
	}
	e.Mentions = decodeMentions(mentions)
	e.CreatedAt = msToTime(createdAt)
	return e, nil
}

// GetEventsAfter returns up to limit events in a thread newer than afterID.
func (d *DB) GetEventsAfter(thread string, afterID int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := d.conn.Query(`SELECT `+eventColumns+` FROM events WHERE thread = ? AND id > ? ORDER BY id ASC LIMIT ?`, thread, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// RecentEvents returns the newest events across every thread, oldest first.
func (d *DB) RecentEvents(thread string, limit int) ([]Event, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var (
		rows *sql.Rows
		err  error
	)
	if thread == "" {
		rows, err = d.conn.Query(`SELECT `+eventColumns+` FROM events ORDER BY id DESC LIMIT ?`, limit)
	} else {
		rows, err = d.conn.Query(`SELECT `+eventColumns+` FROM events WHERE thread = ? ORDER BY id DESC LIMIT ?`, thread, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events, nil
}

// LatestSummary returns a thread's newest summary, or nil.
func (d *DB) LatestSummary(thread string) (*Event, error) {
	e, err := scanEvent(d.conn.QueryRow(`SELECT `+eventColumns+` FROM events WHERE thread = ? AND event_type = 'summary' ORDER BY id DESC LIMIT 1`, thread))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// likeEscaper makes LIKE treat a value literally; use it with ESCAPE '!'.
var likeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// mentionPattern matches agent in the stored mention list.
func mentionPattern(agent string) string {
	return "%,@" + likeEscaper.Replace(strings.ToLower(strings.TrimPrefix(agent, "@"))) + ",%"
}

// SearchEvents finds events that contain every word of q in their content,
// author or thread.
func (d *DB) SearchEvents(q string, limit int) ([]Event, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	where, args := "1", []any{}
	for _, word := range strings.Fields(q) {
		like := "%" + likeEscaper.Replace(word) + "%"
		where += ` AND (content LIKE ? ESCAPE '!' OR actor_id LIKE ? ESCAPE '!' OR thread LIKE ? ESCAPE '!')`
		args = append(args, like, like, like)
	}
	rows, err := d.conn.Query(`SELECT `+eventColumns+` FROM events WHERE `+where+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events, rows.Err()
}

// Mentioned returns events that mention agent (or @all) after afterID.
func (d *DB) Mentioned(agent, thread string, afterID int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	pattern := mentionPattern(agent)
	all := "%,@all,%"
	rows, err := d.conn.Query(`
		SELECT `+eventColumns+` FROM events
		WHERE thread = ? AND id > ? AND (mentions LIKE ? ESCAPE '!' OR mentions LIKE ?)
		ORDER BY id ASC LIMIT ?
	`, thread, afterID, pattern, all, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// ListThreads lists threads ordered by their newest event.
func (d *DB) ListThreads(limit int) ([]ThreadSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := d.conn.Query(`
		SELECT thread, MAX(id), COUNT(*), MAX(created_at)
		FROM events GROUP BY thread ORDER BY MAX(id) DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ThreadSummary
	for rows.Next() {
		var (
			t         ThreadSummary
			updatedAt int64
		)
		if err := rows.Scan(&t.Thread, &t.LastID, &t.Events, &updatedAt); err != nil {
			return nil, err
		}
		t.UpdatedAt = msToTime(updatedAt)
		out = append(out, t)
	}
	return out, rows.Err()
}

// Stats returns the board's headline numbers.
func (d *DB) Stats() (Stats, error) {
	s := Stats{Tasks: map[string]int{}}
	for _, q := range []struct {
		table string
		dest  *int64
	}{
		{"events", &s.Events},
		{"file_locks", &s.Locks},
		{"agents", &s.Agents},
	} {
		if err := d.conn.QueryRow(`SELECT COUNT(*) FROM ` + q.table).Scan(q.dest); err != nil {
			return s, err
		}
	}
	if err := d.conn.QueryRow(`SELECT COUNT(DISTINCT thread) FROM events`).Scan(&s.Threads); err != nil {
		return s, err
	}
	rows, err := d.conn.Query(`SELECT state, COUNT(*) FROM tasks GROUP BY state`)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			state string
			n     int
		)
		if err := rows.Scan(&state, &n); err != nil {
			return s, err
		}
		s.Tasks[state] = n
	}
	return s, rows.Err()
}

// CreateTask inserts a new task, and refuses an id that already exists.
func (d *DB) CreateTask(id, channel, thread, title, contract, caps, dependsOn string) (*Task, error) {
	return d.AddTask(Task{ID: id, Channel: channel, Thread: thread, Title: title, ContractInterface: contract,
		RequiredCaps: caps, DependsOn: dependsOn, Priority: DefaultPriority})
}

// AddTask inserts t as a queued task, and refuses an id that already exists.
func (d *DB) AddTask(t Task) (*Task, error) {
	now := nowMS()
	res, err := d.conn.Exec(`
		INSERT OR IGNORE INTO tasks (id, channel, thread, title, contract_interface, required_caps, depends_on, state, created_at, updated_at, priority, assignee, project, author, due, link)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.ID, t.Channel, t.Thread, t.Title, t.ContractInterface, t.RequiredCaps, t.DependsOn, now, now, t.Priority, t.Assignee, t.Project, t.Author, t.Due, t.Link)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("%w: %s", ErrTaskExists, t.ID)
	}
	return d.GetTask(t.ID)
}

// UpsertTask creates or updates a task's definition.
func (d *DB) UpsertTask(id, channel, thread, title, contract, caps, dependsOn string) (*Task, error) {
	now := nowMS()
	_, err := d.conn.Exec(`
		INSERT INTO tasks (id, channel, thread, title, contract_interface, required_caps, depends_on, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			title = excluded.title,
			thread = excluded.thread,
			contract_interface = excluded.contract_interface,
			required_caps = excluded.required_caps,
			depends_on = excluded.depends_on,
			version = tasks.version + 1,
			updated_at = excluded.updated_at
	`, id, channel, thread, title, contract, caps, dependsOn, now, now)
	if err != nil {
		return nil, err
	}
	return d.GetTask(id)
}

const taskColumns = `id, channel, thread, title, contract_interface, required_caps, depends_on, state, owner, lease_until, created_at, updated_at, priority, assignee, project, offered, version, author, due, due_at, link`

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var (
		t          Task
		owner      sql.NullString
		leaseUntil sql.NullInt64
		dueAt      sql.NullInt64
		createdAt  int64
		updatedAt  int64
	)
	err := row.Scan(&t.ID, &t.Channel, &t.Thread, &t.Title, &t.ContractInterface, &t.RequiredCaps, &t.DependsOn,
		&t.State, &owner, &leaseUntil, &createdAt, &updatedAt, &t.Priority, &t.Assignee, &t.Project, &t.Offered, &t.Version, &t.Author, &t.Due, &dueAt, &t.Link)
	if err != nil {
		return Task{}, err
	}
	if owner.Valid {
		t.Owner = &owner.String
	}
	if leaseUntil.Valid && leaseUntil.Int64 > 0 {
		ts := msToTime(leaseUntil.Int64)
		t.LeaseUntil = &ts
	}
	if dueAt.Valid {
		ts := msToTime(dueAt.Int64)
		t.DueAt = &ts
	}
	t.CreatedAt = msToTime(createdAt)
	t.UpdatedAt = msToTime(updatedAt)
	return t, nil
}

// GetTask returns one task.
func (d *DB) GetTask(id string) (*Task, error) {
	row := d.conn.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// StateOpen selects every task that is neither done nor failed. No task has it
// as its own state.
const StateOpen = "open"

const closedTask = `state IN ('done', 'failed')`

// ListTasks lists tasks, newest first, optionally filtered by thread and state.
// Open tasks come most urgent first.
func (d *DB) ListTasks(thread, state string) ([]Task, error) {
	return d.listTasks(thread, state, "")
}

// RecentTasks lists the open tasks and then the latest closed ones, up to limit.
func (d *DB) RecentTasks(limit int) ([]Task, error) {
	return d.listTasks("", "", fmt.Sprintf(` ORDER BY %s, created_at DESC, id DESC LIMIT %d`, closedTask, limit))
}

// CountTasks counts a thread's tasks, or the whole channel's when thread is empty.
func (d *DB) CountTasks(thread string, closedOnly bool) (n int, err error) {
	q := `SELECT COUNT(*) FROM tasks WHERE (? = '' OR thread = ?)`
	if closedOnly {
		q += ` AND ` + closedTask
	}
	return n, d.conn.QueryRow(q, thread, thread).Scan(&n)
}

func (d *DB) listTasks(thread, state, order string) ([]Task, error) {
	q := `SELECT ` + taskColumns + ` FROM tasks`
	var (
		where []string
		args  []any
	)
	if thread != "" {
		where = append(where, "thread = ?")
		args = append(args, thread)
	}
	if order == "" {
		order = ` ORDER BY created_at DESC, id DESC`
	}
	switch state {
	case "":
	case StateOpen:
		where = append(where, "NOT "+closedTask)
		order = ` ORDER BY priority, created_at DESC, id DESC`
	default:
		where = append(where, "state = ?")
		args = append(args, state)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += order

	return d.queryTasks(q, args...)
}

func (d *DB) queryTasks(q string, args ...any) ([]Task, error) {
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SplitDeps turns the comma separated depends_on into ids.
func SplitDeps(dependsOn string) []string {
	return strings.FieldsFunc(dependsOn, func(r rune) bool { return r == ',' || r == ' ' })
}

// unfinished returns which of the tasks in dependsOn are not done. One that does
// not exist never will be.
func unfinished(q interface {
	QueryRow(string, ...any) *sql.Row
}, dependsOn string) ([]string, error) {
	var out []string
	for _, id := range SplitDeps(dependsOn) {
		if IsGate(id) {
			if met, err := gateMet(q, id); err != nil {
				return nil, err
			} else if !met {
				out = append(out, id)
			}
			continue
		}
		var state string
		err := q.QueryRow(`SELECT state FROM tasks WHERE id = ?`, id).Scan(&state)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if state != StateDone {
			out = append(out, id)
		}
	}
	return out, nil
}

// FillWaiting sets WaitingOn for the queued tasks in list.
func (d *DB) FillWaiting(list []Task) error {
	for i := range list {
		if list[i].State != StateQueued || list[i].DependsOn == "" {
			continue
		}
		var err error
		if list[i].WaitingOn, err = unfinished(d.conn, list[i].DependsOn); err != nil {
			return err
		}
	}
	return nil
}

// TaskNotes returns the latest events about a task in its own thread, oldest first.
func (d *DB) TaskNotes(t *Task, limit int) ([]Event, error) {
	rows, err := d.conn.Query(`
		SELECT `+eventColumns+` FROM events
		WHERE thread = ? AND event_type IN ('working', 'done', 'failed', 'stuck', 'help', 'review-ok', 'review-fail')
		  AND instr(content, ?) > 0
		ORDER BY id DESC LIMIT 200`, t.Thread, t.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() && len(out) < limit {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		// "done: s.T1 needs s.T10" is about T1 only.
		if words := strings.Fields(e.Content); len(words) > 1 && strings.TrimRight(words[1], ":,.") == t.ID {
			out = append(out, e)
		}
	}
	slices.Reverse(out)
	return out, rows.Err()
}

// ClaimNotes returns what whoever takes a task should know: how each task it
// waited for ended, then the latest events about the task itself.
func (d *DB) ClaimNotes(t *Task) ([]Event, error) {
	var out []Event
	for _, id := range SplitDeps(t.DependsOn) {
		if IsGate(id) {
			continue
		}
		before, err := d.GetTask(id)
		if errors.Is(err, ErrTaskNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		notes, err := d.TaskNotes(before, 10)
		if err != nil {
			return nil, err
		}
		for _, e := range slices.Backward(notes) {
			if e.EventType == "done" {
				out = append(out, e)
				break
			}
		}
	}
	own, err := d.TaskNotes(t, 3)
	return append(out, own...), err
}

// ReleaseTask puts a task its owner holds back in the queue, for assignee or for
// anyone when that is empty.
func (d *DB) ReleaseTask(taskID, agent, assignee string) (*Task, error) {
	res, err := d.conn.Exec(`
		UPDATE tasks SET state = ?, owner = NULL, lease_until = NULL, assignee = ?, updated_at = ?, lost = 0, offered = '', version = version + 1
		WHERE id = ? AND owner = ? AND state IN (?, ?)
	`, StateQueued, assignee, nowMS(), taskID, agent, StateClaimed, StateWorking)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, d.notYours(taskID)
	}
	return d.GetTask(taskID)
}

// MaxLost is how many holders may vanish before a task counts as failed: it may
// be what ends them.
const MaxLost = 3

// dropTask is the SET clause that takes a task from a holder that vanished. Its
// one argument is the time.
var dropTask = fmt.Sprintf(`state = CASE WHEN lost + 1 >= %d THEN 'failed' ELSE 'queued' END,
	assignee = CASE WHEN offered <> '' THEN offered ELSE assignee END, offered = '', version = version + 1,
	lost = lost + 1, owner = NULL, lease_until = NULL, updated_at = ?`, MaxLost)

// DropTask takes a task from a holder that vanished.
func (d *DB) DropTask(taskID, agent string) (*Task, error) {
	res, err := d.conn.Exec(`UPDATE tasks SET `+dropTask+` WHERE id = ? AND owner = ? AND state IN (?, ?)`,
		nowMS(), taskID, agent, StateClaimed, StateWorking)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, d.notYours(taskID)
	}
	return d.GetTask(taskID)
}

// CancelTask closes an open task as failed. It keeps the owner, who has to be
// told. Like ReopenTask it refuses a task that is no longer at version, unless
// that is 0.
func (d *DB) CancelTask(taskID string, version int64) (*Task, error) {
	return d.move(taskID, version, `state = 'failed', lease_until = NULL, offered = ''`, "NOT "+closedTask)
}

// ReopenTask puts a closed task back in the queue, for assignee or for anyone.
func (d *DB) ReopenTask(taskID, assignee string, version int64) (*Task, error) {
	return d.move(taskID, version, `state = 'queued', owner = NULL, lease_until = NULL, lost = 0, assignee = ?`, closedTask, assignee)
}

const heldTask = `state IN ('claimed', 'working')`

// OfferTask lets to take over a task that agent holds. agent keeps it until then.
func (d *DB) OfferTask(taskID, agent, to string) (*Task, error) {
	return d.handOver(taskID, `offered = ?`, `owner = ?`, to, agent)
}

// DeclineTask refuses an offer; the owner keeps the task.
func (d *DB) DeclineTask(taskID, agent string) (*Task, error) {
	return d.handOver(taskID, `offered = ''`, `offered = ?`, agent)
}

func (d *DB) handOver(taskID, set, when string, args ...any) (*Task, error) {
	res, err := d.conn.Exec(`UPDATE tasks SET `+set+`, version = version + 1 WHERE `+when+` AND id = ? AND `+heldTask, append(args, taskID)...)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, d.notYours(taskID)
	}
	return d.GetTask(taskID)
}

// OfferedTo lists the tasks that agent may take over.
func (d *DB) OfferedTo(agent string) ([]Task, error) {
	return d.queryTasks(`SELECT `+taskColumns+` FROM tasks WHERE offered = ? AND `+heldTask+` ORDER BY priority, created_at`, agent)
}

func (d *DB) move(taskID string, version int64, set, when string, args ...any) (*Task, error) {
	res, err := d.conn.Exec(`UPDATE tasks SET `+set+`, version = version + 1, updated_at = ? WHERE id = ? AND ? IN (0, version) AND `+when,
		append(args, nowMS(), taskID, version)...)
	if err != nil {
		return nil, err
	}
	t, err := d.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if version != 0 && t.Version != version {
			now := t.State
			if t.Owner != nil {
				now += " by @" + *t.Owner
			}
			return nil, fmt.Errorf("%w: it is %s; repeat this if you still want it", ErrTaskChanged, now)
		}
		return nil, fmt.Errorf("%w: it is %s", ErrTaskState, t.State)
	}
	return t, nil
}

// notYours says why a change that only the holder may make was refused.
func (d *DB) notYours(taskID string) error {
	t, err := d.GetTask(taskID)
	if err != nil {
		return err
	}
	if t.Owner != nil && (t.State == StateClaimed || t.State == StateWorking) {
		return fmt.Errorf("%w: @%s holds it", ErrTaskNotOwned, *t.Owner)
	}
	return fmt.Errorf("%w: it is %s", ErrTaskNotOwned, t.State)
}

// Paused reports whether the board hands out no tasks.
func (d *DB) Paused() (bool, error) { return paused(d.conn) }

func paused(q interface {
	QueryRow(string, ...any) *sql.Row
}) (on bool, err error) {
	return on, q.QueryRow(`SELECT EXISTS (SELECT 1 FROM settings WHERE key = 'paused')`).Scan(&on)
}

// SetPaused stops or resumes handing out tasks. Tasks already held go on.
func (d *DB) SetPaused(on bool) error {
	q := `DELETE FROM settings WHERE key = 'paused'`
	if on {
		q = `INSERT OR IGNORE INTO settings (key, value) VALUES ('paused', '1')`
	}
	_, err := d.conn.Exec(q)
	return err
}

// ExpiringTasks lists held tasks whose lease ends before the given time.
func (d *DB) ExpiringTasks(before time.Time) ([]Task, error) {
	return d.queryTasks(`SELECT `+taskColumns+` FROM tasks WHERE `+heldTask+` AND lease_until < ?`, before.UnixMilli())
}

// TakeOverdue lists the held tasks that are past their due time, each once per holder.
func (d *DB) TakeOverdue(now time.Time) ([]Task, error) {
	list, err := d.queryTasks(`SELECT `+taskColumns+` FROM tasks WHERE `+heldTask+` AND due_at < ? AND NOT late`, now.UnixMilli())
	for i, t := range list {
		if _, err := d.conn.Exec(`UPDATE tasks SET late = 1 WHERE id = ?`, t.ID); err != nil {
			return list[:i], err
		}
	}
	return list, err
}

// ExtendLease moves the end of a lease without counting as news about the task.
func (d *DB) ExtendLease(taskID, agent string, until time.Time) error {
	_, err := d.conn.Exec(`UPDATE tasks SET lease_until = ? WHERE id = ? AND owner = ? AND state IN (?, ?)`,
		until.UnixMilli(), taskID, agent, StateClaimed, StateWorking)
	return err
}

// ClaimTask atomically claims (or renews) a task for agent. It refuses a task
// another agent holds under a live lease, and a task whose dependency is not
// done yet.
func (d *DB) ClaimTask(taskID, agent string, leaseSeconds int) (*Task, error) {
	if leaseSeconds <= 0 {
		leaseSeconds = 300
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var (
		state, dependsOn, offered string
		owner                     sql.NullString
		leaseUntil                sql.NullInt64
	)
	err = tx.QueryRow(`SELECT state, COALESCE(owner, ''), COALESCE(lease_until, 0), depends_on, offered FROM tasks WHERE id = ?`, taskID).
		Scan(&state, &owner, &leaseUntil, &dependsOn, &offered)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}

	now := nowMS()
	live := leaseUntil.Int64 > now && (state == StateClaimed || state == StateWorking)
	takeover := live && offered != "" && strings.EqualFold(offered, agent)
	if live && !takeover && (!owner.Valid || owner.String != agent) {
		return nil, ErrTaskTaken
	}
	if state == StateDone {
		return nil, fmt.Errorf("%w: it is already done", ErrTaskTaken)
	}

	if !live {
		if stop, err := paused(tx); err != nil {
			return nil, err
		} else if stop {
			return nil, ErrPaused
		}
	}

	waiting, err := unfinished(tx, dependsOn)
	if err != nil {
		return nil, err
	}
	if len(waiting) > 0 {
		return nil, fmt.Errorf("%w that is not done: %s", ErrTaskBlocked, strings.Join(waiting, ", "))
	}

	expires := now + int64(leaseSeconds)*1000
	if _, err := tx.Exec(`
		UPDATE tasks SET state = ?, version = version + (owner IS NOT ? OR NOT ?), owner = ?, lease_until = ?, updated_at = ?,
			offered = CASE WHEN ? THEN '' ELSE offered END,
			due_at = CASE WHEN ? THEN due_at WHEN due > 0 THEN ? + due * 60000 END, late = late AND ? WHERE id = ?
	`, StateClaimed, agent, live, agent, expires, now, takeover || !live, live, now, live, taskID); err != nil {
		return nil, err
	}
	if takeover {
		// What was locked for the task goes with it.
		if _, err := tx.Exec(`UPDATE file_locks SET owner_agent = ? WHERE owner_task = ? AND owner_agent = ?`, agent, taskID, owner.String); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d.GetTask(taskID)
}

// RenewTask extends the lease of a task its owner holds.
func (d *DB) RenewTask(taskID, agent string, leaseSeconds int) (*Task, error) {
	if leaseSeconds <= 0 {
		leaseSeconds = 300
	}
	now := nowMS()
	res, err := d.conn.Exec(`
		UPDATE tasks SET lease_until = ?, updated_at = ?
		WHERE id = ? AND owner = ? AND state IN (?, ?)
	`, now+int64(leaseSeconds)*1000, now, taskID, agent, StateClaimed, StateWorking)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, d.notYours(taskID)
	}
	return d.GetTask(taskID)
}

// SetTaskState moves a task its owner holds to working or failed.
func (d *DB) SetTaskState(taskID, agent, state string) (*Task, error) {
	switch state {
	case StateWorking, StateFailed:
	default:
		return nil, fmt.Errorf("cannot set task state %q", state)
	}
	now := nowMS()
	res, err := d.conn.Exec(`
		UPDATE tasks SET state = ?, updated_at = ? WHERE id = ? AND owner = ? AND state IN (?, ?)
	`, state, now, taskID, agent, StateClaimed, StateWorking)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, d.notYours(taskID)
	}
	if state == StateFailed {
		if _, err := d.conn.Exec(`UPDATE tasks SET lease_until = NULL, offered = '', version = version + 1 WHERE id = ?`, taskID); err != nil {
			return nil, err
		}
	}
	return d.GetTask(taskID)
}

// CompleteTask marks a task done, for its owner or for the supervisor with force.
func (d *DB) CompleteTask(taskID, agent string, force bool) (*Task, error) {
	now := nowMS()
	var (
		res sql.Result
		err error
	)
	if force {
		res, err = d.conn.Exec(`UPDATE tasks SET state = ?, lease_until = NULL, offered = '', version = version + 1, updated_at = ? WHERE id = ?`, StateDone, now, taskID)
	} else {
		res, err = d.conn.Exec(`UPDATE tasks SET state = ?, lease_until = NULL, offered = '', version = version + 1, updated_at = ? WHERE id = ? AND owner = ? AND state IN (?, ?)`,
			StateDone, now, taskID, agent, StateClaimed, StateWorking)
	}
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, d.notYours(taskID)
	}
	return d.GetTask(taskID)
}

// RevertExpiredTasks takes every task whose lease ran out from its holder.
func (d *DB) RevertExpiredTasks() (int64, error) {
	now := nowMS()
	res, err := d.conn.Exec(`
		UPDATE tasks SET `+dropTask+`
		WHERE state IN (?, ?) AND lease_until IS NOT NULL AND lease_until < ?
	`, now, StateClaimed, StateWorking, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RequeueAgentTasks takes every claimed or working task from agent, so work it
// abandoned after a non-zero exit can be retried.
func (d *DB) RequeueAgentTasks(agent string) ([]Task, error) {
	if agent == "" {
		return nil, nil
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT `+taskColumns+` FROM tasks WHERE owner = ? AND state IN (?, ?)`, agent, StateClaimed, StateWorking)
	if err != nil {
		return nil, err
	}
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, tx.Commit()
	}

	now := nowMS()
	if _, err := tx.Exec(`UPDATE tasks SET `+dropTask+` WHERE owner = ? AND state IN (?, ?)`,
		now, agent, StateClaimed, StateWorking); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for i := range out {
		t, err := d.GetTask(out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i] = *t
	}
	return out, nil
}

// ForceRequeueTask returns any task to the queue regardless of its owner or
// state, so a human supervisor can take work back from a stuck agent.
func (d *DB) ForceRequeueTask(taskID string) (*Task, error) {
	if taskID == "" {
		return nil, ErrTaskNotFound
	}
	res, err := d.conn.Exec(`
		UPDATE tasks SET state = ?, owner = NULL, lease_until = NULL, updated_at = ?, lost = 0, offered = '', version = version + 1
		WHERE id = ?
	`, StateQueued, nowMS(), taskID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrTaskNotFound
	}
	return d.GetTask(taskID)
}

// AcquireLock takes an exclusive lock on key. It returns false and the
// current holder when someone else holds it.
func (d *DB) AcquireLock(key, displayPath, taskID, agent string) (bool, *FileLock, error) {
	now := nowMS()
	res, err := d.conn.Exec(`
		INSERT OR IGNORE INTO file_locks (lock_key, file_path, owner_task, owner_agent, acquired_at)
		VALUES (?, ?, ?, ?, ?)
	`, key, displayPath, taskID, agent, now)
	if err != nil {
		return false, nil, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		return true, nil, nil
	}
	row := d.conn.QueryRow(`SELECT file_path, lock_key, owner_task, owner_agent, acquired_at FROM file_locks WHERE lock_key = ?`, key)
	var (
		l          FileLock
		acquiredAt int64
	)
	if err := row.Scan(&l.FilePath, &l.Key, &l.OwnerTask, &l.OwnerAgent, &acquiredAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil, nil
		}
		return false, nil, err
	}
	l.AcquiredAt = msToTime(acquiredAt)
	return false, &l, nil
}

// ReleaseLock releases a lock its owner holds, or any lock when force is set.
func (d *DB) ReleaseLock(key, agent string, force bool) (bool, error) {
	var (
		res sql.Result
		err error
	)
	if force {
		res, err = d.conn.Exec(`DELETE FROM file_locks WHERE lock_key = ?`, key)
	} else {
		res, err = d.conn.Exec(`DELETE FROM file_locks WHERE lock_key = ? AND owner_agent = ?`, key, agent)
	}
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ReleaseLocksForTask frees every lock a finished task still holds.
func (d *DB) ReleaseLocksForTask(taskID string) (int64, error) {
	if taskID == "" {
		return 0, nil
	}
	res, err := d.conn.Exec(`DELETE FROM file_locks WHERE owner_task = ?`, taskID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ReleaseLocksForAgent frees every lock held under a name.
func (d *DB) ReleaseLocksForAgent(agent string) (int64, error) {
	res, err := d.conn.Exec(`DELETE FROM file_locks WHERE owner_agent = ?`, agent)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListLocks lists every held lock, oldest first.
func (d *DB) ListLocks() ([]FileLock, error) {
	rows, err := d.conn.Query(`SELECT file_path, lock_key, owner_task, owner_agent, acquired_at FROM file_locks ORDER BY acquired_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FileLock
	for rows.Next() {
		var (
			l          FileLock
			acquiredAt int64
		)
		if err := rows.Scan(&l.FilePath, &l.Key, &l.OwnerTask, &l.OwnerAgent, &acquiredAt); err != nil {
			return nil, err
		}
		l.AcquiredAt = msToTime(acquiredAt)
		out = append(out, l)
	}
	return out, rows.Err()
}

// UpsertAgent registers an agent or refreshes its registration.
func (d *DB) UpsertAgent(name, caps string, pid int, state string) error {
	_, err := d.conn.Exec(`
		INSERT INTO agents (name, capabilities, pid, state, last_seen)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			capabilities = excluded.capabilities,
			pid = excluded.pid,
			state = excluded.state,
			last_seen = excluded.last_seen
	`, name, caps, pid, state, nowMS())
	return err
}

// TouchAgent records an agent's activity without clobbering its capabilities.
// An empty state leaves the agent's current state alone.
func (d *DB) TouchAgent(name, state string) error {
	_, err := d.conn.Exec(`
		INSERT INTO agents (name, capabilities, pid, state, last_seen)
		VALUES (?, 'fs:read,fs:write,cmd:run', 0, COALESCE(NULLIF(?, ''), 'idle'), ?)
		ON CONFLICT(name) DO UPDATE SET
			state = COALESCE(NULLIF(excluded.state, ''), agents.state),
			last_seen = excluded.last_seen
	`, name, state, nowMS())
	return err
}

// SetAgentState updates one agent's state and heartbeat.
func (d *DB) SetAgentState(name, state string) error {
	res, err := d.conn.Exec(`UPDATE agents SET state = ?, last_seen = ? WHERE name = ?`, state, nowMS(), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// GetAgent returns one registered agent.
func (d *DB) GetAgent(name string) (*Agent, error) {
	row := d.conn.QueryRow(`SELECT name, capabilities, COALESCE(pid, 0), COALESCE(state, 'idle'), last_seen, role, retired FROM agents WHERE name = ?`, name)
	var (
		a        Agent
		lastSeen int64
	)
	if err := row.Scan(&a.Name, &a.Capabilities, &a.PID, &a.State, &lastSeen, &a.Role, &a.Retired); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, err
	}
	a.LastSeen = msToTime(lastSeen)
	return &a, nil
}

// BindAgent records which client session a registered name belongs to, and the
// folder it works in.
func (d *DB) BindAgent(name, session string, hostPID int, folder string) error {
	_, err := d.conn.Exec(`UPDATE agents SET session = ?, host_pid = ?, folder = ? WHERE name = ?`, session, hostPID, folder, name)
	return err
}

// ListAgents lists registered agents by name.
func (d *DB) ListAgents() ([]Agent, error) {
	rows, err := d.conn.Query(`SELECT name, capabilities, COALESCE(pid, 0), COALESCE(state, 'idle'), last_seen, session, host_pid, folder, role, retired FROM agents ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Agent
	for rows.Next() {
		var (
			a        Agent
			lastSeen int64
		)
		if err := rows.Scan(&a.Name, &a.Capabilities, &a.PID, &a.State, &lastSeen, &a.Session, &a.HostPID, &a.Folder, &a.Role, &a.Retired); err != nil {
			return nil, err
		}
		a.LastSeen = msToTime(lastSeen)
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetCursor returns an agent's read cursor for a thread (0 when unset).
func (d *DB) GetCursor(agent, thread string) (int64, error) {
	var cursor int64
	err := d.conn.QueryRow(`SELECT cursor_index FROM agent_cursors WHERE agent_name = ? AND thread = ?`, agent, thread).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return cursor, err
}

// SetCursor stores an agent's read cursor, never moving it backwards.
func (d *DB) SetCursor(agent, thread string, cursor int64) error {
	_, err := d.conn.Exec(`
		INSERT INTO agent_cursors (agent_name, thread, cursor_index)
		VALUES (?, ?, ?)
		ON CONFLICT(agent_name, thread) DO UPDATE SET cursor_index = MAX(agent_cursors.cursor_index, excluded.cursor_index)
	`, agent, thread, cursor)
	return err
}

// UnreadMentions counts mentions of agent (or @all) after its cursor.
func (d *DB) UnreadMentions(agent, thread string) (int, error) {
	cursor, err := d.GetCursor(agent, thread)
	if err != nil {
		return 0, err
	}
	var n int
	err = d.conn.QueryRow(`
		SELECT COUNT(*) FROM events
		WHERE thread = ? AND id > ? AND (mentions LIKE ? ESCAPE '!' OR mentions LIKE ?)
	`, thread, cursor, mentionPattern(agent), "%,@all,%").Scan(&n)
	return n, err
}

// ThreadUnread is one thread's unread mail for one agent.
type ThreadUnread struct {
	Thread string `json:"thread"`
	Unread int    `json:"unread"`
	LastID int64  `json:"last_id"`
}

// HomeThread is the room everyone is in without having read it first.
const HomeThread = "chat"

// Unread counts what others sent agent, per thread, newest first. @all counts
// only in HomeThread and threads the agent has read, so old broadcasts
// elsewhere do not greet every newcomer; direct drops @all entirely.
func (d *DB) Unread(agent string, direct bool) ([]ThreadUnread, error) {
	rows, err := d.conn.Query(`
		SELECT e.thread, COUNT(*), MAX(e.id) FROM events e INDEXED BY idx_events_mentions
		LEFT JOIN agent_cursors c ON c.agent_name = ? AND c.thread = e.thread
		WHERE e.mentions <> '' AND e.id > COALESCE(c.cursor_index, 0) AND lower(e.actor_id) <> lower(?)
		  AND (e.mentions LIKE ? ESCAPE '!' OR (? AND e.mentions LIKE '%,@all,%' AND (c.agent_name IS NOT NULL OR e.thread = ?)))
		GROUP BY e.thread ORDER BY MAX(e.id) DESC
	`, agent, agent, mentionPattern(agent), !direct, HomeThread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ThreadUnread{}
	for rows.Next() {
		var t ThreadUnread
		if err := rows.Scan(&t.Thread, &t.Unread, &t.LastID); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Cursors returns how far each agent has read a thread.
func (d *DB) Cursors(thread string) (map[string]int64, error) {
	rows, err := d.conn.Query(`SELECT agent_name, cursor_index FROM agent_cursors WHERE thread = ?`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var at int64
		if err := rows.Scan(&name, &at); err != nil {
			return nil, err
		}
		out[name] = at
	}
	return out, rows.Err()
}

// UnreadSince returns when the oldest unread message naming agent was posted,
// or the zero time.
func (d *DB) UnreadSince(agent string) (time.Time, error) {
	var at int64
	err := d.conn.QueryRow(`
		SELECT created_at FROM events WHERE id = (
			SELECT MIN(e.id) FROM events e INDEXED BY idx_events_mentions
			LEFT JOIN agent_cursors c ON c.agent_name = ? AND c.thread = e.thread
			WHERE e.mentions <> '' AND e.id > COALESCE(c.cursor_index, 0) AND lower(e.actor_id) <> lower(?)
			  AND e.mentions LIKE ? ESCAPE '!')
	`, agent, agent, mentionPattern(agent)).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return msToTime(at), err
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

const schemaV2 = `
CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	channel TEXT NOT NULL,
	thread TEXT NOT NULL,
	actor_id TEXT NOT NULL,
	event_type TEXT NOT NULL,
	content TEXT NOT NULL,
	mentions TEXT NOT NULL DEFAULT '',
	slice_ref TEXT,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	channel TEXT NOT NULL,
	thread TEXT NOT NULL,
	title TEXT NOT NULL,
	contract_interface TEXT NOT NULL DEFAULT '',
	required_caps TEXT NOT NULL DEFAULT '',
	depends_on TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL DEFAULT 'queued',
	owner TEXT,
	lease_until INTEGER,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	priority INTEGER NOT NULL DEFAULT 2,
	assignee TEXT NOT NULL DEFAULT '',
	project TEXT NOT NULL DEFAULT '',
	lost INTEGER NOT NULL DEFAULT 0,
	offered TEXT NOT NULL DEFAULT '',
	version INTEGER NOT NULL DEFAULT 1,
	author TEXT NOT NULL DEFAULT '',
	due INTEGER NOT NULL DEFAULT 0,
	due_at INTEGER,
	late INTEGER NOT NULL DEFAULT 0,
	link TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS task_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id TEXT NOT NULL,
	at INTEGER NOT NULL,
	state TEXT,
	owner TEXT,
	title TEXT,
	contract TEXT,
	depends_on TEXT,
	priority INTEGER,
	assignee TEXT
);

CREATE TABLE IF NOT EXISTS bases (
	name TEXT PRIMARY KEY,
	at INTEGER NOT NULL,
	doc TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS file_locks (
	lock_key TEXT PRIMARY KEY,
	file_path TEXT NOT NULL,
	owner_task TEXT NOT NULL DEFAULT '',
	owner_agent TEXT NOT NULL,
	acquired_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS agent_cursors (
	agent_name TEXT NOT NULL,
	thread TEXT NOT NULL,
	cursor_index INTEGER DEFAULT 0,
	PRIMARY KEY (agent_name, thread)
);

CREATE TABLE IF NOT EXISTS agents (
	name TEXT PRIMARY KEY,
	capabilities TEXT NOT NULL DEFAULT '',
	pid INTEGER,
	state TEXT DEFAULT 'idle',
	last_seen INTEGER NOT NULL,
	session TEXT NOT NULL DEFAULT '',
	host_pid INTEGER NOT NULL DEFAULT 0,
	folder TEXT NOT NULL DEFAULT '',
	role TEXT NOT NULL DEFAULT '',
	retired INTEGER NOT NULL DEFAULT 0,
	ousted INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS aliases (
	old TEXT PRIMARY KEY,
	name TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS invites (
	code TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT '',
	room TEXT NOT NULL DEFAULT '',
	note TEXT NOT NULL DEFAULT '',
	by TEXT NOT NULL DEFAULT '',
	expires INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS goals (
	thread TEXT NOT NULL,
	agent TEXT NOT NULL DEFAULT '',
	text TEXT NOT NULL,
	met INTEGER NOT NULL DEFAULT 0,
	author TEXT NOT NULL,
	PRIMARY KEY (thread, agent)
);

CREATE TABLE IF NOT EXISTS gates (
	id TEXT PRIMARY KEY,
	met INTEGER NOT NULL DEFAULT 0,
	note TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS memories (
	project TEXT NOT NULL,
	key TEXT NOT NULL,
	text TEXT NOT NULL,
	author TEXT NOT NULL,
	PRIMARY KEY (project, key)
);
`

const indexV2 = `
CREATE INDEX IF NOT EXISTS idx_events_thread_id ON events(thread, id);
CREATE INDEX IF NOT EXISTS idx_events_created ON events(created_at);
CREATE INDEX IF NOT EXISTS idx_events_mentions ON events(id, thread, actor_id, mentions) WHERE mentions <> '';
CREATE INDEX IF NOT EXISTS idx_tasks_thread_state ON tasks(thread, state);
CREATE INDEX IF NOT EXISTS idx_locks_agent ON file_locks(owner_agent);
CREATE INDEX IF NOT EXISTS idx_task_log ON task_log(task_id, id);
` + historyTriggers
