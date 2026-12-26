package install

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// hookSpec is how a client takes hooks: in a settings file shared with the
// user's own, or in a file of their own.
type hookSpec struct {
	name string
	path func(Env) string
	note string

	// hooks are the entries by event for a shared file, given the program and its
	// arguments. An entry is a group with a matcher and a list, or in a flat file
	// the hook itself.
	hooks func(e Env, program string, args []string) map[string][]any
	flat  bool
	// before is the event ahead of a tool call, and matcher what it must cover.
	before, matcher string

	// file is the whole content of a file that is ours alone.
	file func(e Env, program string, args []string) string
}

// What the hook before a tool call covers: the tools that change files, and for
// Claude Code the one that stops to ask the user.
const (
	claudeTools  = "Edit|Write|MultiEdit|NotebookEdit|Bash|PowerShell|AskUserQuestion"
	codexTools   = "^(Bash|apply_patch)$"
	geminiTools  = "^(write_file|replace|run_shell_command)$"
	cursorTools  = "^(Shell|Write|Delete)$"
	copilotTools = "bash|powershell|edit|create|apply_patch"
)

func command(timeout int, fields map[string]any) map[string]any {
	h := map[string]any{"type": "command", "timeout": timeout}
	maps.Copy(h, fields)
	return h
}

func group(matcher string, hook map[string]any) map[string]any {
	g := map[string]any{"hooks": []any{hook}}
	if matcher != "" {
		g["matcher"] = matcher
	}
	return g
}

// line is one command line. Quotes only where needed: PowerShell prints a quoted
// path rather than run it, unless called says that PowerShell reads this.
func line(program string, called bool, words ...string) string {
	if strings.ContainsAny(program, " \t") {
		program = `"` + program + `"`
		if called {
			program = "& " + program
		}
	}
	return strings.Join(append([]string{program}, words...), " ")
}

func hookArgs(client, event string, args []string) []string {
	return append([]string{"hook", client, event}, args...)
}

