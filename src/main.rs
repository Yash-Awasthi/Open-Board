//! `ob`: runs coding work in parallel on the cheapest worker that passes the check.

mod find;
mod gate;
mod git;
mod http;
mod install;
mod mcp;
mod plan;
mod proc;
mod route;
mod sched;
mod store;
#[cfg(test)]
mod tests;
mod tunnel;
mod worker;

use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, Result, bail};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

use crate::store::Store;
use crate::tunnel::Tunnel;

const HELP: &str = "ob runs coding work in parallel on the cheapest worker that passes the check

  ob repo add [<path>] [--name <name>]       let the board work in a repository
  ob repo check <repo> <name> [--timeout <seconds>] -- <command> [args...]
                                             define a command that plans may name, such as test
  ob repo list
  ob install [<app>...] [--remove] [--dry-run]
                                             connect apps; without names, those found here
  ob up [--tunnel quick|named|ngrok] [--hostname <domain>]
                                             start in the background; a tunnel lets websites in
  ob down                                    stop the board and its tunnel
  ob open                                    print the address of the dashboard
  ob serve [--web-port <port>] [--tunnel ...] run in the foreground
  ob web                                     print the address to enter in ChatGPT and others
  ob mcp [--as <name>]                       what apps start; speaks MCP on standard input and output

The board lives in ~/.open-board (OB_DIR) and listens on 127.0.0.1:4100 (OB_PORT).
OB_TUNNEL and OB_TUNNEL_HOST are the same as --tunnel and --hostname, at every start.";

/// The port for websites when a tunnel is used and no other port is given.
const WEB_PORT: u16 = 4101;

struct Args(Vec<String>);

impl Args {
    fn flag(&mut self, name: &str) -> bool {
        let at = self.0.iter().position(|a| a == name);
        at.map(|i| self.0.remove(i)).is_some()
    }

    fn value(&mut self, name: &str) -> Result<Option<String>> {
        let Some(i) = self.0.iter().position(|a| a == name) else { return Ok(None) };
        self.0.remove(i);
        if i >= self.0.len() {
            bail!("{name} needs a value");
        }
        Ok(Some(self.0.remove(i)))
    }

    /// What is left, once every option was taken out.
    fn rest(self, max: usize) -> Result<Vec<String>> {
        if let Some(a) = self.0.iter().find(|a| a.starts_with("--")) {
            bail!("unknown option {a}");
        }
        if self.0.len() > max {
            bail!("unexpected {:?}", self.0[max]);
        }
        Ok(self.0)
    }
}

fn board_dir() -> Result<PathBuf> {
    match std::env::var_os("OB_DIR") {
        Some(d) => Ok(std::path::absolute(d)?),
        None => Ok(std::env::home_dir().context("no home folder")?.join(".open-board")),
    }
}

fn port() -> Result<u16> {
    std::env::var("OB_PORT").map_or(Ok(4100), |p| p.parse().context("OB_PORT is not a port"))
}

async fn listening(port: u16) -> bool {
    tokio::net::TcpStream::connect(("127.0.0.1", port)).await.is_ok()
}

async fn is_board(port: u16, token: &str) -> bool {
    // A version that is never reached makes the board answer at once.
    matches!(http::request(port, token, "GET", "/api/state?since=9007199254740991", b"").await, Ok((200, _)))
}

/// Starts the board in the background unless it runs. Returns its token.
async fn up(dir: &Path, port: u16) -> Result<String> {
    start_board(dir, port, &[]).await
}

async fn start_board(dir: &Path, port: u16, env: &[(&str, &str)]) -> Result<String> {
    let token = http::token(dir, "token")?;
    if listening(port).await {
        if !is_board(port, &token).await {
            bail!("port {port} is used by another program or board; set OB_PORT to a free one");
        }
        return Ok(token);
    }
    let log = std::fs::OpenOptions::new().create(true).append(true).open(dir.join("board.log"))?;
    let mut cmd = std::process::Command::new(std::env::current_exe()?);
    cmd.arg("serve").envs(env.iter().copied()).env("OB_DIR", dir).current_dir(dir).stdin(Stdio::null()).stdout(Stdio::null()).stderr(log);
    #[cfg(windows)]
    std::os::windows::process::CommandExt::creation_flags(&mut cmd, 0x0800_0200); // no window, own process group
    #[cfg(unix)]
    std::os::unix::process::CommandExt::process_group(&mut cmd, 0);
    cmd.spawn().context("start the board")?;
    for _ in 0..100 {
        tokio::time::sleep(Duration::from_millis(50)).await;
        if listening(port).await {
            return Ok(token);
        }
    }
    bail!("the board did not start; see {}", dir.join("board.log").display())
}

