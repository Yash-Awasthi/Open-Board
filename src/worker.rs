//! The programs that do the work: how each is started and how its answer is read.
//! Workers get no shell. They read and edit; the board runs every command itself.

use std::path::{Path, PathBuf};
use std::time::Duration;

use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::plan::Kind;
use crate::proc;
use crate::store::Usage;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Format {
    /// One JSON object, from `claude -p --output-format json`.
    Claude,
    /// JSON lines, from `copilot --output-format json`.
    Copilot,
    /// The answer is standard output as it is.
    Text,
}

/// One entry of `workers.json` in the board folder.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Worker {
    pub name: String,
    /// 1 is the cheapest, 3 the most able.
    pub tier: u8,
    pub argv: Vec<String>,
    pub format: Format,
    /// Added for each kind of task. A kind without an entry is not given to this worker.
    #[serde(default)]
    pub code: Option<Vec<String>>,
    #[serde(default)]
    pub read: Option<Vec<String>>,
    #[serde(default)]
    pub research: Option<Vec<String>>,
    /// Added to continue a session; `{session}` stands for its id.
    #[serde(default)]
    pub resume: Vec<String>,
    #[serde(default = "default_parallel")]
    pub parallel: usize,
    #[serde(default = "default_timeout")]
    pub timeout_s: u64,
}

fn default_parallel() -> usize {
    4
}

fn default_timeout() -> u64 {
    1200
}

impl Worker {
    pub fn extra(&self, kind: Kind) -> Option<&[String]> {
        match kind {
            Kind::Code => self.code.as_deref(),
            Kind::Read => self.read.as_deref(),
            Kind::Research => self.research.as_deref(),
            Kind::Command => None,
        }
    }
}

fn words(text: &str) -> Vec<String> {
    text.split(' ').map(String::from).collect()
}

pub fn defaults() -> Vec<Worker> {
    let claude = |name: &str, model: &str, tier: u8, parallel: usize| Worker {
        name: name.into(),
        tier,
        // Only the project's settings: servers and hooks of the user would add
        // thousands of tokens to every start.
        argv: words(&format!("claude -p --output-format json --model {model} --strict-mcp-config --setting-sources project")),
        format: Format::Claude,
        code: Some(words("--tools Read,Edit,Write,Grep,Glob --permission-mode acceptEdits")),
        read: Some(words("--tools Read,Grep,Glob --permission-mode dontAsk")),
        research: Some(words("--tools WebSearch,WebFetch --allowedTools WebSearch,WebFetch --permission-mode dontAsk")),
        resume: words("--resume {session}"),
        parallel,
        timeout_s: default_timeout(),
    };
    let copilot = Worker {
        name: "copilot".into(),
        tier: 1,
        argv: [
            "copilot",
            "-p",
            "Do the task given in the input.",
            "--output-format",
            "json",
            "--no-ask-user",
            "--disable-builtin-mcps",
            "--deny-tool=shell",
        ]
        .map(String::from)
        .to_vec(),
        format: Format::Copilot,
        code: Some(words("--allow-tool=write")),
        read: Some(words("--deny-tool=write")),
        research: None,
        resume: words("--resume={session}"),
        parallel: 4,
        timeout_s: default_timeout(),
    };
    vec![copilot, claude("haiku", "haiku", 1, 6), claude("sonnet", "sonnet", 2, 4), claude("opus", "opus", 3, 2)]
}

/// Reads `workers.json`, or uses the built-in list when there is none.
pub fn load(dir: &Path) -> Result<Vec<Worker>> {
    let path = dir.join("workers.json");
    let list: Vec<Worker> = match std::fs::read_to_string(&path) {
        Ok(text) => serde_json::from_str(&text).with_context(|| format!("read {}", path.display()))?,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => defaults(),
        Err(e) => return Err(e).with_context(|| format!("read {}", path.display())),
    };
    for (i, w) in list.iter().enumerate() {
        if w.argv.is_empty() || !(1..=3).contains(&w.tier) || w.parallel == 0 {
            bail!("worker {:?} needs argv, a tier from 1 to 3 and parallel of at least 1", w.name);
        }
        if list[..i].iter().any(|o| o.name == w.name) {
            bail!("worker {:?} is listed twice", w.name);
        }
    }
    Ok(list)
}

