//! Tests of the parts, and of whole plans run by a stand-in worker.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::Arc;
use std::sync::atomic::{AtomicU32, Ordering};
use std::time::{Duration, Instant};

use serde_json::{Value, json};

use crate::mcp::{self, Caller};
use crate::plan::{self, Kind, Level, TaskSpec};
use crate::proc::Output;
use crate::route::{self, Choice};
use crate::sched::Board;
use crate::store::{Record, Store, Task, Usage};
use crate::tunnel::{Tunnel, quick_address};
use crate::worker::{self, Format, Worker};
use crate::{find, gate, http, install};

// Helpers

struct Temp(PathBuf);

impl Temp {
    fn new() -> Self {
        static NEXT: AtomicU32 = AtomicU32::new(0);
        let n = NEXT.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("ob-test-{}-{n}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        Self(dir)
    }
}

impl Drop for Temp {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

fn git(dir: &Path, args: &[&str]) -> String {
    let out = Command::new("git").args(args).current_dir(dir).output().unwrap();
    assert!(out.status.success(), "git {args:?}: {}", String::from_utf8_lossy(&out.stderr));
    String::from_utf8(out.stdout).unwrap().trim().to_owned()
}

fn spec(key: &str, goal: &str, files: &[&str], after: &[&str]) -> TaskSpec {
    TaskSpec {
        key: key.into(),
        goal: goal.into(),
        kind: Kind::Code,
        level: Level::Easy,
        files: files.iter().map(|s| s.to_string()).collect(),
        after: after.iter().map(|s| s.to_string()).collect(),
        check: None,
        worker: None,
    }
}

fn output(code: i32, stdout: &str) -> Output {
    Output { code, stdout: stdout.into(), stderr: String::new(), timed_out: false }
}

/// This test program, told to run one of the ignored functions below.
fn myself(function: &str) -> Vec<String> {
    let exe = std::env::current_exe().unwrap().to_str().unwrap().to_owned();
    vec![exe, format!("tests::{function}"), "--exact".into(), "--ignored".into(), "--nocapture".into()]
}

fn stand_in_worker(name: &str, tier: u8) -> Worker {
    Worker {
        name: name.into(),
        tier,
        argv: myself("stand_in"),
        format: Format::Text,
        code: Some(vec![]),
        read: Some(vec![]),
        research: None,
        resume: vec![],
        parallel: 4,
        timeout_s: 60,
    }
}

/// Not a test. Does what the lines of its task say.
#[test]
#[ignore = "a program that other tests start"]
fn stand_in() {
    let task = std::io::read_to_string(std::io::stdin()).unwrap();
    let again = task.contains("was not accepted");
    for line in task.lines() {
        let mut w = line.splitn(3, ' ');
        match (w.next(), w.next(), w.next()) {
            (Some("WRITE"), Some(path), Some(text)) if !again => std::fs::write(path, text).unwrap(),
            (Some("LATER"), Some(path), Some(text)) if again => std::fs::write(path, text).unwrap(),
            (Some("REMOVE"), Some(path), _) if again => std::fs::remove_file(path).unwrap(),
            (Some("SLEEP"), Some(ms), _) if !again => std::thread::sleep(Duration::from_millis(ms.parse().unwrap())),
            (Some("CRASH"), ..) => std::process::exit(7),
            _ => {}
        }
    }
    println!("\nSUMMARY: did the work\nRISKS: none\nUNTESTED: nothing");
}

/// Not a test. The check fails on BAD text, and on x.txt beside y.txt unless y is fine with it.
#[test]
#[ignore = "a program that other tests start"]
fn check() {
    let read = |p: &str| std::fs::read_to_string(p).unwrap_or_default();
    for name in ["a.txt", "b.txt"] {
        assert!(!read(name).contains("BAD"), "error: {name} is BAD");
    }
    let clash = Path::new("x.txt").exists() && Path::new("y.txt").exists() && !read("y.txt").contains("fine");
    assert!(!clash, "error: x and y do not go together");
}

struct Setup {
    board: Arc<Board>,
    repo: PathBuf,
    start: String,
    temp: Temp,
}

impl Setup {
    fn new(workers: Vec<Worker>) -> Self {
        let temp = Temp::new();
        let repo = temp.0.join("repo");
        std::fs::create_dir_all(&repo).unwrap();
        git(&repo, &["init", "-q", "-b", "main"]);
        for (k, v) in [("user.name", "Test"), ("user.email", "test@example.com"), ("commit.gpgsign", "false"), ("core.autocrlf", "false")] {
            git(&repo, &["config", k, v]);
        }
        std::fs::write(repo.join("a.txt"), "first").unwrap();
        git(&repo, &["add", "-A"]);
        git(&repo, &["commit", "-q", "-m", "start"]);
        let start = git(&repo, &["rev-parse", "HEAD"]);
        let store = Store::open(&temp.0.join("board")).unwrap();
        let r = store.add_repo(&repo, "demo").unwrap();
        store.set_command(r.id, "test", &myself("check"), 60).unwrap();
        let board = Board::new(temp.0.join("board"), store, workers).unwrap();
        Self { board, repo, start, temp }
    }

    fn go(&self) {
        tokio::spawn(Arc::clone(&self.board).run());
    }

    async fn submit(&self, tasks: Vec<TaskSpec>) -> i64 {
        self.board.submit("demo", "a plan", "lead", None, tasks).await.unwrap()
    }

