package db

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite"
)

// ErrDamaged reports a database file whose content is broken.
var ErrDamaged = errors.New("the board file is damaged")

const (
	schemaVersion = 11
	// salvageStep is how many rows are read at a time, and how many ids are tried
	// one by one where that fails.
	salvageStep = 500
	// salvageGiveUp is how many steps in a row may yield nothing.
	salvageGiveUp = 100
)

var tables = []string{"events", "tasks", "file_locks", "agent_cursors", "agents", "settings", "aliases", "invites", "goals", "gates", "memories", "bases", "task_log"}

// Recovery tells what became of a damaged board.
type Recovery struct {
	Damaged    string // where the damaged file was put
	Events     int64  // messages in the rebuilt board
	FromBackup int64  // of those, the ones only the backup had
	Lost       int64  // messages known to have existed and not found
}

func (r *Recovery) String() string {
	text := fmt.Sprintf("the board file was damaged and has been rebuilt with %d messages", r.Events)
	if r.FromBackup > 0 {
		text += fmt.Sprintf(", %d of them from the backup", r.FromBackup)
	}
	if r.Lost > 0 {
		text += fmt.Sprintf("; %d are lost", r.Lost)
	}
	return text + "; check open tasks and locks"
}

// OpenRecover is Open for the broker, the only process that may replace the
// file: a damaged database is set aside and rebuilt from its readable rows and
// the backup. The Recovery is nil when the file was sound.
func OpenRecover(dir, channel string) (*DB, *Recovery, error) {
	path, err := filepath.Abs(filepath.Join(dir, channel, "board.sqlite"))
	if err != nil {
		return nil, nil, err
	}
	rebuilt := path + ".rebuilt"
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		// Stopped between setting the damaged file aside and replacing it.
		if err := os.Rename(rebuilt, path); err != nil && !os.IsNotExist(err) {
			return nil, nil, err
		}
		d, err := Open(dir, channel)
		return d, nil, err
	}
	if err != nil {
		return nil, nil, err
	}

	// SQLite takes an empty file for a new database.
	_, noBackup := os.Stat(backupPath(path))
	damaged := info.Size() == 0 && noBackup == nil
	if !damaged {
		err := checkFile(path)
		if err != nil && !errors.Is(err, ErrDamaged) {
			return nil, nil, err
		}
		damaged = err != nil
	}
	var rec *Recovery
	if damaged {
		if rec, err = rebuild(path, rebuilt); err != nil {
			return nil, nil, fmt.Errorf("%w and could not be rebuilt: %w", ErrDamaged, err)
		}
	}
	d, err := Open(dir, channel)
	return d, rec, err
}

func backupPath(path string) string { return path + ".bak" }

func openRaw(path string) (*sql.DB, error) {
	conn, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err == nil {
		conn.SetMaxOpenConns(1)
	}
	return conn, err
}

func checkFile(path string) error {
	conn, err := openRaw(path)
	if err != nil {
		return err
	}
	defer conn.Close()
	return check(conn)
}

func check(conn *sql.DB) error {
	var result string
	if err := conn.QueryRow(`PRAGMA integrity_check(1)`).Scan(&result); err != nil {
		return asDamage(err)
	}
	if result != "ok" {
		return fmt.Errorf("%w: %s", ErrDamaged, result)
	}
	return nil
}

