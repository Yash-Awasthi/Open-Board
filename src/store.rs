//! All state lives in one SQLite file. The daemon runs the plans in it; the
//! command line writes only repositories and their commands.

use std::path::{Path, PathBuf};
use std::time::{SystemTime, UNIX_EPOCH};

use anyhow::{Context, Result, bail};
use rusqlite::{Connection, OptionalExtension, Row, params};
use serde::Serialize;

use crate::plan::{Kind, Level, TaskSpec};

const SCHEMA_VERSION: i64 = 1;

const SCHEMA: &str = "
CREATE TABLE repo (
  id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE, name TEXT NOT NULL UNIQUE
);
CREATE TABLE command (
  repo INTEGER NOT NULL REFERENCES repo(id) ON DELETE CASCADE,
  name TEXT NOT NULL, argv TEXT NOT NULL, timeout_s INTEGER NOT NULL,
  PRIMARY KEY (repo, name)
);
CREATE TABLE plan (
  id INTEGER PRIMARY KEY, repo INTEGER NOT NULL REFERENCES repo(id),
  goal TEXT NOT NULL, author TEXT NOT NULL, base TEXT NOT NULL, tip TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'open', budget_usd REAL, room TEXT, created INTEGER NOT NULL
);
CREATE TABLE task (
  id INTEGER PRIMARY KEY, plan INTEGER NOT NULL REFERENCES plan(id),
  key TEXT NOT NULL, goal TEXT NOT NULL, kind TEXT NOT NULL, level TEXT NOT NULL,
  files TEXT NOT NULL, check_name TEXT, chain INTEGER NOT NULL,
  state TEXT NOT NULL DEFAULT 'queued', failures INTEGER NOT NULL DEFAULT 0,
  pin TEXT, worker TEXT, session TEXT, feedback TEXT, receipt TEXT, changed INTEGER NOT NULL,
  UNIQUE (plan, key)
);
CREATE INDEX task_state ON task(state);
CREATE TABLE dep (
  task INTEGER NOT NULL REFERENCES task(id), needs INTEGER NOT NULL REFERENCES task(id),
  PRIMARY KEY (task, needs)
) WITHOUT ROWID;
CREATE INDEX dep_needs ON dep(needs);
CREATE TABLE run (
  id INTEGER PRIMARY KEY, task INTEGER NOT NULL REFERENCES task(id),
  worker TEXT NOT NULL, started INTEGER NOT NULL, ended INTEGER, outcome TEXT,
  tokens_in INTEGER NOT NULL DEFAULT 0, tokens_cached INTEGER NOT NULL DEFAULT 0,
  tokens_out INTEGER NOT NULL DEFAULT 0, cost_usd REAL NOT NULL DEFAULT 0
);
CREATE INDEX run_task ON run(task);
CREATE TABLE message (
  id INTEGER PRIMARY KEY, room TEXT NOT NULL, author TEXT NOT NULL, text TEXT NOT NULL, created INTEGER NOT NULL
);
CREATE INDEX message_room ON message(room, id);
CREATE TABLE cursor (agent TEXT NOT NULL, room TEXT NOT NULL, seen INTEGER NOT NULL, PRIMARY KEY (agent, room)) WITHOUT ROWID;
CREATE TABLE research (
  id INTEGER PRIMARY KEY, question TEXT NOT NULL UNIQUE, answer TEXT NOT NULL, sources TEXT NOT NULL,
  author TEXT NOT NULL, created INTEGER NOT NULL
);
";

pub fn now() -> i64 {
    SystemTime::now().duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs() as i64)
}

#[derive(Debug, Clone, Serialize)]
pub struct Repo {
    pub id: i64,
    pub path: PathBuf,
    pub name: String,
}

#[derive(Debug, Clone)]
pub struct NamedCommand {
    pub argv: Vec<String>,
    pub timeout_s: u64,
}

