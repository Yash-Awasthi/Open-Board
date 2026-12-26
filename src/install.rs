//! Adds the board to an app's list of MCP servers, or takes it out again.

use std::path::{Path, PathBuf};

use anyhow::{Context, Result, bail};
use serde_json::{Map, Value, json};

#[derive(Debug, Clone, Copy, PartialEq)]
enum Shape {
    McpServers,
    Copilot,
    VsCode,
    Zed,
    OpenCode,
    Toml,
}

/// Where paths start. Tests set it to a temporary folder.
pub struct Machine {
    pub home: PathBuf,
    /// %APPDATA%, ~/Library/Application Support or ~/.config.
    pub apps: PathBuf,
}

impl Machine {
    pub fn this() -> Result<Self> {
        let home = std::env::home_dir().context("no home folder")?;
        let from = |name: &str| std::env::var_os(name).map(PathBuf::from).filter(|p| p.is_absolute());
        let apps = if cfg!(windows) {
            from("APPDATA").context("APPDATA is not set")?
        } else if cfg!(target_os = "macos") {
            home.join("Library/Application Support")
        } else {
            from("XDG_CONFIG_HOME").unwrap_or_else(|| home.join(".config"))
        };
        Ok(Self { home, apps })
    }
}

/// Id, folder it is under (`~` or the apps folder), path, shape.
const APPS: &[(&str, bool, &str, Shape)] = &[
    ("claude-code", true, ".claude.json", Shape::McpServers),
    ("claude-desktop", false, "Claude/claude_desktop_config.json", Shape::McpServers),
    ("codex", true, ".codex/config.toml", Shape::Toml),
    ("copilot-cli", true, ".copilot/mcp-config.json", Shape::Copilot),
    ("opencode", true, ".config/opencode/opencode.json", Shape::OpenCode),
    ("gemini", true, ".gemini/settings.json", Shape::McpServers),
    ("antigravity", true, ".gemini/config/mcp_config.json", Shape::McpServers),
    ("qwen", true, ".qwen/settings.json", Shape::McpServers),
    ("grok", true, ".grok/config.toml", Shape::Toml),
    ("cursor", true, ".cursor/mcp.json", Shape::McpServers),
    ("windsurf", true, ".codeium/windsurf/mcp_config.json", Shape::McpServers),
    ("kiro", true, ".kiro/settings/mcp.json", Shape::McpServers),
    ("vscode", false, "Code/User/mcp.json", Shape::VsCode),
    ("vscode-insiders", false, "Code - Insiders/User/mcp.json", Shape::VsCode),
    ("superbrain", false, "Superbrain/User/mcp.json", Shape::VsCode),
    ("zed", false, "Zed/settings.json", Shape::Zed),
];

const NAME: &str = "open-board";

pub fn ids() -> impl Iterator<Item = &'static str> {
    APPS.iter().map(|a| a.0)
}

fn keys(shape: Shape) -> &'static str {
    match shape {
        Shape::McpServers | Shape::Copilot => "mcpServers",
        Shape::VsCode => "servers",
        Shape::Zed => "context_servers",
        Shape::OpenCode => "mcp",
        Shape::Toml => "mcp_servers",
    }
}

fn entry(shape: Shape, exe: &str, id: &str) -> Value {
    let args = json!(["mcp", "--as", id]);
    match shape {
        Shape::McpServers | Shape::Toml => json!({"command": exe, "args": args}),
        Shape::Copilot => json!({"type": "local", "command": exe, "args": args, "tools": ["*"]}),
        Shape::VsCode => json!({"type": "stdio", "command": exe, "args": args}),
        Shape::Zed => json!({"source": "custom", "command": exe, "args": args}),
        Shape::OpenCode => json!({"type": "local", "command": [exe, "mcp", "--as", id], "enabled": true}),
    }
}

fn edit_json(old: &str, shape: Shape, entry: Option<Value>) -> Result<String> {
    let mut root: Value = if old.trim().is_empty() {
        json!({})
    } else {
        // Writing a file with comments back would lose them.
        serde_json::from_str(old.trim_start_matches('\u{feff}')).context("it is not plain JSON, perhaps because of comments")?
    };
    let servers = root.as_object_mut().context("it holds no JSON object")?.entry(keys(shape)).or_insert_with(|| Value::Object(Map::new()));
    let servers = servers.as_object_mut().with_context(|| format!("{} is not an object", keys(shape)))?;
    match entry {
        Some(e) => {
            servers.insert(NAME.into(), e);
        }
        None => {
            servers.shift_remove(NAME);
        }
    }
    Ok(serde_json::to_string_pretty(&root)? + "\n")
}

/// Replaces the board's own table and leaves every other line as it is.
fn edit_toml(old: &str, entry: Option<Value>) -> Result<String> {
    let ours = |header: &str| {
        let name = header.trim_start_matches('[').split(']').next().unwrap_or("").replace(['"', '\'', ' '], "");
        name == format!("mcp_servers.{NAME}") || name.starts_with(&format!("mcp_servers.{NAME}."))
    };
    let mut skipping = false;
    let mut out = String::new();
    for line in old.lines() {
        if line.trim_start().starts_with('[') {
            skipping = ours(line.trim_start());
        }
        if !skipping {
            out.push_str(line);
            out.push('\n');
        }
    }
    if let Some(e) = entry {
        let text = out.trim_end().to_owned();
        // A JSON string is also a TOML basic string.
        out = format!("{text}\n\n[mcp_servers.{NAME}]\ncommand = {}\nargs = {}\n", e["command"], e["args"]).trim_start().to_owned();
    }
    Ok(out)
}

fn write(path: &Path, text: &str) -> Result<()> {
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir)?;
    }
    let beside = |end: &str| PathBuf::from(format!("{}{end}", path.display()));
    if path.exists() {
        std::fs::copy(path, beside(".bak"))?;
    }
    std::fs::write(beside(".tmp"), text)?;
    std::fs::rename(beside(".tmp"), path)?;
    Ok(())
}

/// Changes one app and returns its file. `None` when there was nothing to do.
pub fn apply(m: &Machine, id: &str, exe: &str, remove: bool, dry: bool) -> Result<Option<PathBuf>> {
    let Some(&(_, home, rel, shape)) = APPS.iter().find(|a| a.0 == id) else {
        bail!("unknown app {id:?}; known are: {}", ids().collect::<Vec<_>>().join(", "));
    };
    let path = if home { &m.home } else { &m.apps }.join(rel);
    let old = match std::fs::read_to_string(&path) {
        Ok(t) => t,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => String::new(),
        Err(e) => return Err(e).with_context(|| format!("read {}", path.display())),
    };
    if remove && !old.contains(NAME) {
        return Ok(None);
    }
    let entry = (!remove).then(|| entry(shape, exe, id));
    let new = match shape {
        Shape::Toml => edit_toml(&old, entry),
        _ => edit_json(&old, shape, entry),
    }
    .with_context(|| format!("{} was left as it is", path.display()))?;
    if new == old {
        return Ok(None);
    }
    if !dry {
        write(&path, &new)?;
    }
    Ok(Some(path))
}

/// Apps whose configuration folder exists.
pub fn present(m: &Machine) -> Vec<&'static str> {
    APPS.iter()
        .filter(|(id, home, rel, _)| {
            let path = if *home { &m.home } else { &m.apps }.join(rel);
            // These two keep their file in a folder that always exists.
            match *id {
                "claude-code" => path.exists() || m.home.join(".claude").exists(),
                _ => path.parent().is_some_and(Path::exists),
            }
        })
        .map(|a| a.0)
        .collect()
}
