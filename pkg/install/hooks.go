package install

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HookClient is the only client whose hooks can wake an idle session.
const HookClient = "claude-code"

// toolMatcher names the tools that change files.
const toolMatcher = "Edit|Write|MultiEdit|NotebookEdit|Bash|PowerShell"

// CheckHooks returns the program the installed hooks run, empty without any, and
// what is wrong with them.
func CheckHooks(e Env) (command string, problems []string) {
	raw, _, err := readFile(filepath.Join(e.Home, ".claude", "settings.json"))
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
			return "", []string{"cannot parse settings.json: " + err.Error()}
		}
	}
	for _, event := range []string{"PreToolUse", "SessionStart", "Stop"} {
		found := false
		for _, group := range doc.Hooks[event] {
			for _, h := range group.Hooks {
				if !isOurHook(h) {
					continue
				}
				found = true
				command = h.(map[string]any)["command"].(string)
				if event == "PreToolUse" && group.Matcher != toolMatcher {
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

// ApplyHooks adds the Open-Board hooks to Claude Code's user settings, or
// removes them. Hooks that are not ours are left as they are.
func ApplyHooks(e Env, command string, args []string, remove, dryRun bool) Result {
	path := filepath.Join(e.Home, ".claude", "settings.json")
	res := Result{Client: HookClient, Name: "Claude Code hooks", Path: path, Format: "hooks"}
	manual := func(err error) Result {
		res.Status, res.Detail = "manual", err.Error()
		return res
	}

	hook := func(extra map[string]any) map[string]any {
		h := map[string]any{"type": "command", "command": command, "args": append([]string{"hook"}, args...)}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	ours := map[string]any{
		// Waits in the background after each turn and wakes the session on mail.
		"Stop": map[string]any{"hooks": []any{hook(map[string]any{"asyncRewake": true, "timeout": 43200})}},
		// Compaction can drop what the agent had claimed from its memory.
		"SessionStart": map[string]any{"matcher": "compact", "hooks": []any{hook(map[string]any{"timeout": 5})}},
		"PreToolUse": map[string]any{"matcher": toolMatcher,
			"hooks": []any{hook(map[string]any{"timeout": 5})}},
	}
	shown := map[string]any{}
	for event, group := range ours {
		shown[event] = []any{group}
	}
	snippet, err := marshal(map[string]any{"hooks": shown})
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
	for event, entry := range ours {
		groups, ok := hooks[event].([]any)
		if !ok && hooks[event] != nil {
			return manual(fmt.Errorf("hooks.%s in %s is not a list (add the snippet manually)", event, path))
		}
		groups = withoutOurs(groups)
		if !remove {
			groups = append(groups, entry)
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
			if !isOurHook(h) {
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

func isOurHook(h any) bool {
	hook, _ := h.(map[string]any)
	command, _ := hook["command"].(string)
	args, _ := hook["args"].([]any)
	// Not filepath.Base: a config may hold the other OS's separator.
	name := command[strings.LastIndexAny(command, `/\`)+1:]
	return len(args) > 0 && args[0] == "hook" && strings.TrimSuffix(strings.ToLower(name), ".exe") == "ob"
}
