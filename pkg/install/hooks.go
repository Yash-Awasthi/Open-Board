package install

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// hookSpec is how a client takes hooks. They share the layout of the file.
type hookSpec struct {
	name string
	path []string
	// groups are the hooks by event, given the program and its arguments.
	groups func(command string, args []string) map[string][]any
	// matcher is what PreToolUse must cover.
	matcher string
	note    string
}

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

// What PreToolUse covers: the tools that change files, and the one that stops to
// ask the user.
const (
	claudeTools = "Edit|Write|MultiEdit|NotebookEdit|Bash|PowerShell|AskUserQuestion"
	codexTools  = "^(Bash|apply_patch)$"
)

var hookSpecs = map[string]hookSpec{
	"claude-code": {
		name: "Claude Code hooks", path: []string{".claude", "settings.json"},
		matcher: claudeTools,
		groups: func(program string, args []string) map[string][]any {
			run := map[string]any{"command": program, "args": append([]string{"hook"}, args...)}
			wait := command(43200, run)
			wait["asyncRewake"] = true
			return map[string][]any{
				// Waits in the background after each turn and wakes the session on mail.
				"Stop": {group("", wait)},
				// Compaction can drop what the agent had claimed from its memory.
				"SessionStart": {group("compact", command(5, run))},
				"PreToolUse":   {group(claudeTools, command(5, run))},
				"PostToolUse":  {group("AskUserQuestion", command(5, run))},
			}
		},
	},
	"codex": {
		name: "Codex hooks", path: []string{".codex", "hooks.json"},
		matcher: codexTools,
		note:    "Codex skips new hooks until you trust them: run /hooks in it",
		groups: func(program string, args []string) map[string][]any {
			// Codex takes one command line. Quotes only where needed: PowerShell would
			// print a quoted path rather than run it.
			if strings.ContainsAny(program, " \t") {
				program = `"` + program + `"`
			}
			run := map[string]any{"command": strings.Join(append([]string{program, "hook", "codex"}, args...), " ")}
			return map[string][]any{
				// Cannot wake an idle session, only keep a turn from ending on unread mail.
				"Stop":         {group("", command(5, run))},
				"SessionStart": {group("compact", command(5, run))},
				"PreToolUse":   {group(codexTools, command(5, run))},
			}
		},
	},
}

// HasHooks reports whether ApplyHooks knows the client.
func HasHooks(client string) bool { return hookSpecs[client].name != "" }

// CheckHooks returns the program the client's installed hooks run, empty without
// any, and what is wrong with them.
func CheckHooks(e Env, client string) (command string, problems []string) {
	spec := hookSpecs[client]
	path := filepath.Join(append([]string{e.Home}, spec.path...)...)
	raw, _, err := readFile(path)
	if err != nil {
		return "", []string{err.Error()}
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []any  `json:"hooks"`
		} `json:"hooks"`
	}
	if raw = strings.TrimPrefix(raw, "\ufeff"); strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return "", []string{"cannot parse " + filepath.Base(path) + ": " + err.Error()}
		}
	}
	for _, event := range slices.Sorted(maps.Keys(spec.groups("", nil))) {
		found := false
		for _, group := range doc.Hooks[event] {
			for _, h := range group.Hooks {
				program := ourProgram(h)
				if program == "" {
					continue
				}
				found, command = true, program
				if event == "PreToolUse" && group.Matcher != spec.matcher {
					problems = append(problems, "PreToolUse covers only "+group.Matcher)
				}
			}
		}
		if !found {
			problems = append(problems, event+" is missing")
		}
	}
	if command == "" {
		return "", nil
	}
	if _, err := os.Stat(command); err != nil {
		problems = append(problems, command+" does not exist")
	}
	return command, problems
}

// Registered reports whether the client's config names the server.
func (c Client) Registered(e Env, name string) bool {
	raw, _, err := readFile(c.Path(e))
	return err == nil && strings.Contains(raw, name)
}