#[derive(Debug, Clone, Serialize)]
pub struct Plan {
    pub id: i64,
    pub repo: i64,
    pub goal: String,
    pub author: String,
    /// Commit the plan started from.
    pub base: String,
    pub state: String,
    pub budget_usd: Option<f64>,
    pub created: i64,
}

#[derive(Debug, Clone, Serialize)]
pub struct Task {
    pub id: i64,
    pub plan: i64,
    pub key: String,
    pub goal: String,
    pub kind: Kind,
    pub level: Level,
    pub files: Vec<String>,
    pub check: Option<String>,
    pub chain: u32,
    pub state: String,
    pub failures: u32,
    /// The only worker that may do it.
    pub pin: Option<String>,
    /// Who has it, or had it last.
    pub worker: Option<String>,
    pub session: Option<String>,
    /// Why the last try failed, for the next one.
    pub feedback: Option<String>,
    pub receipt: Option<String>,
}

#[derive(Debug, Clone, Copy, Default, Serialize, PartialEq)]
pub struct Usage {
    pub tokens_in: i64,
    pub tokens_cached: i64,
    pub tokens_out: i64,
    pub cost_usd: f64,
}

#[derive(Debug, Clone, Serialize)]
pub struct Message {
    pub id: i64,
    pub room: String,
    pub author: String,
    pub text: String,
    pub created: i64,
}

#[derive(Debug, Clone, Serialize)]
pub struct Research {
    pub question: String,
    pub answer: String,
    pub sources: Vec<String>,
    pub author: String,
    pub created: i64,
}

/// How often a worker passed at tasks of one kind and level.
#[derive(Debug, Clone, Serialize)]
pub struct Record {
    pub worker: String,
    pub kind: String,
    pub level: String,
    pub runs: u32,
    pub passed: u32,
    pub cost_usd: f64,
    pub seconds: i64,
}

pub struct Store {
    db: Connection,
}

/// The lowercase name serde gives a unit variant.
fn word<T: Serialize>(v: &T) -> Result<String> {
    match serde_json::to_value(v)? {
        serde_json::Value::String(s) => Ok(s),
        other => bail!("{other} is not a plain name"),
    }
}

fn json_column<T: serde::de::DeserializeOwned>(row: &Row, i: usize, quoted: bool) -> rusqlite::Result<T> {
    let text: String = row.get(i)?;
    let text = if quoted { format!("\"{text}\"") } else { text };
    serde_json::from_str(&text).map_err(|e| rusqlite::Error::FromSqlConversionFailure(i, rusqlite::types::Type::Text, Box::new(e)))
}

const TASK: &str =
    "SELECT id, plan, key, goal, kind, level, files, check_name, chain, state, failures, worker, session, feedback, receipt, pin FROM task";

fn task_row(r: &Row) -> rusqlite::Result<Task> {
    Ok(Task {
        id: r.get(0)?,
        plan: r.get(1)?,
        key: r.get(2)?,
        goal: r.get(3)?,
        kind: json_column(r, 4, true)?,
        level: json_column(r, 5, true)?,
        files: json_column(r, 6, false)?,
        check: r.get(7)?,
        chain: r.get(8)?,
        state: r.get(9)?,
        failures: r.get(10)?,
        worker: r.get(11)?,
        session: r.get(12)?,
        feedback: r.get(13)?,
        receipt: r.get(14)?,
        pin: r.get(15)?,
    })
}

const PLAN: &str = "SELECT id, repo, goal, author, base, state, budget_usd, created FROM plan";

fn plan_row(r: &Row) -> rusqlite::Result<Plan> {
    Ok(Plan {
        id: r.get(0)?,
        repo: r.get(1)?,
        goal: r.get(2)?,
        author: r.get(3)?,
        base: r.get(4)?,
        state: r.get(5)?,
        budget_usd: r.get(6)?,
        created: r.get(7)?,
    })
}

fn repo_row(r: &Row) -> rusqlite::Result<Repo> {
    Ok(Repo { id: r.get(0)?, path: PathBuf::from(r.get::<_, String>(1)?), name: r.get(2)? })
}

