//! Chooses the cheapest worker that is likely to pass.

use std::collections::HashMap;

use crate::plan::{Kind, Level};
use crate::store::{Record, Task};
use crate::worker::Worker;

/// Failures at one tier before the task moves up.
pub const TRIES_PER_TIER: u32 = 2;
/// Judged runs before a pass rate counts, and the lowest rate that is worth another try.
const ENOUGH_RUNS: u32 = 5;
const LOWEST_RATE: f64 = 0.4;

fn first_tier(level: Level) -> u8 {
    match level {
        Level::Trivial | Level::Easy => 1,
        Level::Medium => 2,
        Level::Hard => 3,
    }
}

fn name(v: impl serde::Serialize) -> String {
    serde_json::to_value(v).ok().and_then(|v| v.as_str().map(String::from)).unwrap_or_default()
}

/// The share of passed runs, or a neutral guess while there are few.
fn rate(records: &[Record], worker: &str, kind: Kind, level: Level) -> f64 {
    let (kind, level) = (name(kind), name(level));
    match records.iter().find(|r| r.worker == worker && r.kind == kind && r.level == level) {
        Some(r) if r.runs >= ENOUGH_RUNS => f64::from(r.passed) / f64::from(r.runs),
        _ => 0.7,
    }
}

#[derive(Debug, PartialEq)]
pub enum Choice<'a> {
    Use(&'a Worker),
    /// A fitting worker exists, but all of them are busy.
    Wait,
    /// No installed worker takes this kind of task.
    Nobody,
}

/// `workers` are those that can start now or later; `busy` counts their running tasks.
pub fn choose<'a>(task: &Task, workers: &'a [Worker], busy: &HashMap<String, usize>, records: &[Record]) -> Choice<'a> {
    let able: Vec<&Worker> =
        workers.iter().filter(|w| w.extra(task.kind).is_some() && task.pin.as_ref().is_none_or(|p| *p == w.name)).collect();
    let Some(top) = able.iter().map(|w| w.tier).max() else { return Choice::Nobody };
    let steps = u8::try_from(task.failures / TRIES_PER_TIER).unwrap_or(u8::MAX);
    let want = first_tier(task.level).saturating_add(steps).min(top);

    let rated = |w: &Worker| rate(records, &w.name, task.kind, task.level);
    let mut fit: Vec<&Worker> = able.iter().copied().filter(|w| w.tier >= want && rated(w) >= LOWEST_RATE).collect();
    if fit.is_empty() {
        fit = able.into_iter().filter(|w| w.tier == top).collect();
    }
    let tier = fit.iter().map(|w| w.tier).min().unwrap_or(top);
    fit.retain(|w| w.tier == tier);

    // Staying with the same worker keeps its session, and with it what it has read.
    let load = |w: &Worker| busy.get(&w.name).copied().unwrap_or(0);
    fit.retain(|w| load(w) < w.parallel);
    fit.into_iter()
        .max_by(|a, b| {
            let same = |w: &Worker| task.worker.as_deref() == Some(w.name.as_str());
            same(a).cmp(&same(b)).then(rated(a).total_cmp(&rated(b))).then((load(b) * a.parallel).cmp(&(load(a) * b.parallel)))
        })
        .map_or(Choice::Wait, Choice::Use)
}
