package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/mcp"
	"github.com/Yash-Awasthi/open-board/pkg/slack"
)

// whoAmI names the agent in whose shell this runs, or a person.
func whoAmI(c *apiClient) string {
	if name := envOr("OB_AGENT", os.Getenv("OB_ACTOR")); name != "" {
		return name
	}
	in := hookInput{SessionID: os.Getenv("CLAUDE_CODE_SESSION_ID")}
	if self, _, err := hookSelf(c, in, agents.Ancestors(os.Getppid(), 6)...); err == nil && self != nil {
		return self.Name
	}
	return "human"
}

func cmdMember(g global, op string, args []string) int {
	fs := newFlags(op)
	as := fs.String("as", "", "who does it (default: the agent of this shell, else a person)")
	lead := fs.Bool("lead", false, "invite as a lead")
	room := fs.String("room", "", "room to start in")
	replace := fs.Bool("replace", false, "take the name from a running session")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	needs, usage := 1, "usage: ob "+op+" <agent> [note...]"
	if op == "role" || op == "rename" {
		needs, usage = 2, map[string]string{"role": "usage: ob role <agent> lead|member [note...]", "rename": "usage: ob rename <agent> <new-name>"}[op]
	}
	if len(pos) < needs {
		return misuse("%s", usage)
	}
	c := newAPIClient(g)
	if *as == "" {
		*as = whoAmI(c)
	}
	body := map[string]any{"op": op, "name": pos[0], "by": *as, "note": strings.Join(pos[needs:], " "), "room": *room, "replace": *replace}
	switch {
	case op == "role":
		body["role"] = pos[1]
	case op == "rename":
		body["to"] = pos[1]
	case *lead:
		body["role"] = "lead"
	}
	var out struct {
		Name   string `json:"name"`
		Code   string `json:"code,omitempty"`
		Prompt string `json:"prompt,omitempty"`
	}
	if err := c.do(http.MethodPost, "/api/members", body, &out); err != nil {
		return fail(err)
	}
	if g.json {
		return printJSON(out)
	}
	switch op {
	case "invite":
		fmt.Printf("Paste this into the chat, within the hour. It works once.\n\n%s\n", out.Prompt)
	case "role":
		fmt.Printf("%s is %s\n", out.Name, map[bool]string{true: "a lead", false: "an ordinary member"}[pos[1] == "lead"])
	default:
		fmt.Printf("%s: %s\n", map[string]string{"rename": "renamed", "retire": "retired", "restore": "restored"}[op], out.Name)
	}
	return 0
}

func cmdSlack(args []string) int {
	fs := newFlags("slack")
	dir := fs.String("dir", defaultDir(), "board directory")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	if len(pos) != 1 || pos[0] != "check" {
		return misuse("usage: ob slack check [--dir <board directory>]")
	}
	path := filepath.Join(*dir, "slack.json")
	cfg, err := slack.Load(path)
	if err == nil && cfg == nil {
		err = fmt.Errorf("there is no %s; docs/SLACK.md says how to write it", path)
	}
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := slack.Check(ctx, cfg); err != nil {
		return fail(err)
	}
	fmt.Printf("sent a test message. Commands run in these folders will be shown there in full:\n  %s\nRestart the broker (ob down, ob up) for changes to take effect.\n", strings.Join(cfg.Projects, "\n  "))
	return 0
}

func cmdNotes(g global, args []string) int {
	if pos, ok := parse(newFlags("notes"), args); !ok || len(pos) > 0 {
		return misuse("usage: ob notes")
	}
	project := mcp.Project(".")
	if project == "" {
		return misuse("this is not a git repository")
	}
	var out struct {
		Memories []db.Memory `json:"memories"`
	}
	if err := newAPIClient(g).do(http.MethodGet, "/api/memories?project="+url.QueryEscape(project), nil, &out); err != nil {
		return fail(err)
	}
	if g.json {
		return printJSON(out)
	}
	if len(out.Memories) == 0 {
		fmt.Println("nothing is kept; add with: ob post chat \"remember: <name>: <fact>\"")
	}
	for _, m := range out.Memories {
		fmt.Printf("%s: %s (%s)\n", m.Key, m.Text, m.Author)
	}
	return 0
}
