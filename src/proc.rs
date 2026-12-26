//! Runs a program to its end, with a time limit, and stops its whole process
//! tree when the limit passes or the caller gives up.

use std::path::Path;
use std::process::Stdio;
use std::sync::{Mutex, PoisonError};
use std::time::Duration;

use anyhow::{Context, Result, bail};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWriteExt};
use tokio::process::Command;

/// Output kept per stream. The end is kept, since errors come last.
const KEEP: usize = 4 << 20;
/// How long to read on after the program ended. A process it left behind may
/// hold the pipe open for ever.
const GRACE: Duration = Duration::from_secs(3);

#[derive(Debug)]
pub struct Output {
    pub code: i32,
    pub stdout: String,
    pub stderr: String,
    pub timed_out: bool,
}

impl Output {
    pub fn ok(&self) -> bool {
        self.code == 0 && !self.timed_out
    }
}

/// Kills the tree when dropped, unless the process has ended.
struct Tree(Option<u32>);

impl Drop for Tree {
    fn drop(&mut self) {
        let Some(pid) = self.0 else { return };
        #[cfg(windows)]
        let mut kill = {
            let mut c = std::process::Command::new("taskkill");
            c.args(["/T", "/F", "/PID", &pid.to_string()]);
            c
        };
        #[cfg(not(windows))]
        let mut kill = {
            let mut c = std::process::Command::new("kill");
            c.args(["-KILL", "--", &format!("-{pid}")]);
            c
        };
        let _ = kill.stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null()).status();
    }
}

/// Fills `into`, which stays readable when the reader is abandoned.
async fn read_tail(mut from: impl AsyncRead + Unpin, into: &Mutex<Vec<u8>>) {
    let mut buf = vec![0u8; 16 << 10];
    while let Ok(n) = from.read(&mut buf).await {
        if n == 0 {
            break;
        }
        let mut all = into.lock().unwrap_or_else(PoisonError::into_inner);
        all.extend_from_slice(&buf[..n]);
        if all.len() > 2 * KEEP {
            let cut = all.len() - KEEP;
            all.drain(..cut);
        }
    }
}

fn into_text(bytes: Mutex<Vec<u8>>) -> String {
    String::from_utf8_lossy(&bytes.into_inner().unwrap_or_else(PoisonError::into_inner)).into_owned()
}

/// `input` goes to standard input, so that long or hostile text never becomes
/// part of a command line.
pub async fn run(argv: &[String], dir: &Path, env: &[(&str, &str)], input: &str, limit: Duration) -> Result<Output> {
    let Some((program, args)) = argv.split_first() else { bail!("empty command") };
    let mut cmd = Command::new(program);
    cmd.args(args).current_dir(dir).stdin(Stdio::piped()).stdout(Stdio::piped()).stderr(Stdio::piped());
    cmd.envs(env.iter().copied());
    #[cfg(unix)]
    cmd.process_group(0);
    #[cfg(windows)]
    cmd.creation_flags(0x0800_0000); // CREATE_NO_WINDOW
    let mut child = cmd.spawn().with_context(|| format!("start {program}"))?;
    let mut tree = Tree(child.id());

    let mut stdin = child.stdin.take().context("no stdin")?;
    let stdout = child.stdout.take().context("no stdout")?;
    let stderr = child.stderr.take().context("no stderr")?;
    let (out, err) = (Mutex::new(Vec::new()), Mutex::new(Vec::new()));
    let work = async {
        let feed = async move {
            // A program that does not read its input closes the pipe; that is no failure.
            let _ = stdin.write_all(input.as_bytes()).await;
            drop(stdin);
        };
        let read = async { tokio::join!(read_tail(stdout, &out), read_tail(stderr, &err)) };
        tokio::pin!(read);
        let wait = async { tokio::join!(feed, child.wait()).1 };
        tokio::pin!(wait);
        tokio::select! {
            status = &mut wait => {
                let _ = tokio::time::timeout(GRACE, read).await;
                status
            }
            _ = &mut read => wait.await,
        }
    };
    match tokio::time::timeout(limit, work).await {
        Ok(status) => {
            tree.0 = None;
            Ok(Output { code: status?.code().unwrap_or(-1), stdout: into_text(out), stderr: into_text(err), timed_out: false })
        }
        Err(_) => Ok(Output { code: -1, stdout: into_text(out), stderr: format!("stopped after {} s", limit.as_secs()), timed_out: true }),
    }
}