// ApplyHooks adds the Open-Board hooks to the client's user settings, or removes
// them. Hooks that are not ours are left as they are.
func ApplyHooks(e Env, client, command string, args []string, remove, dryRun bool) Result {
	spec := hookSpecs[client]
	path := filepath.Join(append([]string{e.Home}, spec.path...)...)
	res := Result{Client: client, Name: spec.name, Path: path, Format: "hooks"}
	manual := func(err error) Result {
		res.Status, res.Detail = "manual", err.Error()
		return res
	}

	ours := spec.groups(command, args)
	snippet, err := marshal(map[string]any{"hooks": ours})
	if err != nil {
		return manual(err)
	}
	res.Snippet = string(snippet)
	if dryRun {
		res.Status = "dry-run"
		return res
	}

	raw, exists, err := readFile(path)
	if err != nil {
		return manual(err)
	}
	if remove && !exists {
		res.Status = "absent"
		return res
	}
	doc := map[string]any{}
	if text := strings.TrimPrefix(raw, "\ufeff"); strings.TrimSpace(text) != "" {
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			return manual(fmt.Errorf("cannot parse %s: %v (add the snippet manually)", path, err))
		}
	}
	before, _ := json.Marshal(doc)

	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		if doc["hooks"] != nil {
			return manual(fmt.Errorf("hooks in %s is not an object (add the snippet manually)", path))
		}
		hooks = map[string]any{}
	}
	for event, entries := range ours {
		groups, ok := hooks[event].([]any)
		if !ok && hooks[event] != nil {
			return manual(fmt.Errorf("hooks.%s in %s is not a list (add the snippet manually)", event, path))
		}
		groups = withoutOurs(groups)
		if !remove {
			groups = append(groups, entries...)
		}
		if len(groups) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = groups
		}
	}
	if len(hooks) == 0 {
		delete(doc, "hooks")
	} else {
		doc["hooks"] = hooks
	}

	if after, _ := json.Marshal(doc); string(after) == string(before) {
		res.Status = "unchanged"
		return res
	}
	if exists {
		if err := os.WriteFile(path+".bak", []byte(raw), 0o600); err != nil {
			return manual(fmt.Errorf("backup failed: %w", err))
		}
		res.Detail = "backup " + path + ".bak"
	}
	data, err := marshal(doc)
	if err != nil {
		return manual(err)
	}
	if err := writeFile(path, string(data)); err != nil {
		return manual(err)
	}
	res.Status = "written"
	if remove {
		res.Status = "removed"
	} else if spec.note != "" {
		res.Detail = strings.TrimPrefix(res.Detail+"; "+spec.note, "; ")
	}
	return res
}

// withoutOurs drops this program's hooks, and any group that leaves empty.
func withoutOurs(groups []any) []any {
	var kept []any
	for _, g := range groups {
		group, _ := g.(map[string]any)
		list, ok := group["hooks"].([]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		var others []any
		for _, h := range list {
			if ourProgram(h) == "" {
				others = append(others, h)
			}
		}
		if len(others) == len(list) {
			kept = append(kept, g)
		} else if len(others) > 0 {
			group["hooks"] = others
			kept = append(kept, group)
		}
	}
	return kept
}

// commandLine splits the program from the arguments that follow "hook".
var commandLine = regexp.MustCompile(`^(?:"([^"]+)"|(\S+)) hook( |$)`)

// ourProgram returns the program h runs if h is one of this program's hooks.
func ourProgram(h any) string {
	hook, _ := h.(map[string]any)
	program, _ := hook["command"].(string)
	if args, _ := hook["args"].([]any); len(args) == 0 || args[0] != "hook" {
		m := commandLine.FindStringSubmatch(program)
		if m == nil {
			return ""
		}
		program = m[1] + m[2]
	}
	// Not filepath.Base: a config may hold the other OS's separator.
	name := program[strings.LastIndexAny(program, `/\`)+1:]
	if strings.TrimSuffix(strings.ToLower(name), ".exe") != "ob" {
		return ""
	}
	return program
}
