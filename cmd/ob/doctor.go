package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Yash-Awasthi/open-board/pkg/install"
)

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// cmdDoctor looks for what fails in silence: hooks that cannot start let every
// edit through, and an app without the server never joins the board.
func cmdDoctor(g global, args []string) int {
	if len(args) > 0 {
		return misuse("doctor takes no arguments")
	}
	checks := examine(newAPIClient(g), install.SystemEnv())
	broken := 0
	for _, c := range checks {
		if !c.OK {
			broken++
		}
	}
	if g.json {
		printJSON(map[string]any{"checks": checks, "broken": broken})
	} else {
		for _, c := range checks {
			mark := "ok  "
			if !c.OK {
				mark = "FIX "
			}
			fmt.Println(mark + c.Name + ": " + c.Detail)
			if !c.OK && c.Fix != "" {
				fmt.Println("      " + c.Fix)
			}
		}
	}
	return min(broken, 1)
}

func examine(c *apiClient, env install.Env) []check {
	var out []check
	var health struct {
		Version string `json:"version"`
		Dir     string `json:"dir"`
	}
	switch err := c.do(http.MethodGet, "/api/health", nil, &health); {
	case err != nil:
		out = append(out, check{"broker", false, "not reachable at " + c.base, "ob up"})
	case health.Version != version:
		out = append(out, check{"broker", false, "runs version " + health.Version + ", this is " + version, "ob down, then ob up"})
	default:
		out = append(out, check{"broker", true, c.base + ", data in " + health.Dir, ""})
	}

	var joined, without []string
	for _, client := range install.Clients() {
		if !client.Installed(env) {
			continue
		}
		if client.Registered(env, install.ServerName("open-board")) {
			joined = append(joined, client.ID)
		} else {
			without = append(without, client.ID)
		}
	}
	if len(joined) == 0 {
		out = append(out, check{"apps", false, "none is connected", "ob install"})
	} else {
		detail := "connected: " + strings.Join(joined, ", ")
		if len(without) > 0 {
			detail += "; not connected: " + strings.Join(without, ", ")
		}
		out = append(out, check{"apps", true, detail, ""})
	}

	for _, client := range install.Clients() {
		if !install.HasHooks(client.ID) {
			continue
		}
		fix := "ob install --client " + client.ID + " --hooks, then restart " + client.Name
		switch command, problems := install.CheckHooks(env, client.ID); {
		case len(problems) > 0:
			out = append(out, check{"hooks", false, client.Name + ": " + strings.Join(problems, "; "), fix})
		case command != "":
			out = append(out, check{"hooks", true, client.Name + " runs " + command, ""})
		case slices.Contains(joined, client.ID):
			out = append(out, check{"hooks", false, client.Name + ": not installed, so locks do not stop its edits", fix})
		}
	}

	if path, err := guardHook(); err == nil {
		old, _ := os.ReadFile(path)
		detail := "off in this repository (ob guard on checks commits against locks)"
		if isGuard(old) {
			detail = "on in " + filepath.Dir(filepath.Dir(path))
		}
		out = append(out, check{"guard", true, detail, ""})
	}
	return out
}
