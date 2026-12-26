//! A plan is a graph of tasks. It is checked as a whole before any of it is stored.

use std::collections::{HashMap, HashSet};

use anyhow::{Result, bail};
use serde::{Deserialize, Serialize};

pub const MAX_TASKS: usize = 200;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize, Default)]
#[serde(rename_all = "lowercase")]
pub enum Kind {
    /// Runs a named command. No model.
    Command,
    /// Changes files in a worktree of its own.
    #[default]
    Code,
    /// Reads the repository and answers.
    Read,
    /// Web research, for website clients first.
    Research,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize, Default)]
#[serde(rename_all = "lowercase")]
pub enum Level {
    Trivial,
    #[default]
    Easy,
    Medium,
    Hard,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct TaskSpec {
    /// Unique within the plan.
    pub key: String,
    pub goal: String,
    #[serde(default)]
    pub kind: Kind,
    #[serde(default)]
    pub level: Level,
    /// Files or folders the task may change, relative to the repository.
    #[serde(default)]
    pub files: Vec<String>,
    #[serde(default)]
    pub after: Vec<String>,
    /// Name of a command the user defined for the repository.
    #[serde(default)]
    pub check: Option<String>,
    /// The only worker that may do it. Set when the user asks one by name.
    #[serde(skip)]
    pub worker: Option<String>,
}

/// A path in the form used for comparisons: forward slashes, no `.` parts.
/// Refuses anything that could leave the repository.
pub fn clean_path(raw: &str) -> Result<String> {
    let text = raw.trim().replace('\\', "/");
    if text.is_empty() || text.starts_with('/') || text.contains(':') {
        bail!("{raw:?} is not a path inside the repository");
    }
    let mut parts = Vec::new();
    for part in text.split('/') {
        match part {
            "" | "." => {}
            ".." => bail!("{raw:?} leaves the repository"),
            p if p.eq_ignore_ascii_case(".git") => bail!("{raw:?} is inside .git"),
            p => parts.push(p),
        }
    }
    Ok(if parts.is_empty() { ".".into() } else { parts.join("/") })
}

/// Whether two cleaned paths are the same or one holds the other. Case is
/// ignored, since it does not separate files on Windows or macOS.
pub fn overlaps(a: &str, b: &str) -> bool {
    let (a, b) = (a.to_lowercase(), b.to_lowercase());
    let holds = |x: &str, y: &str| x == "." || y == x || y.strip_prefix(x).is_some_and(|r| r.starts_with('/'));
    holds(&a, &b) || holds(&b, &a)
}

/// Whether two writers would collide. A writer that names no files may touch any.
pub fn collide(a: &[String], b: &[String]) -> bool {
    a.is_empty() || b.is_empty() || a.iter().any(|x| b.iter().any(|y| overlaps(x, y)))
}

/// Checks the plan, cleans its paths, and returns for each task the length of
/// the longest chain that starts with it. Longer chains should start first.
pub fn validate(tasks: &mut [TaskSpec]) -> Result<Vec<u32>> {
    if tasks.is_empty() || tasks.len() > MAX_TASKS {
        bail!("a plan needs 1 to {MAX_TASKS} tasks, not {}", tasks.len());
    }
    let mut index = HashMap::new();
    for (i, t) in tasks.iter_mut().enumerate() {
        if t.key.is_empty() || t.key.len() > 40 || !t.key.chars().all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_') {
            bail!("task key {:?} must be 1 to 40 letters, digits, - or _", t.key);
        }
        if t.goal.trim().is_empty() {
            bail!("task {} has no goal", t.key);
        }
        if t.kind == Kind::Command && t.check.is_none() {
            bail!("command task {} must name its command in check", t.key);
        }
        for f in &mut t.files {
            *f = clean_path(f)?;
        }
        if index.insert(t.key.clone(), i).is_some() {
            bail!("task key {} is used twice", t.key);
        }
    }

    let mut waits = vec![0usize; tasks.len()];
    let mut next = vec![Vec::new(); tasks.len()];
    for (i, t) in tasks.iter().enumerate() {
        for dep in t.after.iter().collect::<HashSet<_>>() {
            let Some(&d) = index.get(dep) else { bail!("task {} waits on unknown task {dep}", t.key) };
            next[d].push(i);
            waits[i] += 1;
        }
    }
    let mut order: Vec<usize> = (0..tasks.len()).filter(|&i| waits[i] == 0).collect();
    let mut at = 0;
    while at < order.len() {
        for &n in &next[order[at]] {
            waits[n] -= 1;
            if waits[n] == 0 {
                order.push(n);
            }
        }
        at += 1;
    }
    if order.len() < tasks.len() {
        let stuck: Vec<_> = (0..tasks.len()).filter(|&i| waits[i] > 0).map(|i| tasks[i].key.as_str()).collect();
        bail!("tasks wait on each other: {}", stuck.join(", "));
    }
    let mut chain = vec![1u32; tasks.len()];
    for &i in order.iter().rev() {
        chain[i] = 1 + next[i].iter().map(|&n| chain[n]).max().unwrap_or(0);
    }
    Ok(chain)
}