/// Two sessions of one app must not read each other's mail, so the second gets
/// `name-2`. The file stays locked for as long as this process lives.
fn own_name(dir: &Path, name: &str) -> Result<(String, std::fs::File)> {
    let names = dir.join("names");
    std::fs::create_dir_all(&names)?;
    for n in 1..100 {
        let own = if n == 1 { name.to_owned() } else { format!("{name}-{n}") };
        let file = std::fs::File::create(names.join(format!("{}.lock", own.to_lowercase())))?;
        if file.try_lock().is_ok() {
            return Ok((own, file));
        }
    }
    bail!("too many sessions are named {name}")
}

/// `--tunnel` and `--hostname`, or else the variables of the same meaning.
fn tunnel_options(args: &mut Args) -> Result<(String, Option<String>)> {
    let or = |given: Option<String>, name: &str| given.or_else(|| std::env::var(name).ok()).filter(|v| !v.is_empty());
    let kind = or(args.value("--tunnel")?, "OB_TUNNEL").unwrap_or_else(|| "none".into());
    let host = or(args.value("--hostname")?, "OB_TUNNEL_HOST");
    Tunnel::from(&kind, host.as_deref())?;
    Ok((kind, host))
}

/// Passes messages between an app and the board. Calls run side by side, so a
/// waiting one holds up no other.
async fn shim(dir: &Path, port: u16, name: &str) -> Result<()> {
    let token: Arc<str> = up(dir, port).await?.into();
    let (name, _lock) = own_name(dir, name)?;
    let path: Arc<str> = format!("/mcp?agent={name}").into();
    let out = Arc::new(tokio::sync::Mutex::new(tokio::io::stdout()));
    let mut lines = BufReader::new(tokio::io::stdin()).lines();
    let mut calls = tokio::task::JoinSet::new();
    while let Some(line) = lines.next_line().await? {
        if line.trim().is_empty() {
            continue;
        }
        while calls.try_join_next().is_some() {}
        let (token, path, out, dir) = (Arc::clone(&token), Arc::clone(&path), Arc::clone(&out), dir.to_owned());
        calls.spawn(async move {
            // Checked before sending: a call that may have arrived is never repeated.
            if !listening(port).await {
                let _ = up(&dir, port).await;
            }
            let reply = match http::request(port, &token, "POST", &path, line.as_bytes()).await {
                Ok((200, body)) => body,
                Ok((202, _)) => return,
                other => {
                    let id = serde_json::from_str::<serde_json::Value>(&line).ok().and_then(|m| m.get("id").cloned());
                    let Some(id) = id else { return };
                    let why = match other {
                        Ok((status, _)) => format!("the board answered {status}"),
                        Err(e) => format!("{e:#}"),
                    };
                    serde_json::json!({"jsonrpc": "2.0", "id": id, "error": {"code": -32603, "message": why}}).to_string().into_bytes()
                }
            };
            let mut out = out.lock().await;
            let _ = out.write_all(&reply).await;
            let _ = out.write_all(b"\n").await;
            let _ = out.flush().await;
        });
    }
    Ok(())
}

async fn repo(dir: &Path, mut args: Args) -> Result<()> {
    let store = Store::open(dir)?;
    if args.0.is_empty() {
        bail!("ob repo needs add, check or list");
    }
    match args.0.remove(0).as_str() {
        "add" => {
            let name = args.value("--name")?;
            let rest = args.rest(1)?;
            let root = git::root(Path::new(rest.first().map_or(".", String::as_str))).await?;
            let name = match name {
                Some(n) => n,
                None => root.file_name().context("the repository has no name; give --name")?.to_string_lossy().into_owned(),
            };
            let r = store.add_repo(&root, &name)?;
            println!("{} is {}\nnext: ob repo check {} test -- <your test command>", r.name, r.path.display(), r.name);
        }
        "check" => {
            let split = args.0.iter().position(|a| a == "--").context("put the command after --")?;
            let command = args.0.split_off(split + 1);
            args.0.pop();
            let timeout = args.value("--timeout")?.map_or(Ok(900), |t| t.parse::<u64>()).context("--timeout takes seconds")?;
            let [repo, name]: [String; 2] = args.rest(2)?.try_into().ok().context("give a repository and a name for the command")?;
            if command.is_empty() || timeout == 0 {
                bail!("the command is empty or has no time to run");
            }
            store.set_command(store.repo(&repo)?.id, &name, &command, timeout)?;
            println!("{repo}: {name} runs {}", command.join(" "));
        }
        "list" => {
            args.rest(0)?;
            for r in store.repos()? {
                println!("{}  {}", r.name, r.path.display());
                for name in store.command_names(r.id)? {
                    println!("  {name}: {}", store.command(r.id, &name)?.argv.join(" "));
                }
            }
        }
        other => bail!("ob repo has no {other:?}"),
    }
    Ok(())
}

