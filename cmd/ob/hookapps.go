package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
	"github.com/Yash-Awasthi/open-board/pkg/shellwrites"
)

// hookApp is how an app other than Claude Code and Codex takes a hook's answer.
type hookApp struct {
	// refuse stops the tool call, or where that is not known to be safe, warns.
	refuse func(reason string) (out any, exit int)
	// inform adds text to what the model reads.
	inform func(text string) any
	// goOn keeps a turn from ending; nil where the app cannot.
	goOn func(text string) any
	// idle is what the app gets when there is nothing to say.
	idle any
	// early means that inform works before a tool call, so there is no hook after it.
	early bool
	// elsewhere means that hooks may run in another process than the MCP server's.
	elsewhere bool
}

var hookApps = map[string]hookApp{
	"gemini": {
		refuse: func(reason string) (any, int) { return map[string]any{"decision": "deny", "reason": reason}, 0 },
		inform: func(text string) any {
			return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "AfterTool", "additionalContext": text}}
		},
		goOn: func(text string) any { return map[string]any{"decision": "deny", "reason": text} },
		idle: map[string]any{},
	},
	"cursor": {
		refuse: func(reason string) (any, int) {
			return map[string]any{"permission": "deny", "user_message": reason, "agent_message": reason}, 0
		},
		inform:    func(text string) any { return map[string]any{"additional_context": text} },
		goOn:      func(text string) any { return map[string]any{"followup_message": text} },
		idle:      map[string]any{},
		elsewhere: true,
	},
	"copilot-cli": {
		refuse: func(reason string) (any, int) {
			return map[string]any{"permissionDecision": "deny", "permissionDecisionReason": reason}, 0
		},
		inform: func(text string) any { return map[string]any{"additionalContext": text} },
		goOn:   func(text string) any { return map[string]any{"decision": "block", "reason": text} },
		idle:   map[string]any{},
	},
	"opencode": { // a plugin of ours asks, and does what the answer says
		refuse:    func(reason string) (any, int) { return map[string]any{"refuse": reason}, 0 },
		inform:    func(text string) any { return map[string]any{"news": text} },
		idle:      map[string]any{},
		elsewhere: true,
	},
	"kiro": { // plain text: stdout is context, and stderr with a failure is the reason
		refuse: func(reason string) (any, int) { return reason, 2 },
		inform: func(text string) any { return text },
		early:  true,
	},
	"cline": {
		// "cancel" may end the whole task rather than the one call.
		refuse: func(reason string) (any, int) {
			return map[string]any{"cancel": false, "contextModification": reason + " Undo your change if it went through."}, 0
		},
		inform: func(text string) any { return map[string]any{"cancel": false, "contextModification": text} },
		idle:   map[string]any{"cancel": false},
		early:  true,
	},
}

// appInput holds what the apps call the same few things.
type appInput struct {
	SessionID      string   `json:"session_id"`
	SessionID2     string   `json:"sessionId"`
	ConversationID string   `json:"conversation_id"`
	TaskID         string   `json:"taskId"`
	CWD            string   `json:"cwd"`
	Roots          []string `json:"workspace_roots"`
	Roots2         []string `json:"workspaceRoots"`

	ToolName  string          `json:"tool_name"`
	ToolName2 string          `json:"toolName"`
	ToolInput json.RawMessage `json:"tool_input"`
	ToolArgs  json.RawMessage `json:"toolArgs"`
	PreTool   struct {
		ToolName   string          `json:"toolName"`
		Parameters json.RawMessage `json:"parameters"`
	} `json:"preToolUse"`

	Continued bool   `json:"stop_hook_active"`
	Loops     int    `json:"loop_count"`
	Status    string `json:"status"`
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (a appInput) common() hookInput {
	in := hookInput{
		SessionID: first(a.SessionID, a.SessionID2, a.ConversationID, a.TaskID),
		CWD:       first(append(append([]string{a.CWD}, a.Roots...), a.Roots2...)...),
		ToolName:  first(a.ToolName, a.ToolName2, a.PreTool.ToolName),
		Continued: a.Continued || a.Loops > 0,
		AnyShell:  true,
	}
	if in.CWD == "" {
		in.CWD, _ = os.Getwd()
	}
	for _, raw := range []json.RawMessage{a.ToolInput, a.ToolArgs, a.PreTool.Parameters} {
		var text string
		if json.Unmarshal(raw, &text) == nil { // some send the arguments as text
			raw = json.RawMessage(text)
			if !json.Valid(raw) {
				in.ToolInput.Command = text // the bare text of a patch
			}
		}
		var args map[string]any
		if json.Unmarshal(raw, &args) != nil {
			continue
		}
		get := func(names ...string) string {
			for _, n := range names {
				if s, _ := args[n].(string); s != "" {
					return s
				}
			}
			return ""
		}
		in.ToolInput.Command = get("command", "input", "patch", "patchText")
		in.ToolInput.FilePath = get("file_path", "path", "filePath", "target_file", "absolute_path")
		if dir := get("working_directory", "dir_path", "cwd", "workdir"); dir != "" {
			if dir = shellwrites.Native(dir); !filepath.IsAbs(dir) {
				dir = filepath.Join(shellwrites.Native(in.CWD), dir)
			}
			in.CWD = dir
		}
	}
	if strings.EqualFold(in.ToolName, "powershell") {
		in.ToolName = "PowerShell"
	}
	return in
}

// cmdAppHook answers one hook of app. The events go by Claude Code's names, and
// the installed command says which one it is. Anything unexpected lets the app
// carry on.
func cmdAppHook(g global, name, event string) int {
	app := hookApps[name]
	var raw appInput
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 16<<20))
	if err != nil || json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &raw) != nil {
		return 0
	}
	in := raw.common()
	hosts := agents.Ancestors(os.Getppid(), 6)
	c := newAPIClient(g)
	c.http = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		DialContext: (&net.Dialer{Timeout: 300 * time.Millisecond}).DialContext,
	}}
	if app.elsewhere {
		in.App = name
	}

	out := app.idle
	switch event {
	case "PreToolUse":
		in.LocksOnly = !app.early
		refusal, news := beforeTool(c, in, hosts...)
		if refusal != "" {
			reason, exit := app.refuse(refusal)
			if exit != 0 {
				fmt.Fprintln(os.Stderr, reason)
				return exit
			}
			out = reason
		} else if news != "" {
			out = app.inform(news)
		}
	case "PostToolUse", "UserPromptSubmit":
		if _, news := beforeTool(c, in, hosts...); news != "" {
			out = app.inform(news)
		}
	case "Wait": // until there is mail, for an app that can then wake the session
		c.http.Timeout = 5 * time.Minute
		if text := waitForMail(c, in, hosts...); text != "" {
			out = map[string]any{"mail": text}
		}
	case "Notification":
		setAsking(c, in, true, hosts...)
	case "Stop":
		setAsking(c, in, false, hosts...)
		if app.goOn == nil || raw.Status != "" && raw.Status != "completed" { // its user stopped it
			break
		}
		if text := mailAtStop(c, in, hosts...); text != "" {
			out = app.goOn(text)
		}
	}
	switch out := out.(type) {
	case nil:
	case string:
		fmt.Println(out)
	default:
		_ = json.NewEncoder(os.Stdout).Encode(out)
	}
	return 0
}
