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

// HasHooks reports whether ApplyHooks knows the client.
func HasHooks(client string) bool { return hookSpecs[client].name != "" }

// CheckHooks returns the program the client's installed hooks run, empty without
// any, and what is wrong with them.
func CheckHooks(e Env, client string) (command string, problems []string) {
	spec := hookSpecs[client]
	path := spec.path(e)
	raw, _, err := readFile(path)
	if err != nil {
		return "", []string{err.Error()}
	}
	if spec.file != nil {
		if command = programIn(raw, client); command == "" {
			return "", nil
		}
		if _, err := os.Stat(command); err != nil {
			problems = append(problems, command+" does not exist")
		}
		return command, problems
	}
	var doc struct {
		Hooks map[string][]any `json:"hooks"`
	}
	if raw = strings.TrimPrefix(raw, "\ufeff"); strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return "", []string{"cannot parse " + filepath.Base(path) + ": " + err.Error()}
		}
	}
	for _, event := range slices.Sorted(maps.Keys(spec.hooks(e, "", nil))) {
		found := false
		for _, entry := range doc.Hooks[event] {
			group, _ := entry.(map[string]any)
			list := []any{entry}
			if !spec.flat {
				list, _ = group["hooks"].([]any)
			}
			for _, h := range list {
				program := ourProgram(h)
				if program == "" {
					continue
				}
				found, command = true, program
				if matcher, _ := group["matcher"].(string); event == spec.before && matcher != spec.matcher {
					problems = append(problems, event+" covers only "+matcher)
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
	path := spec.path(e)
	res := Result{Client: client, Name: spec.name, Path: path, Format: "hooks"}
	manual := func(err error) Result {
		res.Status, res.Detail = "manual", err.Error()
		return res
	}

	if spec.file != nil {
		return applyHookFile(res, spec, client, spec.file(e, command, args), remove, dryRun)
	}
	ours := spec.hooks(e, command, args)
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
		groups = withoutOurs(groups, spec.flat)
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
		if spec.flat && doc["version"] == nil {
			doc["version"] = 1
		}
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
func withoutOurs(groups []any, flat bool) []any {
	var kept []any
	for _, g := range groups {
		if flat {
			if ourProgram(g) == "" {
				kept = append(kept, g)
			}
			continue
		}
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
var commandLine = regexp.MustCompile(`^(?:& )?(?:"([^"]+)"|(\S+)) hook( |$)`)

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