// asDamage marks the errors that mean broken content. A busy or unreadable file
// is not damaged and must not be replaced.
func asDamage(err error) error {
	var se *sqlite.Error
	if errors.As(err, &se) && (se.Code()&0xff == 11 || se.Code()&0xff == 26) { // SQLITE_CORRUPT, SQLITE_NOTADB
		return fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	return err
}

// Check reads the whole file and reports ErrDamaged when it is broken. The open
// connections would answer from their caches.
func (d *DB) Check() error { return checkFile(d.path) }

// Backup replaces the backup when the board has changed since. Check first: a
// copy of a damaged board must not replace a good one.
func (d *DB) Backup() error {
	target := backupPath(d.path)
	if last, err := os.Stat(target); err == nil {
		changed := false
		for _, name := range []string{d.path, d.path + "-wal"} {
			info, err := os.Stat(name)
			changed = changed || err == nil && info.ModTime().After(last.ModTime())
		}
		if !changed {
			return nil
		}
	}
	started, tmp := time.Now(), target+".tmp"
	if err := d.SnapshotTo(tmp); err != nil {
		return err
	}
	if err := syncFile(tmp); err != nil {
		return err
	}
	// Dated from its start, so that a write made meanwhile counts as a change.
	if err := os.Chtimes(tmp, started, started); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// rebuild writes a sound copy of the damaged database to rebuilt, then swaps the
// two. The damaged file is kept. Nothing is moved until the copy is complete.
func rebuild(path, rebuilt string) (*Recovery, error) {
	damaged, err := openRaw(path)
	if err != nil {
		return nil, err
	}
	defer damaged.Close()
	var version int
	if damaged.QueryRow(`PRAGMA user_version`).Scan(&version) == nil && version != 0 && (version < 2 || version > schemaVersion) {
		return nil, fmt.Errorf("its version %d is not one this program can rebuild", version)
	}

	tmp := path + ".tmp"
	for _, old := range []string{tmp, tmp + "-journal", rebuilt} {
		if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	fresh, err := openRaw(tmp)
	if err != nil {
		return nil, err
	}
	defer fresh.Close()
	if _, err := fresh.Exec(schemaV2 + indexV2 + fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return nil, err
	}

	// The history is copied too; copying the tasks must not write it anew.
	if _, err := fresh.Exec(`DROP TRIGGER task_added; DROP TRIGGER task_changed`); err != nil {
		return nil, err
	}

	backup := usableBackup(path)
	if backup != nil {
		defer backup.Close()
	}
	rec := &Recovery{}
	for _, table := range tables {
		_, whole, err := copyRows(fresh, damaged, table)
		if err != nil {
			return nil, err
		}
		// What a complete table lacks was removed on purpose, such as a lock.
		if whole || backup == nil {
			continue
		}
		n, _, err := copyRows(fresh, backup, table)
		if err != nil {
			return nil, err
		}
		if table == "events" {
			rec.FromBackup = n
		}
	}

	if _, err := fresh.Exec(historyTriggers); err != nil {
		return nil, err
	}

	// New ids must be higher than any an agent has read, or its read position
	// would hide them.
	var last int64
	for _, source := range []*sql.DB{fresh, damaged, backup} {
		if source == nil {
			continue
		}
		for _, query := range []string{
			`SELECT seq FROM sqlite_sequence WHERE name = 'events'`,
			`SELECT MAX(cursor_index) FROM agent_cursors`,
		} {
			var n sql.NullInt64
			if source.QueryRow(query).Scan(&n) == nil {
				last = max(last, n.Int64)
			}
		}
	}
	if _, err := fresh.Exec(`DELETE FROM sqlite_sequence WHERE name = 'events'`); err != nil {
		return nil, err
	}
	if _, err := fresh.Exec(`INSERT INTO sqlite_sequence (name, seq) VALUES ('events', ?)`, last); err != nil {
		return nil, err
	}
	if err := fresh.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&rec.Events); err != nil {
		return nil, err
	}
	rec.Lost = last - rec.Events
	if err := check(fresh); err != nil {
		return nil, err
	}
	if err := errors.Join(fresh.Close(), damaged.Close()); err != nil {
		return nil, err
	}
	if err := syncFile(tmp); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, rebuilt); err != nil {
		return nil, err
	}

	rec.Damaged = path + ".damaged-" + time.Now().Format("20060102-150405.000")
	// The side files go first: beside the new file they would corrupt it.
	for _, suffix := range []string{"-wal", "-shm", ""} {
		if err := os.Rename(path+suffix, rec.Damaged+suffix); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return rec, os.Rename(rebuilt, path)
}

func usableBackup(path string) *sql.DB {
	if _, err := os.Stat(backupPath(path)); err != nil {
		return nil
	}
	conn, err := openRaw(backupPath(path))
	if err != nil {
		return nil
	}
	if check(conn) != nil {
		conn.Close()
		return nil
	}
	return conn
}

type column struct {
	name    string
	integer bool
}

func columns(conn *sql.DB, table string) ([]column, error) {
	rows, err := conn.Query(`SELECT name, type FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []column
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, err
		}
		list = append(list, column{name, strings.EqualFold(kind, "INTEGER")})
	}
	return list, rows.Err()
}

// copyRows adds to dst the rows of table that it lacks and src can still read.
// whole means that src could read all of them. An error is about dst only.
func copyRows(dst, src *sql.DB, table string) (added int64, whole bool, err error) {
	want, err := columns(dst, table)
	if err != nil {
		return 0, false, err
	}
	have, herr := columns(src, table)
	var cols []column
	var names []string
	for _, c := range want {
		for _, h := range have {
			if h == c {
				cols, names = append(cols, c), append(names, c.name)
			}
		}
	}
	if herr != nil || len(cols) == 0 {
		return 0, false, nil
	}

	tx, err := dst.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	insert, err := tx.Prepare(`INSERT OR IGNORE INTO ` + table + ` (` + strings.Join(names, ", ") + `) VALUES (?` +
		strings.Repeat(", ?", len(names)-1) + `)`)
	if err != nil {
		return 0, false, err
	}
	defer insert.Close()

	whole = true
	var last int64
	// read copies what query yields and returns how many rows that was.
	read := func(query string, args ...any) (n int, readErr, writeErr error) {
		rows, err := src.Query(query, args...)
		if err != nil {
			return 0, err, nil
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			values := make([]any, len(cols))
			into := []any{&id}
			for i := range values {
				into = append(into, &values[i])
			}
			if err := rows.Scan(into...); err != nil {
				return n, err, nil
			}
			n, last = n+1, max(last, id)
			if !sound(cols, values) {
				whole = false
				continue
			}
			res, err := insert.Exec(values...)
			if err != nil {
				return n, nil, err
			}
			k, _ := res.RowsAffected()
			added += k
		}
		return n, rows.Err(), nil
	}

	// The indexes may be broken too, so everything goes by row id.
	from := `SELECT rowid, ` + strings.Join(names, ", ") + ` FROM ` + table + ` NOT INDEXED WHERE rowid `
	for barren := 0; barren < salvageGiveUp; {
		n, readErr, err := read(from+`> ? ORDER BY rowid LIMIT ?`, last, salvageStep)
		if err != nil {
			return 0, false, err
		}
		if readErr == nil {
			if n < salvageStep {
				break
			}
			continue
		}
		whole = false
		barren++
		for id, end := last+1, last+salvageStep; id <= end; id++ {
			n, _, err := read(from+`= ?`, id)
			if err != nil {
				return 0, false, err
			}
			if n > 0 {
				barren = 0
			}
			last = id
		}
	}
	return added, whole, tx.Commit()
}

// sound refuses a row whose values cannot be what the board wrote.
func sound(cols []column, values []any) bool {
	for i, v := range values {
		switch v := v.(type) {
		case nil:
		case int64:
			if !cols[i].integer {
				return false
			}
		case string:
			if cols[i].integer || !utf8.ValidString(v) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
