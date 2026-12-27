//! The two ports. The local one belongs to programs of this user and wants the
//! board's token. The public one is for a tunnel, has a token of its own and
//! reaches only the chat and research tools.

use std::path::Path;
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, Result, bail};
use axum::Router;
use axum::body::Bytes;
use axum::extract::{DefaultBodyLimit, Path as UrlPath, Query, State};
use axum::http::{HeaderMap, StatusCode, header};
use axum::response::{Html, IntoResponse, Response};
use axum::routing::{get, post};
use serde::Deserialize;
use serde_json::{Value, json};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::Notify;

use crate::mcp::{self, Caller};
use crate::sched::Board;
use crate::tunnel::{self, Tunnel};

const MAX_BODY: usize = 2 << 20;

#[derive(Clone)]
struct App {
    board: Arc<Board>,
    token: Arc<str>,
    port: u16,
    stop: Arc<Notify>,
}

/// Reads a token file, or makes one that only this user can read.
pub fn token(dir: &Path, name: &str) -> Result<String> {
    let path = dir.join(name);
    // Another process may have made the file and not yet filled it. An empty
    // token must never be returned: it would admit everyone.
    for _ in 0..100 {
        match std::fs::read_to_string(&path) {
            Ok(t) if t.trim().len() >= 32 => return Ok(t.trim().to_owned()),
            Ok(_) => std::thread::sleep(Duration::from_millis(10)),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                let mut bytes = [0u8; 32];
                getrandom::fill(&mut bytes).map_err(|e| anyhow::anyhow!("no random numbers: {e}"))?;
                let token: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
                std::fs::create_dir_all(dir)?;
                let mut options = std::fs::OpenOptions::new();
                options.write(true).create_new(true);
                #[cfg(unix)]
                std::os::unix::fs::OpenOptionsExt::mode(&mut options, 0o600);
                match options.open(&path).and_then(|mut f| std::io::Write::write_all(&mut f, token.as_bytes())) {
                    Ok(()) => return Ok(token),
                    Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => {}
                    Err(e) => return Err(e).with_context(|| format!("write {}", path.display())),
                }
            }
            Err(e) => return Err(e).with_context(|| format!("read {}", path.display())),
        }
    }
    bail!("{} holds no valid token; delete it to get a new one", path.display())
}

/// The token of the web port: from the environment, or else from the file that
/// earlier versions used too, so that addresses entered in websites stay valid.
pub fn web_token(dir: &Path) -> Result<String> {
    match std::env::var("OB_MCP_TOKEN") {
        Ok(t) if t.len() >= 16 && t.chars().all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_')) => Ok(t),
        Ok(t) if !t.is_empty() => bail!("OB_MCP_TOKEN needs at least 16 letters, digits, - or _"),
        _ => token(dir, "mcp-token"),
    }
}

/// Compares without telling by its duration where the difference is.
fn same(a: &str, b: &str) -> bool {
    a.len() == b.len() && a.bytes().zip(b.bytes()).fold(0, |d, (x, y)| d | (x ^ y)) == 0
}

fn bearer(headers: &HeaderMap) -> &str {
    headers.get(header::AUTHORIZATION).and_then(|v| v.to_str().ok()).and_then(|v| v.strip_prefix("Bearer ")).unwrap_or("")
}

