//! Runs ngrok or cloudflared, which give the web port an address that websites
//! can reach. Nothing here starts unless the user names a tunnel.

use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::time::Duration;

use anyhow::{Context, Result, bail};
use tokio::process::{Child, Command};

use crate::worker;

#[derive(Debug, Clone, PartialEq)]
pub enum Tunnel {
    /// Cloudflare without an account: a new random address at each start.
    Quick,
    /// The Cloudflare tunnel `open-board`, on the user's own domain.
    Named(String),
    Ngrok(String),
}

impl Tunnel {
    /// `None` for no tunnel.
    pub fn from(kind: &str, host: Option<&str>) -> Result<Option<Self>> {
        let host = || {
            let h = host.unwrap_or("").trim_start_matches("https://").trim_end_matches('/');
            if h.is_empty() || !h.chars().all(|c| c.is_ascii_alphanumeric() || c == '.' || c == '-') {
                bail!("--tunnel {kind} needs --hostname with the name of your domain");
            }
            Ok(h.to_owned())
        };
        Ok(match kind {
            "" | "none" => None,
            "quick" => Some(Self::Quick),
            "named" => Some(Self::Named(host()?)),
            "ngrok" => Some(Self::Ngrok(host()?)),
            _ => bail!("--tunnel is none, quick, named or ngrok"),
        })
    }

    fn argv(&self, port: u16, log: &str) -> Vec<String> {
        let origin = format!("http://127.0.0.1:{port}");
        let words: Vec<&str> = match self {
            Self::Quick => vec!["cloudflared", "tunnel", "--no-autoupdate", "--url", &origin, "--logfile", log],
            Self::Named(_) => vec!["cloudflared", "tunnel", "--no-autoupdate", "--logfile", log, "run", "--url", &origin, "open-board"],
            Self::Ngrok(host) => {
                let url = format!("https://{host}");
                return ["ngrok", "http", &origin, "--url", &url, "--log", log, "--log-format", "logfmt"].map(String::from).to_vec();
            }
        };
        words.into_iter().map(String::from).collect()
    }
}

/// Holds the address to enter in a website. It contains the token.
pub fn address_file(dir: &Path) -> PathBuf {
    dir.join("connector-url.txt")
}

pub fn quick_address(log: &str) -> Option<String> {
    let end = log.find(".trycloudflare.com")?;
    let start = log[..end].rfind("https://")?;
    let name = &log[start + "https://".len()..end];
    let valid = !name.is_empty() && name.chars().all(|c| c.is_ascii_alphanumeric() || c == '-');
    valid.then(|| format!("https://{name}.trycloudflare.com"))
}

fn spawn(argv: &[String]) -> Result<Child> {
    let argv = worker::resolve(argv)?;
    let mut cmd = Command::new(&argv[0]);
    cmd.args(&argv[1..]).stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null()).kill_on_drop(true);
    #[cfg(windows)]
    cmd.creation_flags(0x0800_0000); // CREATE_NO_WINDOW
    cmd.spawn().with_context(|| format!("start {}", argv[0]))
}

/// Runs the tunnel until `stop` resolves or the program ends.
pub async fn run(tunnel: Tunnel, dir: &Path, port: u16, token: &str, stop: impl Future<Output = ()>) -> Result<()> {
    let (file, log) = (address_file(dir), dir.join("tunnel.log"));
    // What is left of an earlier start would name an address that is gone.
    let _ = std::fs::remove_file(&file);
    let _ = std::fs::remove_file(&log);
    let mut child = spawn(&tunnel.argv(port, log.to_str().context("the board folder is not valid Unicode")?))?;
    let address = async {
        let host = match &tunnel {
            Tunnel::Named(h) | Tunnel::Ngrok(h) => {
                // A wrong key or domain ends the program at once.
                tokio::time::sleep(Duration::from_secs(3)).await;
                format!("https://{h}")
            }
            Tunnel::Quick => loop {
                if let Some(a) = std::fs::read_to_string(&log).ok().as_deref().and_then(quick_address) {
                    break a;
                }
                tokio::time::sleep(Duration::from_millis(200)).await;
            },
        };
        if let Err(e) = std::fs::write(&file, format!("{host}/mcp/{token}/chatgpt\n")) {
            eprintln!("write {}: {e}", file.display());
        }
        std::future::pending::<()>().await
    };
    let ended = tokio::select! {
        () = stop => None,
        () = address => None,
        status = child.wait() => Some(status?),
    };
    let _ = std::fs::remove_file(&file);
    if let Some(status) = ended {
        bail!("the tunnel ended ({status}); see {}", log.display());
    }
    child.kill().await?;
    Ok(())
}