    async fn end(&self, plan: i64) -> Vec<Task> {
        let mut changes = self.board.watch();
        tokio::time::timeout(Duration::from_secs(60), async {
            while self.board.with(|s| s.plan(plan)).unwrap().state == "open" {
                changes.changed().await.unwrap();
            }
        })
        .await
        .expect("the plan did not end");
        self.board.with(|s| s.tasks(plan)).unwrap()
    }

    /// The user's own branch and files must look as they did at the start.
    fn assert_untouched(&self) {
        assert_eq!(git(&self.repo, &["rev-parse", "HEAD"]), self.start);
        assert_eq!(git(&self.repo, &["symbolic-ref", "--short", "HEAD"]), "main");
        assert_eq!(git(&self.repo, &["status", "--porcelain"]), "");
    }

    fn show(&self, plan: i64, file: &str) -> String {
        git(&self.repo, &["show", &format!("ob/plan-{plan}:{file}")])
    }
}

fn checked(mut t: TaskSpec) -> TaskSpec {
    t.check = Some("test".into());
    t
}

// Plans

#[test]
fn a_plan_is_checked_as_a_whole() {
    let bad: &[(&str, Vec<TaskSpec>)] = &[
        ("1 to 200 tasks", vec![]),
        ("used twice", vec![spec("a", "x", &[], &[]), spec("a", "y", &[], &[])]),
        ("unknown task", vec![spec("a", "x", &[], &["b"])]),
        ("wait on each other: a, b", vec![spec("a", "x", &[], &["b"]), spec("b", "x", &[], &["a"]), spec("c", "x", &[], &[])]),
        ("wait on each other", vec![spec("a", "x", &[], &["a"])]),
        ("no goal", vec![spec("a", " ", &[], &[])]),
        ("task key", vec![spec("a/../b", "x", &[], &[])]),
        ("leaves the repository", vec![spec("a", "x", &["src/../../b"], &[])]),
        ("not a path inside", vec![spec("a", "x", &["C:\\Windows"], &[])]),
        ("not a path inside", vec![spec("a", "x", &["/etc/passwd"], &[])]),
        ("inside .git", vec![spec("a", "x", &["sub/.GIT/config"], &[])]),
        ("must name its command", vec![TaskSpec { kind: Kind::Command, ..spec("a", "x", &[], &[]) }]),
    ];
    for (want, tasks) in bad {
        let got = plan::validate(&mut tasks.clone()).unwrap_err().to_string();
        assert!(got.contains(want), "{got:?} should contain {want:?}");
    }
}

#[test]
fn longer_chains_count_more() {
    let mut tasks =
        vec![spec("end", "x", &[], &["mid"]), spec("mid", "x", &[], &["top"]), spec("top", "x", &[], &[]), spec("lone", "x", &[], &[])];
    assert_eq!(plan::validate(&mut tasks).unwrap(), [1, 2, 3, 1]);
}

#[test]
fn writers_collide_on_shared_paths() {
    let cases = [
        (vec!["src"], vec!["src/a.rs"], true),
        (vec!["src/a.rs"], vec!["SRC/A.rs"], true),
        (vec!["src/a"], vec!["src/ab"], false),
        (vec!["."], vec!["b"], true),
        (vec![], vec!["b"], true),
        (vec!["a", "b"], vec!["c", "d"], false),
    ];
    for (a, b, want) in cases {
        let own = |v: &[&str]| v.iter().map(|s| s.to_string()).collect::<Vec<_>>();
        assert_eq!(plan::collide(&own(&a), &own(&b)), want, "{a:?} and {b:?}");
        assert_eq!(plan::collide(&own(&b), &own(&a)), want, "{b:?} and {a:?}");
    }
}

// Store

fn stored(tasks: &mut [TaskSpec]) -> (Store, i64) {
    let mut s = Store::memory();
    let repo = s.add_repo(Path::new("/r"), "r").unwrap().id;
    let chain = plan::validate(tasks).unwrap();
    let plan = s.add_plan(repo, "g", "me", "base", None, tasks, &chain).unwrap();
    (s, plan)
}

fn keys(tasks: &[Task]) -> Vec<&str> {
    tasks.iter().map(|t| t.key.as_str()).collect()
}

#[test]
fn only_unblocked_tasks_are_ready_and_long_chains_go_first() {
    let (mut s, _) = stored(&mut [spec("lone", "x", &[], &[]), spec("top", "x", &[], &[]), spec("end", "x", &[], &["top"])]);
    let ready = s.ready().unwrap();
    assert_eq!(keys(&ready), ["top", "lone"]);
    assert!(s.take(ready[0].id, "w").unwrap());
    assert!(!s.take(ready[0].id, "other").unwrap(), "a task is taken once");
    assert_eq!(keys(&s.ready().unwrap()), ["lone"]);
    s.finish(ready[0].id, true, "ok").unwrap();
    assert_eq!(keys(&s.ready().unwrap()), ["lone", "end"]);
}

#[test]
fn a_failure_skips_all_that_waits_on_it_and_nothing_else() {
    let (mut s, plan) =
        stored(&mut [spec("a", "x", &[], &[]), spec("b", "x", &[], &["a"]), spec("c", "x", &[], &["b"]), spec("other", "x", &[], &[])]);
    let id = s.tasks(plan).unwrap()[0].id;
    s.take(id, "w").unwrap();
    s.finish(id, false, "broke").unwrap();
    let states: Vec<_> = s.tasks(plan).unwrap().into_iter().map(|t| t.state).collect();
    assert_eq!(states, ["failed", "skipped", "skipped", "queued"]);
    assert_eq!(s.plan(plan).unwrap().state, "open");
    let other = s.ready().unwrap()[0].id;
    s.take(other, "w").unwrap();
    s.finish(other, true, "ok").unwrap();
    assert_eq!(s.plan(plan).unwrap().state, "failed");
}

#[test]
fn a_cancelled_task_cannot_finish() {
    let (mut s, plan) = stored(&mut [spec("a", "x", &[], &[])]);
    let id = s.ready().unwrap()[0].id;
    s.take(id, "w").unwrap();
    assert_eq!(s.cancel_plan(plan).unwrap(), [id]);
    assert!(!s.finish(id, true, "late").unwrap());
    assert!(!s.retry(id, true, None, "late").unwrap());
    assert_eq!(s.task(id).unwrap().state, "cancelled");
}

#[test]
fn a_restart_puts_running_work_back_without_blame() {
    let (s, _) = stored(&mut [spec("a", "x", &[], &[])]);
    let id = s.ready().unwrap()[0].id;
    s.take(id, "w").unwrap();
    s.start_run(id, "w").unwrap();
    assert_eq!(s.recover().unwrap(), 1);
    assert_eq!(s.ready().unwrap()[0].failures, 0);
    assert!(s.records().unwrap().is_empty(), "a lost run is not a failed one");
}

#[test]
fn research_is_found_again_until_it_is_old() {
    let s = Store::memory();
    s.save_research("What  is\nRust?", "a language", &["https://rust-lang.org".into()], "web:x").unwrap();
    assert_eq!(s.research("what is rust", 60).unwrap().unwrap().answer, "a language");
    assert!(s.research("what is rust", -1).unwrap().is_none());
    assert!(s.research("what is go", 60).unwrap().is_none());
}

// Output and receipts

#[test]
fn only_error_lines_come_back() {
    let noise: String = (0..500).map(|i| format!("compiling part {i}\n")).collect();
    let text = gate::error_lines(&output(1, &format!("{noise}\u{1b}[31merror: no such field\u{1b}[0m\n --> a.rs:3\n{noise}")));
    assert!(text.contains("error: no such field\n --> a.rs:3"), "{text}");
    assert!(text.lines().count() < 8 && !text.contains('\u{1b}'), "{text}");
    let tail = gate::error_lines(&output(1, &noise));
    assert!(tail.ends_with("compiling part 499") && tail.lines().count() == 40);
}

#[test]
fn clipping_keeps_characters_whole() {
    assert_eq!(gate::clip("aé", 2), "a");
    assert_eq!(gate::clip("aé", 3), "aé");
}

#[test]
fn a_report_is_read_from_marked_lines() {
    let r = gate::report("I looked.\n**SUMMARY:** added a flag\n- RISKS: none\nUNTESTED: Windows");
    assert_eq!((r.summary.as_str(), r.risks.as_str(), r.untested.as_str()), ("added a flag", "", "Windows"));
    assert_eq!(gate::report("just text\nlast line\n").summary, "last line");
}

#[test]
fn worker_answers_are_read() {
    let claude = r#"{"type":"result","is_error":false,"result":"done","session_id":"s1","total_cost_usd":0.02,
        "usage":{"input_tokens":3,"cache_creation_input_tokens":10,"cache_read_input_tokens":90,"output_tokens":5}}"#;
    let a = worker::parse(Format::Claude, &output(0, claude));
    assert_eq!((a.text.as_str(), a.session.as_deref(), a.broken), ("done", Some("s1"), None));
    assert_eq!(a.usage, Usage { tokens_in: 13, tokens_cached: 90, tokens_out: 5, cost_usd: 0.02 });