/// Finds a program on PATH, with the endings Windows gives to scripts.
pub fn find(program: &str) -> Option<PathBuf> {
    let endings: &[&str] = if cfg!(windows) { &[".exe", ".cmd", ".bat"] } else { &[""] };
    let given = Path::new(program);
    let named = |base: PathBuf| {
        if base.extension().is_some() && base.is_file() {
            return Some(base);
        }
        endings.iter().map(|e| PathBuf::from(format!("{}{e}", base.display()))).find(|p| p.is_file())
    };
    if given.components().count() > 1 {
        return named(given.to_path_buf());
    }
    std::env::split_paths(&std::env::var_os("PATH")?).find_map(|d| named(d.join(program)))
}

/// `argv` with its program replaced by the file that runs.
pub fn resolve(argv: &[String]) -> Result<Vec<String>> {
    let Some((program, args)) = argv.split_first() else { bail!("empty command") };
    let path = find(program).with_context(|| format!("{program} is not installed"))?;
    Ok(std::iter::once(path.to_string_lossy().into_owned()).chain(args.iter().cloned()).collect())
}

#[derive(Debug, Default, PartialEq)]
pub struct Answer {
    pub text: String,
    pub session: Option<String>,
    pub usage: Usage,
    /// Set when the worker itself could not work, which says nothing about the task.
    pub broken: Option<String>,
}

pub fn parse(format: Format, out: &proc::Output) -> Answer {
    let mut a = match format {
        Format::Claude => parse_claude(&out.stdout),
        Format::Copilot => parse_copilot(&out.stdout),
        Format::Text => Answer { text: out.stdout.trim().to_owned(), ..Answer::default() },
    };
    if a.broken.is_none() && !out.ok() {
        a.broken = Some(format!("exit code {}: {}", out.code, crate::gate::error_lines(out)));
    } else if a.broken.is_none() && a.text.is_empty() {
        a.broken = Some("no answer".into());
    }
    a
}

fn text(v: &Value) -> Option<String> {
    v.as_str().map(String::from)
}

fn parse_claude(stdout: &str) -> Answer {
    let Ok(v) = serde_json::from_str::<Value>(stdout.trim()) else {
        return Answer { broken: Some(format!("unreadable answer: {}", crate::gate::clip(stdout.trim(), 300))), ..Answer::default() };
    };
    let v = match &v {
        Value::Array(all) => all.last().unwrap_or(&Value::Null),
        v => v,
    };
    let n = |key: &str| v["usage"][key].as_i64().unwrap_or(0);
    let answer = text(&v["result"]).unwrap_or_default();
    Answer {
        broken: v["is_error"].as_bool().unwrap_or(false).then(|| answer.clone()),
        text: answer,
        session: text(&v["session_id"]),
        usage: Usage {
            tokens_in: n("input_tokens") + n("cache_creation_input_tokens"),
            tokens_cached: n("cache_read_input_tokens"),
            tokens_out: n("output_tokens"),
            cost_usd: v["total_cost_usd"].as_f64().unwrap_or(0.0),
        },
    }
}

fn parse_copilot(stdout: &str) -> Answer {
    let mut a = Answer::default();
    for v in stdout.lines().filter_map(|l| serde_json::from_str::<Value>(l).ok()) {
        match v["type"].as_str() {
            Some("assistant.message") => {
                if let Some(t) = text(&v["data"]["content"]).filter(|t| !t.is_empty()) {
                    a.text = t;
                }
                a.usage.tokens_out += v["data"]["outputTokens"].as_i64().unwrap_or(0);
            }
            Some("session.error") => a.broken = text(&v["data"]["message"]),
            Some("result") => a.session = text(&v["sessionId"]),
            _ => {}
        }
    }
    a
}

pub async fn run(w: &Worker, kind: Kind, dir: &Path, prompt: &str, session: Option<&str>) -> Result<Answer> {
    let mut argv = resolve(&w.argv)?;
    argv.extend_from_slice(w.extra(kind).with_context(|| format!("{} takes no such tasks", w.name))?);
    if let Some(id) = session {
        argv.extend(w.resume.iter().map(|a| a.replace("{session}", id)));
    }
    let out = proc::run(&argv, dir, &[], prompt, Duration::from_secs(w.timeout_s)).await?;
    Ok(parse(w.format, &out))
}
