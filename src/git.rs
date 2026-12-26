//! Worktrees and merges. All of it happens on `ob/` branches in folders of the
//! board, so the branch and files the user has open are never touched.

use std::path::{Path, PathBuf};
use std::time::Duration;

use anyhow::{Context, Result, bail};

use crate::proc::{self, Output};

const LIMIT: Duration = Duration::from_secs(300);

async fn raw(dir: &Path, args: &[&str]) -> Result<Output> {
    let argv: Vec<String> = std::iter::once("git").chain(args.iter().copied()).map(String::from).collect();
    proc::run(&argv, dir, &[("GIT_TERMINAL_PROMPT", "0"), ("GIT_EDITOR", "true")], "", LIMIT).await
}

async fn git(dir: &Path, args: &[&str]) -> Result<String> {
    let out = raw(dir, args).await?;
    if !out.ok() {
        bail!("git {}: {}", args.first().unwrap_or(&""), out.stderr.trim());
    }
    Ok(out.stdout.trim().to_owned())
}

/// The top folder of the repository that holds `dir`.
pub async fn root(dir: &Path) -> Result<PathBuf> {
    Ok(PathBuf::from(git(dir, &["rev-parse", "--show-toplevel"]).await.context("not a git repository")?))
}

pub async fn head(dir: &Path) -> Result<String> {
    git(dir, &["rev-parse", "HEAD"]).await
}

pub async fn merge_base(dir: &Path, other: &str) -> Result<String> {
    git(dir, &["merge-base", "HEAD", other]).await
}

async fn branch_exists(repo: &Path, branch: &str) -> Result<bool> {
    Ok(raw(repo, &["show-ref", "--verify", "--quiet", &format!("refs/heads/{branch}")]).await?.ok())
}

/// Opens a worktree on `branch`, made from `from` unless it exists.
pub async fn open_worktree(repo: &Path, dir: &Path, branch: &str, from: &str) -> Result<()> {
    if dir.join(".git").exists() {
        return Ok(());
    }
    if let Some(parent) = dir.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let path = dir.to_str().context("the worktree path is not valid Unicode")?;
    git(repo, &["worktree", "prune"]).await?;
    if branch_exists(repo, branch).await? {
        git(repo, &["worktree", "add", path, branch]).await?;
    } else {
        git(repo, &["worktree", "add", "-b", branch, path, from]).await?;
    }
    Ok(())
}

/// Removes a worktree of the board. Its branch keeps what was committed.
pub async fn close_worktree(repo: &Path, dir: &Path) -> Result<()> {
    let path = dir.to_str().context("the worktree path is not valid Unicode")?;
    git(repo, &["worktree", "remove", "--force", path]).await.map(drop)
}

pub async fn delete_branch(repo: &Path, branch: &str) -> Result<()> {
    if !branch.starts_with("ob/") {
        bail!("{branch} does not belong to the board");
    }
    git(repo, &["branch", "-D", branch]).await.map(drop)
}

/// Commits everything in the worktree. False when there was nothing to commit.
pub async fn commit_all(dir: &Path, message: &str) -> Result<bool> {
    git(dir, &["add", "-A"]).await?;
    if raw(dir, &["diff", "--cached", "--quiet"]).await?.ok() {
        return Ok(false);
    }
    git(dir, &["commit", "-q", "-m", message]).await?;
    Ok(true)
}

/// Files that differ between a commit and the worktree's HEAD.
pub async fn changed(dir: &Path, since: &str) -> Result<Vec<String>> {
    let out = git(dir, &["diff", "--name-only", "--no-renames", "-z", since, "HEAD"]).await?;
    Ok(out.split('\0').filter(|s| !s.is_empty()).map(String::from).collect())
}

/// What a task changed: from its merge if it has one, else from its branch.
pub async fn task_diff(repo: &Path, base: &str, plan_branch: &str, task_branch: &str, title: &str) -> Result<String> {
    if branch_exists(repo, plan_branch).await? {
        let range = format!("{base}..{plan_branch}");
        let log = git(repo, &["log", "-z", "--first-parent", "--format=%H %s", &range]).await?;
        if let Some(commit) = log.split('\0').filter_map(|l| l.split_once(' ')).find(|(_, s)| *s == title).map(|(c, _)| c) {
            return git(repo, &["diff", "--no-color", &format!("{commit}^1"), commit]).await;
        }
    }
    if branch_exists(repo, task_branch).await? {
        return git(repo, &["diff", "--no-color", &format!("{base}...{task_branch}")]).await;
    }
    bail!("there are no committed changes")
}

pub async fn line_counts(dir: &Path, since: &str) -> Result<(u64, u64)> {
    let out = git(dir, &["diff", "--numstat", since, "HEAD"]).await?;
    Ok(out.lines().fold((0, 0), |(a, d), line| {
        let mut n = line.split('\t').map(|v| v.parse::<u64>().unwrap_or(0));
        (a + n.next().unwrap_or(0), d + n.next().unwrap_or(0))
    }))
}

pub enum Merge {
    Clean,
    Conflict(Vec<String>),
}

/// Merges `branch` into the worktree. A conflict leaves the worktree as it was.
pub async fn merge(dir: &Path, branch: &str, message: &str) -> Result<Merge> {
    let out = raw(dir, &["merge", "--no-ff", "-m", message, branch]).await?;
    if out.ok() {
        return Ok(Merge::Clean);
    }
    let files = git(dir, &["diff", "--name-only", "--diff-filter=U"]).await?;
    let _ = raw(dir, &["merge", "--abort"]).await;
    if files.is_empty() {
        bail!("git merge: {}", out.stderr.trim());
    }
    Ok(Merge::Conflict(files.lines().map(String::from).collect()))
}

/// Puts a worktree of the board back to a commit, dropping what came after.
pub async fn reset(dir: &Path, commit: &str) -> Result<()> {
    git(dir, &["reset", "--hard", "-q", commit]).await?;
    git(dir, &["clean", "-fdq"]).await.map(drop)
}