impl Store {
    pub fn open(dir: &Path) -> Result<Self> {
        std::fs::create_dir_all(dir).with_context(|| format!("create {}", dir.display()))?;
        let path = dir.join("board2.db");
        Self::init(Connection::open(&path).with_context(|| format!("open {}", path.display()))?)
    }

    #[cfg(test)]
    pub fn memory() -> Self {
        Self::init(Connection::open_in_memory().unwrap()).unwrap()
    }

    fn init(mut db: Connection) -> Result<Self> {
        db.pragma_update(None, "journal_mode", "WAL")?;
        db.pragma_update(None, "synchronous", "NORMAL")?;
        db.pragma_update(None, "foreign_keys", true)?;
        db.busy_timeout(std::time::Duration::from_secs(5))?;
        let found: i64 = db.pragma_query_value(None, "user_version", |r| r.get(0))?;
        match found {
            SCHEMA_VERSION => {}
            0 => {
                let tx = db.transaction()?;
                tx.execute_batch(SCHEMA)?;
                tx.pragma_update(None, "user_version", SCHEMA_VERSION)?;
                tx.commit()?;
            }
            v => bail!("the board has schema {v}, this version reads {SCHEMA_VERSION}"),
        }
        Ok(Self { db })
    }

    fn list<T>(&self, sql: &str, args: impl rusqlite::Params, f: fn(&Row) -> rusqlite::Result<T>) -> Result<Vec<T>> {
        Ok(self.db.prepare_cached(sql)?.query_map(args, f)?.collect::<rusqlite::Result<_>>()?)
    }

    // Repositories and their commands

    pub fn add_repo(&self, path: &Path, name: &str) -> Result<Repo> {
        let text = path.to_str().context("the repository path is not valid Unicode")?;
        self.db.execute(
            "INSERT INTO repo (path, name) VALUES (?1, ?2) ON CONFLICT(path) DO UPDATE SET name = excluded.name",
            params![text, name],
        )?;
        self.repo(name)
    }

    pub fn repo(&self, name: &str) -> Result<Repo> {
        self.db
            .query_row("SELECT id, path, name FROM repo WHERE name = ?1", [name], repo_row)
            .optional()?
            .with_context(|| format!("no repository {name:?}; the user adds one with: ob repo add <path>"))
    }

    pub fn repo_by_id(&self, id: i64) -> Result<Repo> {
        Ok(self.db.query_row("SELECT id, path, name FROM repo WHERE id = ?1", [id], repo_row)?)
    }

    pub fn repos(&self) -> Result<Vec<Repo>> {
        self.list("SELECT id, path, name FROM repo ORDER BY name", [], repo_row)
    }

    pub fn set_command(&self, repo: i64, name: &str, argv: &[String], timeout_s: u64) -> Result<()> {
        self.db.execute(
            "INSERT INTO command (repo, name, argv, timeout_s) VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT(repo, name) DO UPDATE SET argv = excluded.argv, timeout_s = excluded.timeout_s",
            params![repo, name, serde_json::to_string(argv)?, timeout_s as i64],
        )?;
        Ok(())
    }

    pub fn command(&self, repo: i64, name: &str) -> Result<NamedCommand> {
        self.db
            .query_row("SELECT argv, timeout_s FROM command WHERE repo = ?1 AND name = ?2", params![repo, name], |r| {
                Ok(NamedCommand { argv: json_column(r, 0, false)?, timeout_s: r.get::<_, i64>(1)? as u64 })
            })
            .optional()?
            .with_context(|| format!("no command {name:?} here; the user defines it with: ob repo check {name} -- <command>"))
    }

    pub fn command_names(&self, repo: i64) -> Result<Vec<String>> {
        self.list("SELECT name FROM command WHERE repo = ?1 ORDER BY name", [repo], |r| r.get(0))
    }

    // Plans and tasks