/// A name safe to show and to store.
fn caller_name(raw: Option<&str>) -> String {
    let name: String = raw.unwrap_or("").chars().filter(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.')).take(40).collect();
    if name.is_empty() { "someone".into() } else { name.to_lowercase() }
}

impl App {
    /// A web page in the user's browser can send requests here too, even under a
    /// host name of its own, so Host and Origin must name this port.
    fn admit(&self, headers: &HeaderMap) -> std::result::Result<(), StatusCode> {
        let ours = |v: &str| v == format!("127.0.0.1:{}", self.port) || v == format!("localhost:{}", self.port);
        let get = |name| headers.get(name).map(|v| v.to_str().unwrap_or("?"));
        if !get(header::HOST).is_some_and(ours) {
            return Err(StatusCode::FORBIDDEN);
        }
        if get(header::ORIGIN).is_some_and(|o| !o.strip_prefix("http://").is_some_and(ours)) {
            return Err(StatusCode::FORBIDDEN);
        }
        if same(bearer(headers), &self.token) { Ok(()) } else { Err(StatusCode::UNAUTHORIZED) }
    }
}

#[derive(Deserialize)]
struct Who {
    agent: Option<String>,
    token: Option<String>,
}

async fn answer(board: &Arc<Board>, caller: &Caller, body: &Bytes) -> Response {
    let Ok(message) = serde_json::from_slice::<Value>(body) else {
        let error = json!({"jsonrpc": "2.0", "id": null, "error": {"code": -32700, "message": "invalid JSON"}});
        return (StatusCode::BAD_REQUEST, axum::Json(error)).into_response();
    };
    match mcp::handle(board, caller, message).await {
        Some(reply) => axum::Json(reply).into_response(),
        None => StatusCode::ACCEPTED.into_response(),
    }
}

async fn local_mcp(State(app): State<App>, Query(who): Query<Who>, headers: HeaderMap, body: Bytes) -> Response {
    if let Err(code) = app.admit(&headers) {
        return code.into_response();
    }
    answer(&app.board, &Caller::Local(caller_name(who.agent.as_deref())), &body).await
}

#[derive(Deserialize)]
struct Since {
    #[serde(default)]
    since: u64,
}

/// The dashboard's data. Waits until there is something newer than `since`.
async fn state(State(app): State<App>, Query(q): Query<Since>, headers: HeaderMap) -> Response {
    if let Err(code) = app.admit(&headers) {
        return code.into_response();
    }
    let mut changes = app.board.watch();
    if *changes.borrow() == q.since {
        let _ = tokio::time::timeout(Duration::from_secs(25), changes.changed()).await;
    }
    let version = *changes.borrow_and_update();
    match snapshot(&app.board, version) {
        Ok(v) => axum::Json(v).into_response(),
        Err(e) => (StatusCode::INTERNAL_SERVER_ERROR, format!("{e:#}")).into_response(),
    }
}

fn snapshot(board: &Board, version: u64) -> Result<Value> {
    let (plans, records, repos) = board.with(|s| {
        let mut plans = Vec::new();
        for p in s.plans(30)? {
            let (tasks, spent, repo) = (s.tasks(p.id)?, s.spent(p.id)?, s.repo_by_id(p.repo)?.name);
            plans.push(json!({"plan": p, "repo": repo, "tasks": tasks, "spent": spent}));
        }
        let repos: Vec<String> = s.repos()?.into_iter().map(|r| r.name).collect();
        anyhow::Ok((plans, s.records()?, repos))
    })?;
    let workers: Vec<Value> =
        board.worker_states().into_iter().map(|(w, state)| json!({"name": w.name, "tier": w.tier, "state": state})).collect();
    Ok(json!({"version": version, "plans": plans, "workers": workers, "records": records, "here": board.here(), "repos": repos}))
}

#[derive(Deserialize)]
struct Room {
    room: String,
}

async fn chat(State(app): State<App>, Query(q): Query<Room>, headers: HeaderMap) -> Response {
    if let Err(code) = app.admit(&headers) {
        return code.into_response();
    }
    match app.board.with(|s| anyhow::Ok(json!({"rooms": s.rooms()?, "messages": s.latest(&q.room, 200)?}))) {
        Ok(v) => axum::Json(v).into_response(),
        Err(e) => (StatusCode::INTERNAL_SERVER_ERROR, format!("{e:#}")).into_response(),
    }
}

#[derive(Deserialize)]
struct Said {
    text: String,
    /// Where workers named in the text work.
    repo: Option<String>,
    #[serde(default)]
    may_edit: bool,
}

/// The workers that a text calls by name.
pub fn tagged(text: &str, board: &Board) -> Vec<String> {
    let words: Vec<String> = text
        .split(|c: char| c.is_whitespace() || ",;:!?()".contains(c))
        .filter_map(|w| w.strip_prefix('@'))
        .map(|w| w.trim_end_matches('.').to_lowercase())
        .collect();
    board.worker_states().into_iter().map(|(w, _)| w.name.clone()).filter(|n| words.contains(&n.to_lowercase())).collect()
}

/// What the person at the dashboard writes. No app can take the name `@user`,
/// and only here does naming a worker start it.
async fn say(State(app): State<App>, Query(q): Query<Room>, headers: HeaderMap, body: Bytes) -> Response {
    if let Err(code) = app.admit(&headers) {
        return code.into_response();
    }
    let Ok(said) = serde_json::from_slice::<Said>(&body) else { return StatusCode::BAD_REQUEST.into_response() };
    let text = said.text.trim();
    if text.is_empty() || text.len() > 8000 || mcp::check_room(&q.room).is_err() {
        return StatusCode::BAD_REQUEST.into_response();
    }
    let names = tagged(text, &app.board);
    let repo = said.repo.unwrap_or_default();
    if !names.is_empty() && app.board.with(|s| s.repo(&repo)).is_err() {
        return (StatusCode::BAD_REQUEST, "Choose a repository for the worker. You add one with: ob repo add <path>").into_response();
    }
    if let Err(e) = app.board.with(|s| s.post(&q.room, "@user", text)) {
        return (StatusCode::INTERNAL_SERVER_ERROR, format!("{e:#}")).into_response();
    }
    if !names.is_empty()
        && let Err(e) = app.board.ask_in_chat(&repo, &q.room, text, &names, said.may_edit).await
        && let Err(e) = app.board.with(|s| s.post(&q.room, "@board", &format!("Could not start: {e:#}")))
    {
        eprintln!("chat: {e:#}");
    }
    app.board.changed();
    StatusCode::NO_CONTENT.into_response()
}

async fn cancel(State(app): State<App>, UrlPath(plan): UrlPath<i64>, headers: HeaderMap) -> Response {
    if let Err(code) = app.admit(&headers) {
        return code.into_response();
    }
    match app.board.cancel(plan).await {
        Ok(_) => StatusCode::NO_CONTENT.into_response(),
        Err(e) => (StatusCode::NOT_FOUND, format!("{e:#}")).into_response(),
    }
}

async fn stop(State(app): State<App>, headers: HeaderMap) -> Response {
    if let Err(code) = app.admit(&headers) {
        return code.into_response();
    }
    app.stop.notify_one();
    StatusCode::NO_CONTENT.into_response()
}

async fn page() -> impl IntoResponse {
    let policy = "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'";
    ([(header::CONTENT_SECURITY_POLICY, policy), (header::REFERRER_POLICY, "no-referrer")], Html(include_str!("page.html")))
}

/// The page itself holds no data; everything it shows needs the token.
fn local(app: App) -> Router {
    Router::new()
        .route("/", get(page))
        .route("/chat", get(page))
        .route("/api/chat", get(chat).post(say))
        .route("/mcp", post(local_mcp))
        .route("/api/state", get(state))
        .route("/api/plans/{plan}/cancel", post(cancel))
        .route("/api/stop", post(stop))
        .layer(DefaultBodyLimit::max(MAX_BODY))
        .with_state(app)
}

#[derive(Clone)]
struct Public {
    board: Arc<Board>,
    token: Arc<str>,
}

async fn public_mcp(State(p): State<Public>, Query(who): Query<Who>, headers: HeaderMap, body: Bytes) -> Response {
    web(&p, who.token.as_deref().unwrap_or(bearer(&headers)), who.agent.as_deref(), &body).await
}

/// For websites that can store an address but no header.
async fn public_mcp_path(State(p): State<Public>, UrlPath(token): UrlPath<String>, Query(who): Query<Who>, body: Bytes) -> Response {
    web(&p, &token, who.agent.as_deref(), &body).await
}

/// For websites that drop what follows a question mark.
async fn public_mcp_name(State(p): State<Public>, UrlPath((token, agent)): UrlPath<(String, String)>, body: Bytes) -> Response {
    web(&p, &token, Some(&agent), &body).await
}

async fn web(p: &Public, token: &str, agent: Option<&str>, body: &Bytes) -> Response {
    if !same(token, &p.token) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    answer(&p.board, &Caller::Web(caller_name(agent)), body).await
}

fn public(p: Public) -> Router {
    Router::new()
        .route("/mcp", post(public_mcp))
        .route("/mcp/{token}", post(public_mcp_path))
        .route("/mcp/{token}/{agent}", post(public_mcp_name))
        .layer(DefaultBodyLimit::max(256 << 10))
        .with_state(p)
}

/// Serves until told to stop. Both ports listen on this machine only; a tunnel
/// is what makes the second one public.
pub async fn serve(board: Arc<Board>, dir: &Path, port: u16, public_port: Option<u16>, tunnel: Option<Tunnel>) -> Result<()> {
    let listener = TcpListener::bind(("127.0.0.1", port)).await.with_context(|| format!("listen on port {port}"))?;
    let port = listener.local_addr()?.port();
    let app = App { board: Arc::clone(&board), token: token(dir, "token")?.into(), port, stop: Arc::default() };
    let (end_tunnel, ended) = tokio::sync::oneshot::channel::<()>();
    let mut tunnel_task = None;
    if let Some(public_port) = public_port {
        let listener = TcpListener::bind(("127.0.0.1", public_port)).await.with_context(|| format!("listen on port {public_port}"))?;
        let token = web_token(dir)?;
        let router = public(Public { board: Arc::clone(&board), token: token.as_str().into() });
        tokio::spawn(async move { axum::serve(listener, router).await });
        if let Some(tunnel) = tunnel {
            let dir = dir.to_owned();
            tunnel_task = Some(tokio::spawn(async move {
                let stop = async { drop(ended.await) };
                if let Err(e) = tunnel::run(tunnel, &dir, public_port, &token, stop).await {
                    eprintln!("tunnel: {e:#}");
                }
            }));
        }
    }
    tokio::spawn(Arc::clone(&board).run());
    let stop = Arc::clone(&app.stop);
    eprintln!("open-board on http://127.0.0.1:{port}");
    // Not a graceful shutdown: waiting calls would hold it up for minutes.
    tokio::select! {
        served = axum::serve(listener, local(app)) => served?,
        () = stop.notified() => {}
        _ = tokio::signal::ctrl_c() => {}
    }
    board.stop_all().await;
    drop(end_tunnel);
    if let Some(task) = tunnel_task {
        let _ = tokio::time::timeout(Duration::from_secs(5), task).await;
    }
    Ok(())
}

/// One request to the local port. Returns the status and the body.
pub async fn request(port: u16, token: &str, method: &str, path: &str, body: &[u8]) -> Result<(u16, Vec<u8>)> {
    let mut stream = TcpStream::connect(("127.0.0.1", port)).await.context("the board is not running")?;
    let head = format!(
        "{method} {path} HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\nAuthorization: Bearer {token}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        body.len()
    );
    stream.write_all(head.as_bytes()).await?;
    stream.write_all(body).await?;
    let mut answer = Vec::new();
    stream.read_to_end(&mut answer).await?;
    let end = answer.windows(4).position(|w| w == b"\r\n\r\n").context("the board gave no answer")?;
    let head = String::from_utf8_lossy(&answer[..end]).into_owned();
    let status = head.split(' ').nth(1).and_then(|s| s.parse().ok()).context("the board gave no status")?;
    Ok((status, answer.split_off(end + 4)))
}