    let login = worker::parse(Format::Claude, &output(1, r#"{"is_error":true,"result":"Not logged in"}"#));
    assert_eq!(login.broken.as_deref(), Some("Not logged in"));

    let copilot = "{\"type\":\"assistant.message\",\"data\":{\"content\":\"hi\",\"outputTokens\":4}}\nnoise\n{\"type\":\"result\",\"sessionId\":\"c1\"}";
    let a = worker::parse(Format::Copilot, &output(0, copilot));
    assert_eq!((a.text.as_str(), a.session.as_deref(), a.usage.tokens_out), ("hi", Some("c1"), 4));

    for (format, out) in [(Format::Text, output(0, " ")), (Format::Claude, output(0, "oops")), (Format::Text, output(3, "half"))] {
        assert!(worker::parse(format, &out).broken.is_some(), "{format:?} {out:?}");
    }
}

#[test]
fn no_built_in_worker_gets_a_shell() {
    for w in worker::defaults() {
        for kind in [Kind::Code, Kind::Read, Kind::Research] {
            let Some(extra) = w.extra(kind) else { continue };
            let all = [w.argv.as_slice(), extra].concat().join(" ").to_lowercase();
            assert!(!all.contains("bash") && !all.contains("allow-all") && !all.contains("bypass"), "{}: {all}", w.name);
            assert!(all.contains("--deny-tool=shell") || all.contains("--tools "), "{}: {all}", w.name);
        }
    }
}

// Routing

fn queued(level: Level, failures: u32, worker: Option<&str>) -> Task {
    let (s, plan) = stored(&mut [TaskSpec { level, ..spec("a", "x", &[], &[]) }]);
    let mut t = s.tasks(plan).unwrap().remove(0);
    t.failures = failures;
    t.worker = worker.map(String::from);
    t
}

#[test]
fn the_cheapest_likely_worker_is_chosen() {
    let workers = [stand_in_worker("small", 1), stand_in_worker("small-2", 1), stand_in_worker("mid", 2), stand_in_worker("big", 3)];
    let poor =
        |w: &str| Record { worker: w.into(), kind: "code".into(), level: "easy".into(), runs: 10, passed: 1, cost_usd: 0.0, seconds: 0 };
    let busy = |list: &[(&str, usize)]| list.iter().map(|(n, c)| (n.to_string(), *c)).collect::<HashMap<_, _>>();
    let cases = [
        ("same worker keeps its session", queued(Level::Easy, 1, Some("small-2")), busy(&[]), vec![], Some("small-2")),
        ("two failures move up", queued(Level::Easy, 2, Some("small")), busy(&[]), vec![], Some("mid")),
        ("never beyond the top", queued(Level::Hard, 4, None), busy(&[]), vec![], Some("big")),
        ("the idle one", queued(Level::Easy, 0, None), busy(&[("small", 3)]), vec![], Some("small-2")),
        ("a poor record is passed over", queued(Level::Easy, 0, None), busy(&[]), vec![poor("small"), poor("small-2")], Some("mid")),
        ("full workers are waited for", queued(Level::Easy, 0, None), busy(&[("small", 4), ("small-2", 4)]), vec![], None),
    ];
    for (what, task, busy, records, want) in cases {
        let got = match route::choose(&task, &workers, &busy, &records) {
            Choice::Use(w) => Some(w.name.as_str()),
            Choice::Wait => None,
            Choice::Nobody => panic!("{what}: nobody"),
        };
        assert_eq!(got, want, "{what}");
    }
    assert_eq!(route::choose(&queued(Level::Easy, 0, None), &[], &HashMap::new(), &[]), Choice::Nobody);
}

// Installing

#[test]
fn installing_keeps_what_is_there_and_can_be_undone() {
    let t = Temp::new();
    let m = install::Machine { home: t.0.join("home"), apps: t.0.join("apps") };
    let write = |p: &Path, s: &str| {
        std::fs::create_dir_all(p.parent().unwrap()).unwrap();
        std::fs::write(p, s).unwrap();
    };
    let claude = m.home.join(".claude.json");
    write(&claude, r#"{"z": 1, "mcpServers": {"other": {"command": "x"}}, "a": 2}"#);
    assert_eq!(install::apply(&m, "claude-code", "C:\\ob.exe", false, false).unwrap().as_ref(), Some(&claude));
    assert_eq!(install::apply(&m, "claude-code", "C:\\ob.exe", false, false).unwrap(), None, "a second time changes nothing");
    let v: Value = serde_json::from_str(&std::fs::read_to_string(&claude).unwrap()).unwrap();
    assert_eq!(v["mcpServers"]["open-board"], json!({"command": "C:\\ob.exe", "args": ["mcp", "--as", "claude-code"]}));
    assert_eq!(v["mcpServers"]["other"]["command"], "x");
    assert_eq!(v.as_object().unwrap().keys().collect::<Vec<_>>(), ["z", "mcpServers", "a"]);
    install::apply(&m, "claude-code", "", true, false).unwrap();
    assert!(!std::fs::read_to_string(&claude).unwrap().contains("open-board"));

    let codex = m.home.join(".codex/config.toml");
    let before = "model = \"x\" # keep\n\n[mcp_servers.other]\ncommand = \"y\"\n";
    write(&codex, &format!("{before}\n[mcp_servers.\"open-board\"]\ncommand = \"old\"\n[mcp_servers.open-board.env]\nA = \"1\"\n"));
    install::apply(&m, "codex", "C:\\ob.exe", false, false).unwrap();
    let text = std::fs::read_to_string(&codex).unwrap();
    assert_eq!(text, format!("{before}\n[mcp_servers.open-board]\ncommand = \"C:\\\\ob.exe\"\nargs = [\"mcp\",\"--as\",\"codex\"]\n"));

    let zed = m.apps.join("Zed/settings.json");
    write(&zed, "{ // mine\n}");
    assert!(install::apply(&m, "zed", "ob", false, false).is_err());
    assert_eq!(std::fs::read_to_string(&zed).unwrap(), "{ // mine\n}", "a file with comments is left alone");

    install::apply(&m, "cursor", "ob", false, true).unwrap();
    assert!(!m.home.join(".cursor").exists(), "a dry run writes nothing");
}

// Processes

#[tokio::test]
async fn a_program_that_runs_too_long_is_stopped() {
    let begun = Instant::now();
    let out = crate::proc::run(&myself("stand_in"), &std::env::temp_dir(), &[], "SLEEP 30000", Duration::from_millis(500)).await.unwrap();
    assert!(out.timed_out && !out.ok());
    assert!(begun.elapsed() < Duration::from_secs(15));
}

// Whole plans

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn tasks_run_side_by_side_and_merge_away_from_the_users_branch() {
    let s = Setup::new(vec![stand_in_worker("w", 1)]);
    let tasks: Vec<_> = ["p", "q", "r"]
        .iter()
        .map(|k| spec(k, &format!("SLEEP 1500\nWRITE {k}.txt made"), &[&format!("{k}.txt")], &[]))
        .chain([spec("last", "WRITE last.txt made", &["last.txt"], &["p", "q", "r"])])
        .collect();
    s.go();
    let plan = s.submit(tasks).await;
    let mut most = 0;
    let mut changes = s.board.watch();
    while s.board.with(|b| b.plan(plan)).unwrap().state == "open" {
        most = most.max(s.board.with(|b| b.running()).unwrap().len());
        let _ = tokio::time::timeout(Duration::from_millis(100), changes.changed()).await;
    }
    let done = s.end(plan).await;
    assert!(done.iter().all(|t| t.state == "done"), "{done:#?}");
    assert_eq!(most, 3, "the three independent tasks run at once");
    for f in ["p.txt", "q.txt", "r.txt", "last.txt"] {
        assert_eq!(s.show(plan, f), "made");
    }
    s.assert_untouched();
    let diff =
        mcp::call(&s.board, &Caller::Local("lead".into()), "plan_show", json!({"plan": plan, "task": "q", "diff": true})).await.unwrap();
    assert!(diff.contains("+++ b/q.txt") && !diff.contains("p.txt"), "{diff}");
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn failed_work_goes_back_with_its_errors_and_then_up() {
    let s = Setup::new(vec![stand_in_worker("small", 1), stand_in_worker("big", 2)]);
    s.go();
    let plan = s
        .submit(vec![
            checked(spec("fixed", "WRITE a.txt BAD\nLATER a.txt good", &["a.txt"], &[])),
            checked(spec("hopeless", "WRITE b.txt BAD\nLATER b.txt BAD again", &["b.txt"], &[])),
            spec("outside", "WRITE other.txt x\nREMOVE other.txt\nLATER c.txt y", &["c.txt"], &[]),
            spec("idle", "nothing to do", &["d.txt"], &[]),
            spec("after", "WRITE e.txt x", &["e.txt"], &["hopeless"]),
        ])
        .await;
    let t = s.end(plan).await;
    let by = |k: &str| t.iter().find(|t| t.key == k).unwrap();
    assert_eq!((by("fixed").state.as_str(), by("fixed").failures), ("done", 1));
    assert_eq!(by("outside").state, "done", "{:?}", by("outside"));
    assert_eq!((by("hopeless").state.as_str(), by("hopeless").worker.as_deref()), ("failed", Some("big")));
    assert!(by("hopeless").receipt.as_deref().unwrap().contains("b.txt is BAD"), "{:?}", by("hopeless").receipt);
    assert!(by("idle").receipt.as_deref().unwrap().contains("No file was changed"));
    assert_eq!(by("after").state, "skipped");
    assert_eq!(s.show(plan, "a.txt"), "good");
    let files = git(&s.repo, &["ls-tree", "--name-only", &format!("ob/plan-{plan}")]);
    assert_eq!(files, "a.txt\nc.txt", "nothing that failed is merged");
    s.assert_untouched();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn work_that_fails_only_together_is_caught_after_the_merge() {
    let s = Setup::new(vec![stand_in_worker("w", 1)]);
    s.go();
    let plan = s
        .submit(vec![
            checked(spec("x", "WRITE x.txt 1", &["x.txt"], &[])),
            checked(spec("y", "SLEEP 3000\nWRITE y.txt 1\nLATER y.txt fine", &["y.txt"], &[])),
        ])
        .await;
    let t = s.end(plan).await;
    assert!(t.iter().all(|t| t.state == "done"), "{t:#?}");
    assert_eq!(t[1].failures, 1);
    assert_eq!(s.show(plan, "y.txt"), "fine");
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_worker_cannot_point_git_elsewhere() {
    let s = Setup::new(vec![stand_in_worker("w", 1)]);
    s.go();
    let plan = s.submit(vec![spec("a", "WRITE .git gitdir: elsewhere", &[], &[])]).await;
    let t = s.end(plan).await;
    assert_eq!(t[0].state, "failed");
    assert!(t[0].receipt.as_deref().unwrap().contains(".git file"), "{:?}", t[0].receipt);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_merge_that_nobody_accepted_is_dropped() {
    let s = Setup::new(vec![stand_in_worker("w", 1)]);
    let plan = s.submit(vec![spec("a", "WRITE a.txt x", &["a.txt"], &[])]).await;
    // What a stop between merge and check leaves behind.
    let tree = s.temp.0.join(format!("board/trees/plan-{plan}"));
    git(&s.repo, &["worktree", "add", "-q", "-b", &format!("ob/plan-{plan}"), tree.to_str().unwrap(), &s.start]);
    std::fs::write(tree.join("stray.txt"), "x").unwrap();
    git(&tree, &["add", "-A"]);
    git(&tree, &["commit", "-q", "-m", "stray"]);
    s.go();
    assert_eq!(s.end(plan).await[0].state, "done");
    assert_eq!(git(&s.repo, &["ls-tree", "--name-only", &format!("ob/plan-{plan}")]), "a.txt");
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn cancelling_stops_workers_and_removes_their_folders() {
    let s = Setup::new(vec![stand_in_worker("w", 1)]);
    s.go();
    let plan = s.submit(vec![spec("a", "SLEEP 60000\nWRITE a.txt x", &["a.txt"], &[])]).await;
    let trees = s.temp.0.join("board/trees");
    let begun = Instant::now();
    while !trees.join("task-1").exists() {
        assert!(begun.elapsed() < Duration::from_secs(30));
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    tokio::time::sleep(Duration::from_millis(500)).await;
    let begun = Instant::now();
    assert_eq!(s.board.cancel(plan).await.unwrap(), 1);
    assert!(begun.elapsed() < Duration::from_secs(20));
    assert_eq!(s.end(plan).await[0].state, "cancelled");
    assert_eq!(std::fs::read_dir(&trees).unwrap().count(), 0);
    s.assert_untouched();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_worker_that_cannot_work_rests_and_the_task_is_not_blamed() {
    let s = Setup::new(vec![stand_in_worker("w", 1)]);
    s.go();
    let plan = s.submit(vec![spec("a", "CRASH now", &["a.txt"], &[])]).await;
    let begun = Instant::now();
    while s.board.worker_states()[0].1 != "resting after an error" {
        assert!(begun.elapsed() < Duration::from_secs(30));
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    tokio::time::sleep(Duration::from_millis(300)).await;
    let t = s.board.with(|b| b.tasks(plan)).unwrap().remove(0);
    assert_eq!((t.state.as_str(), t.failures), ("queued", 0));
    s.board.cancel(plan).await.unwrap();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_spent_budget_starts_nothing_more() {
    let s = Setup::new(vec![stand_in_worker("w", 1)]);
    let plan = s.board.submit("demo", "g", "lead", Some(0.5), vec![spec("a", "WRITE a.txt x", &["a.txt"], &[])]).await.unwrap();
    s.board.with(|b| {
        let run = b.start_run(b.tasks(plan).unwrap()[0].id, "w").unwrap();
        b.end_run(run, "failed", Usage { cost_usd: 0.6, ..Usage::default() }).unwrap();
    });
    s.go();
    let t = s.end(plan).await;
    assert_eq!(t[0].state, "failed");
    assert!(t[0].receipt.as_deref().unwrap().contains("budget"));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn websites_answer_research_and_start_no_work() {
    let s = Setup::new(vec![]);
    s.board.saw_web();
    s.go();
    let question = || TaskSpec { kind: Kind::Research, ..spec("ask", "What is new in Rust?", &[], &[]) };
    let plan = s.submit(vec![question()]).await;
    let web = Caller::Web("chatgpt".into());
    let taken = mcp::call(&s.board, &web, "research_next", json!({})).await.unwrap();
    assert!(taken.contains("What is new in Rust?"), "{taken}");
    let id: i64 = taken.trim_start_matches("task ").split(':').next().unwrap().parse().unwrap();
    let answer = json!({"task": id, "answer": "Much. See https://blog.rust-lang.org/."});
    assert!(mcp::call(&s.board, &Caller::Web("other".into()), "research_answer", answer.clone()).await.is_err());
    mcp::call(&s.board, &web, "research_answer", answer).await.unwrap();
    assert!(s.end(plan).await[0].receipt.as_deref().unwrap().contains("not verified"));

    let again = s.submit(vec![question()]).await;
    assert!(s.end(again).await[0].receipt.as_deref().unwrap().contains("known since earlier"), "nobody searches twice");

    for tool in ["plan_run", "plan_show", "plan_cancel", "code_find"] {
        let e = mcp::call(&s.board, &web, tool, json!({"plan": plan})).await.unwrap_err();
        assert!(e.to_string().contains("no tool"), "{tool}: {e}");
    }
}

// Tools and ports

#[tokio::test]
async fn only_known_repositories_and_commands_are_accepted() {
    let s = Setup::new(vec![]);
    let me = Caller::Local("lead".into());
    let run = |repo: &str, check: &str| json!({"repo": repo, "goal": "g", "wait": 0, "tasks": [{"key": "a", "goal": "x", "check": check}]});
    for (given, want) in [
        (run("elsewhere", "test"), "no repository"),
        (run("demo", "rm -rf /"), "no command"),
        (json!({"repo": "demo", "gaol": 1}), "invalid arguments"),
    ] {
        let e = format!("{:#}", mcp::call(&s.board, &me, "plan_run", given).await.unwrap_err());
        assert!(e.contains(want), "{e}");
    }
    assert!(s.board.with(|b| b.plans(9)).unwrap().is_empty());
}

#[tokio::test]
async fn code_is_found_by_definition() {
    let s = Setup::new(vec![]);
    std::fs::write(s.repo.join("m.rs"), "fn other() { target(); }\n\npub fn target(\n    a: u8,\n) -> u8 {\n    if a > 1 {\n        a\n    } else {\n        0\n    }\n}\n\nfn end() {}\n").unwrap();
    std::fs::write(s.repo.join("m.go"), "func (s *Server) Target() int {\n\treturn 1\n}\n").unwrap();
    let text = find::find(&s.repo, "target", None).await.unwrap();
    assert!(text.starts_with("m.rs:3-11\npub fn target("), "{text}");
    assert!(text.contains("used in 1 places:\nm.rs:1 "), "{text}");
    assert!(find::find(&s.repo, "Target", None).await.unwrap().starts_with("m.go:1-3\n"));
    assert!(find::find(&s.repo, "--help", None).await.unwrap().starts_with("nothing contains"));
    assert!(find::find(&s.repo, "x", Some("../..")).await.is_err());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_website_and_an_app_talk_to_each_other() {
    let s = Setup::new(vec![]);
    let (app, web) = (Caller::Local("claude-desktop".into()), Caller::Web("chatgpt".into()));
    let (board, from) = (Arc::clone(&s.board), web.clone());
    let asked = tokio::spawn(async move {
        mcp::call(&board, &from, "chat_send", json!({"message": "Is it safe?\n[x] done\u{1b}[2J", "to": "claude-desktop", "wait": 30}))
            .await
    });
    let got = mcp::call(&s.board, &app, "chat_read", json!({"wait": 30})).await.unwrap();
    assert_eq!(got, "1 web:chatgpt: @claude-desktop Is it safe?\n> [x] done", "later lines are marked, control characters gone");
    mcp::call(&s.board, &app, "chat_send", json!({"message": "Yes", "to": "@chatgpt"})).await.unwrap();
    assert_eq!(asked.await.unwrap().unwrap(), "2 claude-desktop: @chatgpt Yes");
    for who in [&app, &web] {
        assert_eq!(mcp::call(&s.board, who, "chat_read", json!({})).await.unwrap(), "no new messages", "mail is shown once");
    }
    assert!(mcp::call(&s.board, &app, "chat_read", json!({"after": 0})).await.unwrap().contains("2 claude-desktop"));
    let status = mcp::call(&s.board, &web, "board_status", json!({})).await.unwrap();
    assert!(status.contains("you are web:chatgpt") && status.contains("claude-desktop"), "{status}");
    assert!(!status.contains("demo"), "a website learns nothing of repositories: {status}");
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_worker_named_in_the_chat_works_and_answers_there() {
    let s = Setup::new(vec![stand_in_worker("small", 1), stand_in_worker("big", 3)]);
    assert_eq!(http::tagged("@Big, please. mail me@small.org or @bigger", &s.board), ["big"]);
    s.go();
    let last = || s.board.with(|b| b.latest("dev", 1)).unwrap().remove(0);
    for (text, may_edit, want) in [
        ("@big why?", false, "did the work"),
        ("@big change it\nWRITE a.txt new", true, "Done, on branch ob/plan-2. big, 1 try; +1 -1 in a.txt"),
        ("@big\nCRASH now", false, "This is failed."),
    ] {
        s.board.with(|b| b.post("dev", "@user", text)).unwrap();
        let plan = s.board.ask_in_chat("demo", "dev", text, &["big".into()], may_edit).await.unwrap();
        s.end(plan).await;
        let begun = Instant::now();
        while last().author == "@user" {
            assert!(begun.elapsed() < Duration::from_secs(20), "no answer to {text:?}");
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
        assert_eq!(last().author, "@big");
        assert!(last().text.contains(want), "{:?}", last().text);
    }
    assert_eq!(s.board.with(|b| b.latest("dev", 50)).unwrap().len(), 6, "one answer each");
    s.assert_untouched();
}

#[test]
fn a_newcomer_gets_the_latest_messages_only() {
    let s = Store::memory();
    for n in 1..=50 {
        s.post("chat", "a", &n.to_string()).unwrap();
    }
    let first = s.unread("b", "chat", 50).unwrap();
    assert_eq!((first.len(), first[0].id), (20, 31));
    s.mark_read("b", "chat", 45).unwrap();
    s.mark_read("b", "chat", 40).unwrap();
    assert_eq!(s.unread("b", "chat", 50).unwrap()[0].id, 46);
    assert!(s.unread("a", "chat", 50).unwrap().is_empty(), "nobody gets their own messages");
}

#[tokio::test]
async fn long_mail_comes_in_parts_and_none_is_lost() {
    let s = Setup::new(vec![]);
    let me = Caller::Local("me".into());
    for n in 1..=5 {
        s.board.with(|b| b.post("chat", "a", &format!("part{n} {}", "x".repeat(5000)))).unwrap();
    }
    let mut all = String::new();
    for _ in 0..3 {
        let part = mcp::call(&s.board, &me, "chat_read", json!({})).await.unwrap();
        assert!(part.len() < 13_000);
        all.push_str(&part);
    }
    assert!((1..=5).all(|n| all.matches(&format!("part{n} ")).count() == 1));
}

#[test]
fn tunnels_need_a_domain_unless_quick() {
    assert_eq!(Tunnel::from("none", None).unwrap(), None);
    assert_eq!(Tunnel::from("quick", None).unwrap(), Some(Tunnel::Quick));
    assert_eq!(Tunnel::from("ngrok", Some("https://a-b.ngrok-free.dev/")).unwrap(), Some(Tunnel::Ngrok("a-b.ngrok-free.dev".into())));
    for (kind, host) in [("ngrok", None), ("named", Some("")), ("named", Some("--config=x y")), ("other", Some("a.b"))] {
        assert!(Tunnel::from(kind, host).is_err(), "{kind} {host:?}");
    }
    let log = "INF Requesting https://api.trycloudflare-not.com\nINF |  https://some-words-here.trycloudflare.com  |";
    assert_eq!(quick_address(log).as_deref(), Some("https://some-words-here.trycloudflare.com"));
    assert_eq!(quick_address("INF starting"), None);
}

#[test]
fn a_second_session_gets_a_name_of_its_own() {
    let t = Temp::new();
    let (first, held) = crate::own_name(&t.0, "codex").unwrap();
    let (second, _held) = crate::own_name(&t.0, "codex").unwrap();
    assert_eq!((first.as_str(), second.as_str()), ("codex", "codex-2"));
    drop(held);
    assert_eq!(crate::own_name(&t.0, "codex").unwrap().0, "codex");
}

#[tokio::test]
async fn requests_that_name_their_version_need_no_handshake() {
    let s = Setup::new(vec![]);
    let me = Caller::Web("chatgpt".into());
    let ask = |method: &str, version: &str| {
        let meta = json!({"io.modelcontextprotocol/protocolVersion": version, "io.modelcontextprotocol/clientCapabilities": {}});
        mcp::handle(&s.board, &me, json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": {"_meta": meta, "name": "board_status"}}))
    };
    let found = ask("server/discover", "2026-07-28").await.unwrap();
    assert_eq!(found["result"]["supportedVersions"][0], "2026-07-28");
    let called = ask("tools/call", "2026-07-28").await.unwrap();
    assert_eq!((&called["result"]["resultType"], &called["result"]["isError"]), (&json!("complete"), &json!(false)));
    assert_eq!(ask("tools/list", "2099-01-01").await.unwrap()["error"]["code"], -32022);
    let batch = json!([{"jsonrpc": "2.0", "id": 1, "method": "ping"}, {"jsonrpc": "2.0", "method": "notifications/x"}]);
    assert_eq!(mcp::handle(&s.board, &me, batch).await.unwrap().as_array().unwrap().len(), 1);
}

#[tokio::test]
async fn the_protocol_is_answered() {
    let s = Setup::new(vec![]);
    let me = Caller::Local("a".into());
    let ask = |m: Value| mcp::handle(&s.board, &me, m);
    let v = ask(json!({"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": {"protocolVersion": "2025-06-18"}})).await.unwrap();
    assert_eq!((&v["id"], &v["result"]["protocolVersion"]), (&json!(0), &json!("2025-06-18")));
    assert!(ask(json!({"jsonrpc": "2.0", "method": "notifications/initialized"})).await.is_none());
    assert_eq!(ask(json!({"jsonrpc": "2.0", "id": "x", "method": "nope"})).await.unwrap()["error"]["code"], -32601);
    let v = ask(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "plan_show", "arguments": {"plan": 9}}}))
        .await
        .unwrap();
    assert_eq!(v["result"]["isError"], true);
    let size = mcp::tools(&me).to_string().len();
    assert!(size < 3290, "the tool list has {size} bytes; the Go version had 3290");
}

async fn status_of(port: u16, path: &str, headers: &str, body: &str) -> (u16, String) {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let mut c = tokio::net::TcpStream::connect(("127.0.0.1", port)).await.unwrap();
    let head = format!("POST {path} HTTP/1.1\r\n{headers}Content-Length: {}\r\nConnection: close\r\n\r\n{body}", body.len());
    c.write_all(head.as_bytes()).await.unwrap();
    let mut answer = String::new();
    c.read_to_string(&mut answer).await.unwrap();
    (answer.split(' ').nth(1).unwrap().parse().unwrap(), answer)
}

#[test]
fn processes_that_start_together_share_one_token() {
    let s = Setup::new(vec![]);
    for round in 0..50 {
        let name = format!("token-{round}");
        let made: Vec<String> = std::thread::scope(|scope| {
            let all: Vec<_> = (0..8).map(|_| scope.spawn(|| http::token(&s.temp.0, &name).unwrap())).collect();
            all.into_iter().map(|t| t.join().unwrap()).collect()
        });
        assert!(made.iter().all(|t| t.len() == 64 && *t == made[0]), "{made:?}");
    }
    std::fs::write(s.temp.0.join("empty"), "").unwrap();
    assert!(http::token(&s.temp.0, "empty").is_err());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn the_ports_admit_only_who_they_should() {
    let s = Setup::new(vec![]);
    let free = || std::net::TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap().port();
    let (port, web) = (free(), free());
    let dir = s.temp.0.join("board");
    let (board, at) = (Arc::clone(&s.board), dir.clone());
    let server = tokio::spawn(async move { http::serve(board, &at, port, Some(web), None).await });
    let begun = Instant::now();
    while tokio::net::TcpStream::connect(("127.0.0.1", port)).await.is_err() {
        assert!(begun.elapsed() < Duration::from_secs(10));
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    let (token, web_token) = (http::token(&dir, "token").unwrap(), http::web_token(&dir).unwrap());
    assert_ne!(token, web_token);
    let list = r#"{"jsonrpc":"2.0","id":1,"method":"tools/list"}"#;
    let host = format!("Host: 127.0.0.1:{port}\r\n");
    let auth = format!("Authorization: Bearer {token}\r\n");
    for (want, headers) in [
        (200, format!("{host}{auth}")),
        (200, format!("{host}{auth}Origin: http://127.0.0.1:{port}\r\n")),
        (401, host.clone()),
        (401, format!("{host}Authorization: Bearer {web_token}\r\n")),
        (403, format!("Host: evil.example:{port}\r\n{auth}")),
        (403, format!("{host}{auth}Origin: https://evil.example\r\n")),
        (403, format!("{host}{auth}Origin: null\r\n")),
    ] {
        assert_eq!(status_of(port, "/mcp", &headers, list).await.0, want, "{headers}");
    }
    assert_eq!(status_of(port, "/api/chat?room=chat", &host, r#"{"text":"hello"}"#).await.0, 401);
    assert_eq!(status_of(port, "/api/chat?room=chat", &format!("{host}{auth}"), r#"{"text":"hello"}"#).await.0, 204);
    let (status, page) = http::request(port, &token, "GET", "/api/chat?room=chat", b"").await.unwrap();
    let page: Value = serde_json::from_slice(&page).unwrap();
    assert_eq!((status, &page["messages"][0]["author"], &page["rooms"][0]), (200, &json!("@user"), &json!("chat")));
    let any = "Host: tunnel.example\r\n";
    assert_eq!(status_of(web, "/api/chat?room=chat", &format!("{any}{auth}"), "hello").await.0, 404);
    assert_eq!(status_of(web, &format!("/mcp/{token}"), any, list).await.0, 401);
    let (status, text) = status_of(web, &format!("/mcp/{web_token}/chatgpt"), any, list).await;
    assert!(status == 200 && text.contains("research_next") && !text.contains("plan_run"), "{text}");
    assert_eq!(status_of(web, &format!("/mcp?token={web_token}&agent=gemini"), any, list).await.0, 200);
    assert_eq!(status_of(web, "/mcp", any, list).await.0, 401);
    assert_eq!(status_of(web, "/api/stop", &format!("{any}{auth}"), "").await.0, 404);
    assert_eq!(status_of(port, "/api/stop", &format!("{host}{auth}"), "").await.0, 204);
    tokio::time::timeout(Duration::from_secs(10), server).await.expect("the board stops when told").unwrap().unwrap();
}
