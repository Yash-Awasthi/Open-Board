package db

import "time"

// historyTriggers log every change to a task, whichever statement makes it. Of an
// update they keep only the fields that differ; the others are NULL.
const historyTriggers = `
CREATE TRIGGER IF NOT EXISTS task_added AFTER INSERT ON tasks BEGIN
	INSERT INTO task_log (task_id, at, state, owner, title, contract, depends_on, priority, assignee)
	VALUES (new.id, CAST(unixepoch('subsec') * 1000 AS INTEGER), new.state, NULLIF(new.owner, ''), new.title,
		NULLIF(new.contract_interface, ''), NULLIF(new.depends_on, ''), new.priority, NULLIF(new.assignee, ''));
END;
CREATE TRIGGER IF NOT EXISTS task_changed
AFTER UPDATE OF state, owner, title, contract_interface, depends_on, priority, assignee ON tasks
WHEN new.state <> old.state OR COALESCE(new.owner, '') <> COALESCE(old.owner, '') OR new.title <> old.title
	OR new.contract_interface <> old.contract_interface OR new.depends_on <> old.depends_on
	OR new.priority <> old.priority OR new.assignee <> old.assignee
BEGIN
	INSERT INTO task_log (task_id, at, state, owner, title, contract, depends_on, priority, assignee)
	VALUES (new.id, CAST(unixepoch('subsec') * 1000 AS INTEGER), NULLIF(new.state, old.state),
		NULLIF(COALESCE(new.owner, ''), COALESCE(old.owner, '')), NULLIF(new.title, old.title),
		NULLIF(new.contract_interface, old.contract_interface), NULLIF(new.depends_on, old.depends_on),
		NULLIF(new.priority, old.priority), NULLIF(new.assignee, old.assignee));
END;
`

// Change is one step in the life of a task: the fields it set, and nil for the rest.
type Change struct {
	At        time.Time `json:"at"`
	State     *string   `json:"state,omitempty"`
	Owner     *string   `json:"owner,omitempty"`
	Title     *string   `json:"title,omitempty"`
	Contract  *string   `json:"contract,omitempty"`
	DependsOn *string   `json:"depends_on,omitempty"`
	Priority  *int      `json:"priority,omitempty"`
	Assignee  *string   `json:"assignee,omitempty"`
}

// History lists the latest changes to a task, oldest first.
func (d *DB) History(taskID string, limit int) ([]Change, error) {
	rows, err := d.conn.Query(`SELECT at, state, owner, title, contract, depends_on, priority, assignee FROM (
		SELECT * FROM task_log WHERE task_id = ? ORDER BY id DESC LIMIT ?) ORDER BY id`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		var (
			c  Change
			at int64
		)
		if err := rows.Scan(&at, &c.State, &c.Owner, &c.Title, &c.Contract, &c.DependsOn, &c.Priority, &c.Assignee); err != nil {
			return nil, err
		}
		c.At = msToTime(at)
		out = append(out, c)
	}
	return out, rows.Err()
}

// Redefine changes what a task asks for, not who has it or where it stands. A nil
// priority stays.
func (d *DB) Redefine(taskID, title, contract string, priority *int) error {
	_, err := d.conn.Exec(`UPDATE tasks SET title = ?, contract_interface = ?, priority = COALESCE(?, priority),
		version = version + 1, updated_at = ? WHERE id = ?`, title, contract, priority, nowMS(), taskID)
	return err
}

// SetLink ties a task to an issue in a tracker.
func (d *DB) SetLink(taskID, link string) error {
	res, err := d.conn.Exec(`UPDATE tasks SET link = ?, updated_at = ? WHERE id = ?`, link, nowMS(), taskID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrTaskNotFound
	}
	return nil
}