    /// Stores a validated plan. All of it, or nothing.
    #[allow(clippy::too_many_arguments)]
    pub fn add_plan(
        &mut self,
        repo: i64,
        goal: &str,
        author: &str,
        base: &str,
        budget_usd: Option<f64>,
        tasks: &[TaskSpec],
        chain: &[u32],
    ) -> Result<i64> {
        let tx = self.db.transaction()?;
        tx.execute(
            "INSERT INTO plan (repo, goal, author, base, tip, budget_usd, created) VALUES (?1, ?2, ?3, ?4, ?4, ?5, ?6)",
            params![repo, goal, author, base, budget_usd, now()],
        )?;
        let plan = tx.last_insert_rowid();
        for (t, chain) in tasks.iter().zip(chain) {
            tx.execute(
                "INSERT INTO task (plan, key, goal, kind, level, files, check_name, chain, changed, pin)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10)",
                params![
                    plan,
                    t.key,
                    t.goal,
                    word(&t.kind)?,
                    word(&t.level)?,
                    serde_json::to_string(&t.files)?,
                    t.check,
                    chain,
                    now(),
                    t.worker
                ],
            )?;
        }
        for t in tasks {
            for need in &t.after {
                tx.execute(
                    "INSERT OR IGNORE INTO dep (task, needs)
                     SELECT a.id, b.id FROM task a, task b WHERE a.plan = ?1 AND b.plan = ?1 AND a.key = ?2 AND b.key = ?3",
                    params![plan, t.key, need],
                )?;
            }
        }
        tx.commit()?;
        Ok(plan)
    }

    pub fn plan(&self, id: i64) -> Result<Plan> {
        self.db.query_row(&format!("{PLAN} WHERE id = ?1"), [id], plan_row).optional()?.with_context(|| format!("no plan {id}"))
    }

    /// Remembers the room that waits for the result.
    pub fn set_room(&self, plan: i64, room: &str) -> Result<()> {
        self.db.execute("UPDATE plan SET room = ?2 WHERE id = ?1", params![plan, room])?;
        Ok(())
    }

    /// The room to tell that the plan has ended. It is returned once.
    pub fn take_room(&self, plan: i64) -> Result<Option<String>> {
        let room: Option<Option<String>> =
            self.db.query_row("SELECT room FROM plan WHERE id = ?1 AND state <> 'open'", [plan], |r| r.get(0)).optional()?;
        self.db.execute("UPDATE plan SET room = NULL WHERE id = ?1 AND state <> 'open'", [plan])?;
        Ok(room.flatten())
    }

    /// The last commit of the plan's branch that was accepted.
    pub fn tip(&self, plan: i64) -> Result<String> {
        Ok(self.db.query_row("SELECT tip FROM plan WHERE id = ?1", [plan], |r| r.get(0))?)
    }

    pub fn set_tip(&self, plan: i64, commit: &str) -> Result<()> {
        self.db.execute("UPDATE plan SET tip = ?2 WHERE id = ?1", params![plan, commit])?;
        Ok(())
    }

    pub fn plans(&self, limit: u32) -> Result<Vec<Plan>> {
        self.list(&format!("{PLAN} ORDER BY id DESC LIMIT ?1"), [limit], plan_row)
    }

    pub fn task(&self, id: i64) -> Result<Task> {
        self.db.query_row(&format!("{TASK} WHERE id = ?1"), [id], task_row).optional()?.with_context(|| format!("no task {id}"))
    }

    pub fn tasks(&self, plan: i64) -> Result<Vec<Task>> {
        self.list(&format!("{TASK} WHERE plan = ?1 ORDER BY id"), [plan], task_row)
    }

    /// Queued tasks whose needs are all done, longest chain first.
    pub fn ready(&self) -> Result<Vec<Task>> {
        self.list(
            &format!(
                "{TASK} WHERE state = 'queued'
                   AND NOT EXISTS (SELECT 1 FROM dep d JOIN task n ON n.id = d.needs WHERE d.task = task.id AND n.state <> 'done')
                 ORDER BY chain DESC, id"
            ),
            [],
            task_row,
        )
    }