fn connect(mut args: Args) -> Result<()> {
    let (remove, dry) = (args.flag("--remove"), args.flag("--dry-run"));
    let machine = install::Machine::this()?;
    let mut apps = args.rest(usize::MAX)?;
    if apps.is_empty() {
        apps = install::present(&machine).into_iter().map(String::from).collect();
    }
    let exe = std::env::current_exe()?;
    let exe = exe.to_str().context("the path of ob is not valid Unicode")?;
    let mut failed = false;
    for app in &apps {
        match install::apply(&machine, app, exe, remove, dry) {
            Ok(Some(path)) => println!("{app}: {} {}", if dry { "would change" } else { "changed" }, path.display()),
            Ok(None) => println!("{app}: nothing to do"),
            Err(e) => {
                failed = true;
                eprintln!("{app}: {e:#}");
            }
        }
    }
    if failed {
        bail!("not every app was changed");
    }
    Ok(())
}

async fn start(mut args: Args) -> Result<()> {
    if args.0.is_empty() || matches!(args.0[0].as_str(), "help" | "--help" | "-h") {
        println!("{HELP}");
        return Ok(());
    }
    if matches!(args.0[0].as_str(), "version" | "--version") {
        println!("ob {}", env!("CARGO_PKG_VERSION"));
        return Ok(());
    }
    let command = args.0.remove(0);
    let dir = board_dir()?;
    std::fs::create_dir_all(&dir)?;
    match command.as_str() {
        "repo" => repo(&dir, args).await,
        "install" => connect(args),
        "serve" => {
            let web = args.value("--web-port")?.map(|p| p.parse()).transpose().context("--web-port takes a port")?;
            let (kind, host) = tunnel_options(&mut args)?;
            let tunnel = Tunnel::from(&kind, host.as_deref())?;
            args.rest(0)?;
            let web = web.or(tunnel.as_ref().map(|_| WEB_PORT));
            let board = sched::Board::new(dir.clone(), Store::open(&dir)?, worker::load(&dir)?)?;
            http::serve(board, &dir, port()?, web, tunnel).await
        }
        "up" => {
            let asked = args.0.iter().any(|a| a == "--tunnel");
            let (kind, host) = tunnel_options(&mut args)?;
            args.rest(0)?;
            let port = port()?;
            if asked && listening(port).await {
                bail!("the board already runs; stop it with ob down, then start it with the tunnel");
            }
            start_board(&dir, port, &[("OB_TUNNEL", &kind), ("OB_TUNNEL_HOST", host.as_deref().unwrap_or(""))]).await?;
            println!("running on port {port}");
            if kind != "none" {
                for _ in 0..150 {
                    if let Ok(address) = std::fs::read_to_string(tunnel::address_file(&dir)) {
                        println!("for websites: {}", address.trim());
                        return Ok(());
                    }
                    tokio::time::sleep(Duration::from_millis(200)).await;
                }
                bail!("the tunnel gave no address; see {}", dir.join("board.log").display());
            }
            Ok(())
        }
        "down" => {
            args.rest(0)?;
            let (status, _) = http::request(port()?, &http::token(&dir, "token")?, "POST", "/api/stop", b"").await?;
            if status != 204 {
                bail!("the board answered {status}");
            }
            println!("stopping");
            Ok(())
        }
        "open" => {
            args.rest(0)?;
            let token = up(&dir, port()?).await?;
            println!("http://127.0.0.1:{}/#{token}", port()?);
            Ok(())
        }
        "web" => {
            args.rest(0)?;
            match std::fs::read_to_string(tunnel::address_file(&dir)) {
                Ok(address) => println!("{}", address.trim()),
                Err(_) => println!("<address of your tunnel>/mcp/{}/chatgpt", http::web_token(&dir)?),
            }
            println!("Use another last word for each website. Whoever has the address can read and write the chat.");
            Ok(())
        }
        "mcp" => {
            let name = args.value("--as")?.or_else(|| std::env::var("OB_AGENT").ok()).unwrap_or_else(|| "someone".into());
            args.rest(0)?;
            if !name.chars().all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.')) {
                bail!("a name has only letters, digits, - _ and .");
            }
            shim(&dir, port()?, &name).await
        }
        other => bail!("no command {other:?}; see: ob help"),
    }
}

#[tokio::main]
async fn main() -> std::process::ExitCode {
    match start(Args(std::env::args().skip(1).collect())).await {
        // A reader blocked on standard input would keep the runtime from ending.
        Ok(()) => std::process::exit(0),
        Err(e) => {
            eprintln!("ob: {e:#}");
            std::process::ExitCode::FAILURE
        }
    }
}
