//! Turns long output into the few lines that matter, and work into a receipt.

use crate::proc::Output;

const MAX_LINES: usize = 40;
const MAX_BYTES: usize = 3000;

/// Cuts at a character boundary.
pub fn clip(text: &str, max: usize) -> &str {
    if text.len() <= max {
        return text;
    }
    let mut end = max;
    while !text.is_char_boundary(end) {
        end -= 1;
    }
    &text[..end]
}

/// Drops terminal colours and other control characters.
pub fn plain(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    let mut chars = text.chars().peekable();
    while let Some(c) = chars.next() {
        if c == '\u{1b}' {
            if chars.next_if_eq(&'[').is_some() {
                while chars.next().is_some_and(|c| !('@'..='~').contains(&c)) {}
            }
        } else if c == '\n' || c == '\t' || !c.is_control() {
            out.push(c);
        }
    }
    out
}

fn tells(line: &str) -> bool {
    let l = line.to_lowercase();
    ["error", "fail", "panic", "assert", "expected", "exception", "undefined", "cannot", "not found", "traceback"]
        .iter()
        .any(|w| l.contains(w))
}

/// The lines around each error, or else the end of the output.
pub fn error_lines(out: &Output) -> String {
    let text = plain(&format!("{}\n{}", out.stdout, out.stderr));
    let lines: Vec<&str> = text.lines().map(str::trim_end).filter(|l| !l.is_empty()).collect();
    let mut keep = vec![false; lines.len()];
    for (i, line) in lines.iter().enumerate() {
        if tells(line) {
            for k in &mut keep[i.saturating_sub(1)..(i + 4).min(lines.len())] {
                *k = true;
            }
        }
    }
    if !keep.contains(&true) {
        let from = lines.len().saturating_sub(MAX_LINES);
        keep[from..].fill(true);
    }
    let mut result = String::new();
    for (line, _) in lines.iter().zip(keep).filter(|(_, k)| *k).take(MAX_LINES) {
        result.push_str(clip(line, 300));
        result.push('\n');
    }
    clip(&result, MAX_BYTES).trim_end().to_owned()
}

/// What a worker says about its own work, from the marked lines at the end of its answer.
#[derive(Debug, Default, PartialEq)]
pub struct Report {
    pub summary: String,
    pub risks: String,
    pub untested: String,
}

pub fn report(answer: &str) -> Report {
    let text = plain(answer);
    let field = |name: &str| {
        text.lines()
            .rev()
            .find_map(|l| l.trim_start_matches(['*', '#', '-', ' ']).strip_prefix(name))
            .map(|v| clip(v.trim_matches(['*', ' ']), 400).to_owned())
            .filter(|v| !v.eq_ignore_ascii_case("none") && !v.eq_ignore_ascii_case("none."))
            .unwrap_or_default()
    };
    let mut r = Report { summary: field("SUMMARY:"), risks: field("RISKS:"), untested: field("UNTESTED:") };
    if r.summary.is_empty() {
        let last = text.lines().rev().find(|l| !l.trim().is_empty()).unwrap_or("no summary");
        r.summary = clip(last.trim(), 400).to_owned();
    }
    r
}

#[derive(Debug, Default)]
pub struct Receipt {
    pub worker: String,
    pub tries: u32,
    pub files: Vec<String>,
    pub added: u64,
    pub removed: u64,
    pub check: Option<String>,
    pub report: Report,
}

impl std::fmt::Display for Receipt {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}, {} {}", self.worker, self.tries, if self.tries == 1 { "try" } else { "tries" })?;
        if !self.files.is_empty() {
            write!(f, "; +{} -{} in {}", self.added, self.removed, self.files[..self.files.len().min(8)].join(", "))?;
            if self.files.len() > 8 {
                write!(f, " and {} more", self.files.len() - 8)?;
            }
        }
        match &self.check {
            Some(c) => write!(f, "; check {c} passed")?,
            None => write!(f, "; not checked")?,
        }
        write!(f, "\nsummary: {}", self.report.summary)?;
        if !self.report.risks.is_empty() {
            write!(f, "\nrisks: {}", self.report.risks)?;
        }
        if !self.report.untested.is_empty() {
            write!(f, "\nuntested: {}", self.report.untested)?;
        }
        Ok(())
    }
}