    pub fn running(&self) -> Result<Vec<Task>> {
        self.list(&format!("{TASK} WHERE state = 'running' ORDER BY id"), [], task_row)
    }

    /// Receipts of the tasks that this one waited for.
    pub fn needed_receipts(&self, task: i64) -> Result<Vec<(String, String)>> {
        self.list(
            "SELECT n.key, coalesce(n.receipt, '') FROM dep d JOIN task n ON n.id = d.needs WHERE d.task = ?1 ORDER BY n.id",
            [task],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
    }

    /// Takes a queued task. False when it is no longer queued.
    pub fn take(&self, task: i64, worker: &str) -> Result<bool> {
        Ok(self.db.execute(
            "UPDATE task SET state = 'running', worker = ?2, changed = ?3 WHERE id = ?1 AND state = 'queued'",
            params![task, worker, now()],
        )? == 1)
    }

    /// Puts a running task back in the queue. `failed` counts against it; a
    /// worker that could not start at all does not.
    pub fn retry(&self, task: i64, failed: bool, session: Option<&str>, feedback: &str) -> Result<bool> {
        Ok(self.db.execute(
            "UPDATE task SET state = 'queued', failures = failures + ?2, session = ?3, feedback = ?4, changed = ?5
             WHERE id = ?1 AND state = 'running'",
            params![task, failed, session, feedback, now()],
        )? == 1)
    }

    /// Takes back what websites hold since before `before`.
    pub fn release_web(&self, before: i64) -> Result<usize> {
        Ok(self
            .db
            .execute("UPDATE task SET state = 'queued' WHERE state = 'running' AND worker LIKE 'web:%' AND changed < ?1", [before])?)
    }

    /// Ends a running task. A failure also skips everything that waits on it.
    /// False when the task was cancelled in the meantime.
    pub fn finish(&mut self, task: i64, done: bool, receipt: &str) -> Result<bool> {
        let tx = self.db.transaction()?;
        let state = if done { "done" } else { "failed" };
        let hit = tx.execute(
            "UPDATE task SET state = ?2, receipt = ?3, changed = ?4 WHERE id = ?1 AND state = 'running'",
            params![task, state, receipt, now()],
        )?;
        if hit == 1 && !done {
            tx.execute(
                "WITH RECURSIVE later(id) AS (
                   SELECT task FROM dep WHERE needs = ?1 UNION SELECT d.task FROM dep d JOIN later l ON d.needs = l.id)
                 UPDATE task SET state = 'skipped', changed = ?2 WHERE state = 'queued' AND id IN later",
                params![task, now()],
            )?;
        }
        if hit == 1 {
            close_plan(&tx, task)?;
        }
        tx.commit()?;
        Ok(hit == 1)
    }

    /// Cancels what is not finished and returns the tasks that were running.
    pub fn cancel_plan(&mut self, plan: i64) -> Result<Vec<i64>> {
        self.plan(plan)?;
        let tx = self.db.transaction()?;
        let running = tx
            .prepare("SELECT id FROM task WHERE plan = ?1 AND state = 'running'")?
            .query_map([plan], |r| r.get(0))?
            .collect::<rusqlite::Result<Vec<i64>>>()?;
        tx.execute(
            "UPDATE task SET state = 'cancelled', changed = ?2 WHERE plan = ?1 AND state IN ('queued', 'running')",
            params![plan, now()],
        )?;
        tx.execute(
            "UPDATE run SET ended = ?2, outcome = 'cancelled' WHERE ended IS NULL AND task IN (SELECT id FROM task WHERE plan = ?1)",
            params![plan, now()],
        )?;
        tx.execute("UPDATE plan SET state = 'cancelled' WHERE id = ?1 AND state = 'open'", [plan])?;
        tx.commit()?;
        Ok(running)
    }

