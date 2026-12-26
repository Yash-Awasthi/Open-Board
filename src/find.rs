//! Finds code by name and returns the definition itself, so that nobody has to
//! read whole files. It asks `git grep`, which is fast and never out of date.

use std::fmt::Write;
use std::path::Path;
use std::time::Duration;

use anyhow::{Result, bail};

use crate::{gate, plan, proc};

const MAX_DEFINITIONS: usize = 4;
const MAX_BLOCK: usize = 80;
const MAX_USES: usize = 25;

const DEFINES: &[&str] = &[
    "fn",
    "func",
    "def",
    "class",
    "struct",
    "enum",
    "trait",
    "interface",
    "type",
    "impl",
    "function",
    "const",
    "static",
    "let",
    "var",
    "module",
    "mod",
    "record",
    "macro_rules!",
    "namespace",
    "object",
    "protocol",
    "extension",
    "sub",
];

/// Whether `line` introduces `name`, rather than using it.
fn defines(line: &str, name: &str) -> bool {
    let Some(at) = line.find(name) else { return false };
    let after = line[at + name.len()..].chars().next();
    if after.is_some_and(|c| c.is_alphanumeric() || c == '_') {
        return false;
    }
    let mut before = line[..at].trim_end();
    // A Go method: func (r *Receiver) Name
    if let Some(open) = before.rfind('(').filter(|_| before.ends_with(')')) {
        before = before[..open].trim_end();
    }
    before.rsplit(|c: char| c.is_whitespace()).next().is_some_and(|w| DEFINES.contains(&w))
}

fn indent(line: &str) -> usize {
    line.len() - line.trim_start().len()
}

/// The end of the block that starts at `from`: the last line before the text
/// returns to its indentation, and the closing line if there is one.
fn block_end(lines: &[&str], from: usize) -> usize {
    let level = indent(lines[from]);
    let mut end = from;
    for (i, line) in lines.iter().enumerate().skip(from + 1).take(MAX_BLOCK - 1) {
        if line.trim().is_empty() {
            continue;
        }
        if indent(line) > level {
            end = i;
            continue;
        }
        // Closing brackets, and the end of a parameter list, still belong to it.
        if line.trim_start().starts_with(['}', ')', ']', '{']) || line.trim() == "end" {
            end = i;
            if !line.trim_end().ends_with(['{', ':', '(']) {
                break;
            }
            continue;
        }
        break;
    }
    end
}

pub async fn find(repo: &Path, name: &str, under: Option<&str>) -> Result<String> {
    let name = name.trim();
    if name.is_empty() || name.contains('\n') {
        bail!("give one name or piece of text to find");
    }
    let under = under.map(plan::clean_path).transpose()?.unwrap_or_else(|| ".".into());
    let argv = ["git", "grep", "-n", "-I", "-F", "-z", "--untracked", "-e", name, "--", &format!(":(literal){under}")].map(String::from);
    let out = proc::run(&argv, repo, &[], "", Duration::from_secs(30)).await?;
    match out.code {
        0 => {}
        1 => return Ok(format!("nothing contains {name:?}")),
        _ => bail!("git grep: {}", out.stderr.trim()),
    }
    let hits: Vec<(&str, usize, &str)> = out
        .stdout
        .lines()
        .filter_map(|l| {
            let mut parts = l.splitn(3, '\0');
            Some((parts.next()?, parts.next()?.parse().ok()?, parts.next()?))
        })
        .collect();

    let (definitions, uses): (Vec<_>, Vec<_>) = hits.into_iter().partition(|(_, _, line)| defines(line, name));
    let mut text = String::new();
    for (path, at, _) in definitions.iter().take(MAX_DEFINITIONS) {
        // The file may have changed since the search.
        let Ok(content) = std::fs::read_to_string(repo.join(path)) else { continue };
        let lines: Vec<&str> = content.lines().collect();
        if *at == 0 || *at > lines.len() {
            continue;
        }
        let end = block_end(&lines, at - 1);
        writeln!(text, "{path}:{at}-{}", end + 1)?;
        for line in &lines[at - 1..=end] {
            writeln!(text, "{}", gate::clip(line, 300))?;
        }
        text.push('\n');
    }
    if definitions.len() > MAX_DEFINITIONS {
        text.push_str("more definitions:\n");
        for (path, at, line) in definitions.iter().skip(MAX_DEFINITIONS).take(MAX_USES) {
            writeln!(text, "{path}:{at} {}", gate::clip(line.trim(), 120))?;
        }
    }
    if !uses.is_empty() {
        writeln!(text, "used in {} places:", uses.len())?;
        for (path, at, line) in uses.iter().take(MAX_USES) {
            writeln!(text, "{path}:{at} {}", gate::clip(line.trim(), 120))?;
        }
    }
    Ok(text.trim_end().to_owned())
}