func quoted(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// Some apps stop every edit when a hook fails to start, so these commands do
// nothing once the program is gone.
func guardedSh(program string, words []string) string {
	p := "'" + strings.ReplaceAll(program, "'", `'\''`) + "'"
	return "[ ! -x " + p + " ] || " + p + " " + strings.Join(words, " ")
}

func guardedPowerShell(program string, words []string) string {
	return fmt.Sprintf("if (Test-Path -LiteralPath %s) { $input | & %s %s; exit $LASTEXITCODE }",
		quoted(program), quoted(program), strings.Join(words, " "))
}

// openCodePlugin works in OpenCode 2 and, from 1.18.29, in OpenCode 1.
//
//go:embed opencode.js
var openCodePlugin string

var hookSpecs = map[string]hookSpec{
	"claude-code": {
		name: "Claude Code hooks", path: homePath(".claude", "settings.json"),
		before: "PreToolUse", matcher: claudeTools,
		hooks: func(_ Env, program string, args []string) map[string][]any {
			run := map[string]any{"command": program, "args": append([]string{"hook"}, args...)}
			later := command(5, run)
			later["async"] = true
			wait := command(43200, run)
			wait["asyncRewake"] = true
			return map[string][]any{
				// Waits in the background after each turn and wakes the session on mail.
				"Stop": {group("", wait)},
				// Compaction can drop what the agent had claimed from its memory.
				"SessionStart": {group("compact", command(5, run))},
				"PreToolUse":   {group(claudeTools, command(5, run))},
				// From a permission prompt until the tool has run, it reads nothing.
				"Notification": {group("permission_prompt", later)},
				"PostToolUse":  {group(claudeTools, later)},
			}
		},
	},
	"codex": {
		name: "Codex hooks", path: homePath(".codex", "hooks.json"),
		note:   "Codex skips new hooks until you trust them: run /hooks in it",
		before: "PreToolUse", matcher: codexTools,
		hooks: func(_ Env, program string, args []string) map[string][]any {
			words := append([]string{"hook", "codex"}, args...)
			run := map[string]any{"command": line(program, false, words...)}
			wake := command(43200, map[string]any{"command": line(program, false, append(words, "wake")...), "async": true})
			return map[string][]any{
				// The first keeps a turn from ending on unread mail. The other waits in the
				// background and wakes the session, if it runs in Codex's shared server.
				"Stop":              {group("", command(5, run)), group("", wake)},
				"SessionStart":      {group("compact", command(5, run))},
				"PreToolUse":        {group(codexTools, command(5, run))},
				"PermissionRequest": {group("", command(5, run))},
			}
		},
	},
	"gemini": {
		name: "Gemini CLI hooks", path: homePath(".gemini", "settings.json"),
		before: "BeforeTool", matcher: geminiTools,
		hooks: func(e Env, program string, args []string) map[string][]any {
			run := func(event string) map[string]any { // its timeouts are in milliseconds
				return command(5000, map[string]any{"command": line(program, e.GOOS == "windows", hookArgs("gemini", event, args)...)})
			}
			return map[string][]any{
				"BeforeTool":   {group(geminiTools, run("PreToolUse"))},
				"AfterTool":    {group(geminiTools, run("PostToolUse"))},
				"AfterAgent":   {group("", run("Stop"))},
				"Notification": {group("ToolPermission", run("Notification"))},
			}
		},
	},
	"cursor": {
		name: "Cursor hooks", path: homePath(".cursor", "hooks.json"), flat: true,
		before: "preToolUse", matcher: cursorTools,
		hooks: func(e Env, program string, args []string) map[string][]any {
			run := func(event, matcher string) map[string]any {
				h := command(5, map[string]any{"command": line(program, e.GOOS == "windows", hookArgs("cursor", event, args)...)})
				if matcher != "" {
					h["matcher"] = matcher
				}
				return h
			}
			stop := run("Stop", "")
			stop["loop_limit"] = 1
			return map[string][]any{
				"preToolUse":  {run("PreToolUse", cursorTools)},
				"postToolUse": {run("PostToolUse", cursorTools)},
				"stop":        {stop},
			}
		},
	},
	"copilot-cli": {
		name: "Copilot CLI hooks", path: homePath(".copilot", "hooks", "open-board.json"),
		file: func(_ Env, program string, args []string) string {
			run := func(event, matcher string) []any {
				words := hookArgs("copilot-cli", event, args)
				h := map[string]any{"type": "command", "timeoutSec": 5,
					"bash": guardedSh(program, words), "powershell": guardedPowerShell(program, words)}
				if matcher != "" {
					h["matcher"] = matcher
				}
				return []any{h}
			}
			return document(map[string]any{"version": 1, "hooks": map[string]any{
				"preToolUse":   run("PreToolUse", copilotTools),
				"postToolUse":  run("PostToolUse", copilotTools),
				"agentStop":    run("Stop", ""),
				"notification": run("Notification", "permission_prompt"),
			}})
		},
	},
	"opencode": {
		name: "OpenCode plugin", path: homePath(".config", "opencode", "plugins", "open-board.js"),
		note: "restart OpenCode to load it",
		file: func(_ Env, program string, args []string) string {
			list, _ := json.Marshal(append([]string{}, args...))
			name, _ := json.Marshal(program)
			return strings.NewReplacer("%PATH%", program, "%PROGRAM%", string(name), "%ARGS%", string(list)).Replace(openCodePlugin)
		},
	},
	"kiro": {
		name: "Kiro hooks", path: homePath(".kiro", "hooks", "open-board.json"),
		file: func(e Env, program string, args []string) string {
			run := func(event, matcher string) map[string]any {
				words := hookArgs("kiro", event, args)
				text := guardedSh(program, words)
				if e.GOOS == "windows" {
					// Which shell Kiro uses there is not documented; this suits them all.
					text = line(program, false, words...)
					if !strings.ContainsAny(program, " \t") {
						text = "cmd /c if exist " + program + " " + text
					}
				}
				h := map[string]any{"name": "open-board-" + strings.ToLower(event+matcher), "trigger": event,
					"action": map[string]any{"type": "command", "command": text}, "timeout": 5}
				if matcher != "" {
					h["matcher"] = matcher
				}
				return h
			}
			return document(map[string]any{"version": "v1", "hooks": []any{
				run("PreToolUse", "write"), run("PreToolUse", "shell"), run("UserPromptSubmit", ""),
			}})
		},
	},
	"cline": {
		name: "Cline hooks",
		note: "Cline is warned about a locked file, not stopped",
		path: func(e Env) string {
			name := "PreToolUse"
			if e.GOOS == "windows" {
				name += ".ps1"
			}
			return filepath.Join(e.Documents, "Cline", "Hooks", name)
		},
		file: func(e Env, program string, args []string) string {
			words := hookArgs("cline", "PreToolUse", args)
			if e.GOOS == "windows" {
				return fmt.Sprintf("# Written by ob install; ob install --client cline --remove deletes it.\n"+
					"$OutputEncoding = [Text.UTF8Encoding]::new($false)\n"+
					"if (Test-Path -LiteralPath %s) { [Console]::In.ReadToEnd() | & %s %s } else { '{\"cancel\":false}' }\n",
					quoted(program), quoted(program), strings.Join(words, " "))
			}
			return "#!/bin/sh\n# Written by ob install; ob install --client cline --remove deletes it.\n" + guardedSh(program, words) + "\n"
		},
	},
}

func document(v any) string {
	data, _ := marshal(v) // maps of strings and numbers cannot fail
	return string(data)
}

// inFile finds the program that a hook file of ours runs.
var inFile = regexp.MustCompile(`(?i)([^'"\s][^'"\n]*?[/\\]ob(?:\.exe)?)(?:\\?['"])? hook ([a-z-]+) `)

func programIn(content, client string) string {
	for _, m := range inFile.FindAllStringSubmatch(content, -1) {
		if m[2] == client {
			program := strings.ReplaceAll(m[1], `\\`, `\`)
			// "cmd /c if exist <program> <program> hook"
			if i := strings.LastIndex(program, " "); strings.HasPrefix(program, "cmd /c ") {
				program = program[i+1:]
			}
			return program
		}
	}
	return ""
}

// applyHookFile writes or deletes a file that holds nothing but our hooks. One
// that somebody else wrote under its name is left alone.
func applyHookFile(res Result, spec hookSpec, client, content string, remove, dryRun bool) Result {
	res.Snippet = content
	if dryRun {
		res.Status = "dry-run"
		return res
	}
	raw, exists, err := readFile(res.Path)
	switch {
	case err != nil:
		res.Status, res.Detail = "manual", err.Error()
	case exists && programIn(raw, client) == "":
		if res.Status = "absent"; !remove {
			res.Status, res.Detail = "manual", res.Path+" has a hook of yours, which this one would replace; merge them yourself"
		}
	case remove && !exists:
		res.Status = "absent"
	case remove:
		res.Status = "removed"
		if err := os.Remove(res.Path); err != nil {
			res.Status, res.Detail = "manual", err.Error()
		}
	case raw == content:
		res.Status = "unchanged"
	default:
		res.Status, res.Detail = "written", spec.note
		if err := writeFile(res.Path, content); err != nil {
			res.Status, res.Detail = "manual", err.Error()
		} else if client == "cline" {
			_ = os.Chmod(res.Path, 0o755)
		}
	}
	return res
}