    /// After a restart nothing runs any more, so unfinished work goes back to the queue.
    pub fn recover(&self) -> Result<usize> {
        self.db.execute("UPDATE run SET ended = ?1, outcome = 'lost' WHERE ended IS NULL", [now()])?;
        Ok(self.db.execute("UPDATE task SET state = 'queued' WHERE state = 'running'", [])?)
    }

    // Runs, cost and statistics

    pub fn start_run(&self, task: i64, worker: &str) -> Result<i64> {
        self.db.execute("INSERT INTO run (task, worker, started) VALUES (?1, ?2, ?3)", params![task, worker, now()])?;
        Ok(self.db.last_insert_rowid())
    }

    pub fn end_run(&self, run: i64, outcome: &str, u: Usage) -> Result<()> {
        self.db.execute(
            "UPDATE run SET ended = ?2, outcome = ?3, tokens_in = ?4, tokens_cached = ?5, tokens_out = ?6, cost_usd = ?7
             WHERE id = ?1",
            params![run, now(), outcome, u.tokens_in, u.tokens_cached, u.tokens_out, u.cost_usd],
        )?;
        Ok(())
    }

    /// Runs of a task in which the worker itself did not work.
    pub fn broken_runs(&self, task: i64) -> Result<u32> {
        Ok(self.db.query_row("SELECT count(*) FROM run WHERE task = ?1 AND outcome = 'broken'", [task], |r| r.get(0))?)
    }

    pub fn spent(&self, plan: i64) -> Result<Usage> {
        Ok(self.db.query_row(
            "SELECT coalesce(sum(tokens_in), 0), coalesce(sum(tokens_cached), 0), coalesce(sum(tokens_out), 0),
                    coalesce(sum(cost_usd), 0.0)
             FROM run JOIN task ON task.id = run.task WHERE task.plan = ?1",
            [plan],
            |r| Ok(Usage { tokens_in: r.get(0)?, tokens_cached: r.get(1)?, tokens_out: r.get(2)?, cost_usd: r.get(3)? }),
        )?)
    }

    /// Only runs whose work was judged count; lost and cancelled ones say nothing about a worker.
    /// Old ones do not count either, so that a worker gets another chance.
    pub fn records(&self) -> Result<Vec<Record>> {
        self.list(
            "SELECT run.worker, task.kind, task.level, count(*), sum(outcome = 'passed'), sum(cost_usd), sum(ended - started)
             FROM run JOIN task ON task.id = run.task WHERE outcome IN ('passed', 'failed') AND started > ?1
             GROUP BY 1, 2, 3 ORDER BY 1, 2, 3",
            [now() - 30 * 24 * 3600],
            |r| {
                Ok(Record {
                    worker: r.get(0)?,
                    kind: r.get(1)?,
                    level: r.get(2)?,
                    runs: r.get(3)?,
                    passed: r.get(4)?,
                    cost_usd: r.get(5)?,
                    seconds: r.get(6)?,
                })
            },
        )
    }

    // Messages and research

    pub fn post(&self, room: &str, author: &str, text: &str) -> Result<i64> {
        self.db.execute("INSERT INTO message (room, author, text, created) VALUES (?1, ?2, ?3, ?4)", params![room, author, text, now()])?;
        Ok(self.db.last_insert_rowid())
    }

    pub fn messages(&self, room: &str, after: i64, limit: u32) -> Result<Vec<Message>> {
        self.list(
            "SELECT id, room, author, text, created FROM message WHERE room = ?1 AND id > ?2 ORDER BY id LIMIT ?3",
            params![room, after, limit],
            |r| Ok(Message { id: r.get(0)?, room: r.get(1)?, author: r.get(2)?, text: r.get(3)?, created: r.get(4)? }),
        )
    }

