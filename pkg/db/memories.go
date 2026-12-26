package db

import (
	"database/sql"
	"errors"
	"fmt"
)

// Memory is a fact about a project that later sessions should start with.
type Memory struct {
	Key    string `json:"key"`
	Text   string `json:"text"`
	Author string `json:"author"`
}

// memoryBudget bounds what a project keeps, in bytes: every session reads it all.
const memoryBudget = 3000

var ErrMemoryFull = errors.New("the project's notes are full")

// Remember stores a memory in place of an earlier one with its key.
func (d *DB) Remember(project string, m Memory) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var used int
	if err := tx.QueryRow(`SELECT COALESCE(SUM(length(CAST(key || text AS BLOB))), 0) FROM memories WHERE project = ? AND key <> ?`, project, m.Key).Scan(&used); err != nil {
		return err
	}
	if used += len(m.Key) + len(m.Text); used > memoryBudget {
		return fmt.Errorf("%w: this would make %d of %d bytes; send forget: <key> for one that no longer matters, or shorten it", ErrMemoryFull, used, memoryBudget)
	}
	if _, err := tx.Exec(`INSERT INTO memories (project, key, text, author) VALUES (?, ?, ?, ?)
		ON CONFLICT(project, key) DO UPDATE SET text = excluded.text, author = excluded.author`, project, m.Key, m.Text, m.Author); err != nil {
		return err
	}
	return tx.Commit()
}

// Forget removes a memory and reports whether there was one.
func (d *DB) Forget(project, key string) (bool, error) {
	res, err := d.conn.Exec(`DELETE FROM memories WHERE project = ? AND key = ?`, project, key)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Memories lists what a project keeps.
func (d *DB) Memories(project string) ([]Memory, error) {
	rows, err := d.conn.Query(`SELECT key, text, author FROM memories WHERE project = ? ORDER BY key`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemories(rows)
}

func scanMemories(rows *sql.Rows) ([]Memory, error) {
	out := []Memory{}
	for rows.Next() {
		var m Memory
		if err := rows.Scan(&m.Key, &m.Text, &m.Author); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
