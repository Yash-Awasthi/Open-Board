package main

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Yash-Awasthi/open-board/pkg/mcp"
	"github.com/Yash-Awasthi/open-board/pkg/proof"
)

// cmdCheck sets the command that work on this repository must pass to be done.
func cmdCheck(args []string) int {
	const usage = "usage: ob check [list] | on [--everyone] [--minutes 15] -- <command that tests the project> | off"
	var command []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, command = args[:i], args[i+1:]
	}
	fs := newFlags("check")
	dir := fs.String("dir", defaultDir(), "board directory")
	everyone := fs.Bool("everyone", false, "check the work of all agents, not only of helpers")
	minutes := fs.Int("minutes", proof.DefaultMinutes, "how long it may take")
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	path := filepath.Join(*dir, "check.json")
	cfg, err := proof.Load(path)
	if err != nil {
		return fail(err)
	}
	op := "list"
	if len(pos) > 0 {
		op = pos[0]
	}
	if len(pos) > 1 || !slices.Contains([]string{"list", "on", "off"}, op) || (op == "on") != (len(command) > 0) || *minutes < 1 {
		return misuse(usage)
	}
	if op == "list" {
		if len(cfg.Projects) == 0 {
			fmt.Println("no work is checked; ob check on -- <command> starts it for this repository")
		}
		for _, name := range slices.Sorted(maps.Keys(cfg.Projects)) {
			rule, whose := cfg.Projects[name], "helpers"
			if rule.Everyone {
				whose = "everyone"
			}
			fmt.Printf("%s  %s  for %s, in %s\n", name, strings.Join(rule.Command, " "), whose, rule.Dir)
		}
		return 0
	}

	project := mcp.Project(".")
	if project == "" {
		return fail(fmt.Errorf("this folder is not a repository"))
	}
	if op == "off" {
		if _, ok := cfg.Projects[project]; !ok {
			return fail(fmt.Errorf("work on %s is not checked", project))
		}
		delete(cfg.Projects, project)
	} else {
		if !strings.ContainsAny(command[0], `/\`) {
			if _, err := exec.LookPath(command[0]); err != nil {
				return fail(err)
			}
		}
		top, err := os.Getwd()
		if err != nil {
			return fail(err)
		}
		if out, err := repo(".").git("rev-parse", "--show-toplevel"); err == nil {
			top = filepath.FromSlash(out)
		}
		cfg.Projects[project] = proof.Rule{Command: command, Dir: top, Everyone: *everyone, Minutes: *minutes}
	}
	if err := cfg.Save(path); err != nil {
		return fail(err)
	}
	if op == "off" {
		fmt.Printf("work on %s is done when its agent says so\n", project)
	} else {
		fmt.Printf("work on %s is done once `%s` passes\n", project, strings.Join(command, " "))
	}
	return 0
}