    /// The newest messages of a room, oldest first.
    pub fn latest(&self, room: &str, limit: u32) -> Result<Vec<Message>> {
        let mut found = self.list(
            "SELECT id, room, author, text, created FROM message WHERE room = ?1 ORDER BY id DESC LIMIT ?2",
            params![room, limit],
            |r| Ok(Message { id: r.get(0)?, room: r.get(1)?, author: r.get(2)?, text: r.get(3)?, created: r.get(4)? }),
        )?;
        found.reverse();
        Ok(found)
    }

    /// Rooms with messages, the busiest lately first.
    pub fn rooms(&self) -> Result<Vec<String>> {
        self.list("SELECT room FROM message GROUP BY room ORDER BY max(id) DESC LIMIT 50", [], |r| r.get(0))
    }

    /// Messages of others since `agent` last read the room. Who comes for the
    /// first time gets the latest 20, not the whole history.
    pub fn unread(&self, agent: &str, room: &str, limit: u32) -> Result<Vec<Message>> {
        let seen: Option<i64> =
            self.db.query_row("SELECT seen FROM cursor WHERE agent = ?1 AND room = ?2", [agent, room], |r| r.get(0)).optional()?;
        let seen = match seen {
            Some(s) => s,
            None => self
                .db
                .query_row("SELECT id FROM message WHERE room = ?1 ORDER BY id DESC LIMIT 1 OFFSET 20", [room], |r| r.get(0))
                .optional()?
                .unwrap_or(0),
        };
        self.list(
            "SELECT id, room, author, text, created FROM message WHERE room = ?1 AND id > ?2 AND author <> ?3 ORDER BY id LIMIT ?4",
            params![room, seen, agent, limit],
            |r| Ok(Message { id: r.get(0)?, room: r.get(1)?, author: r.get(2)?, text: r.get(3)?, created: r.get(4)? }),
        )
    }

    pub fn mark_read(&self, agent: &str, room: &str, id: i64) -> Result<()> {
        self.db.execute(
            "INSERT INTO cursor (agent, room, seen) VALUES (?1, ?2, ?3)
             ON CONFLICT(agent, room) DO UPDATE SET seen = max(seen, excluded.seen)",
            params![agent, room, id],
        )?;
        Ok(())
    }

    pub fn save_research(&self, question: &str, answer: &str, sources: &[String], author: &str) -> Result<()> {
        self.db.execute(
            "INSERT INTO research (question, answer, sources, author, created) VALUES (?1, ?2, ?3, ?4, ?5)
             ON CONFLICT(question) DO UPDATE SET answer = excluded.answer, sources = excluded.sources,
               author = excluded.author, created = excluded.created",
            params![question_key(question), answer, serde_json::to_string(sources)?, author, now()],
        )?;
        Ok(())
    }

    pub fn research(&self, question: &str, max_age_s: i64) -> Result<Option<Research>> {
        Ok(self
            .db
            .query_row(
                "SELECT question, answer, sources, author, created FROM research WHERE question = ?1 AND created >= ?2",
                params![question_key(question), now() - max_age_s],
                |r| {
                    Ok(Research {
                        question: r.get(0)?,
                        answer: r.get(1)?,
                        sources: json_column(r, 2, false)?,
                        author: r.get(3)?,
                        created: r.get(4)?,
                    })
                },
            )
            .optional()?)
    }
}

fn question_key(q: &str) -> String {
    q.split_whitespace().collect::<Vec<_>>().join(" ").trim_end_matches(['?', '.']).to_lowercase()
}

fn close_plan(db: &Connection, task: i64) -> Result<()> {
    db.execute(
        "UPDATE plan SET state = CASE WHEN EXISTS (SELECT 1 FROM task WHERE plan = plan.id AND state <> 'done')
                                 THEN 'failed' ELSE 'done' END
         WHERE id = (SELECT plan FROM task WHERE id = ?1) AND state = 'open'
           AND NOT EXISTS (SELECT 1 FROM task WHERE plan = plan.id AND state IN ('queued', 'running'))",
        [task],
    )?;
    Ok(())
}
