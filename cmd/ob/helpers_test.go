package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/Yash-Awasthi/open-board/pkg/proof"
	"github.com/Yash-Awasthi/open-board/pkg/wake"
)

func TestWakeAndCheckKeepTheirRules(t *testing.T) {
	board, folder := t.TempDir(), t.TempDir()
	t.Chdir(folder)
	if out, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	if code := cmdCheck([]string{"on", "--dir", board, "--minutes", "2", "--", "go", "version"}); code != 0 {
		t.Fatalf("check on: exit %d", code)
	}
	checks, err := proof.Load(board + "/check.json")
	if err != nil || len(checks.Projects) != 1 {
		t.Fatalf("check.json: %v %v", checks, err)
	}
	for _, r := range checks.Projects {
		if strings.Join(r.Command, " ") != "go version" || r.Minutes != 2 || r.Everyone || r.Dir == "" {
			t.Fatalf("rule: %+v", r)
		}
	}
	for _, args := range [][]string{{"on"}, {"off", "--", "x"}, {"sideways"}, {"on", "--minutes", "0", "--", "go"}} {
		if code := cmdCheck(append([]string{"--dir", board}, args...)); code == 0 {
			t.Errorf("check %v should be refused", args)
		}
	}
	if code := cmdCheck([]string{"on", "--dir", board, "--", "nosuchprogram-ob"}); code == 0 {
		t.Error("a program that is not there should be refused")
	}
	if first, again := cmdCheck([]string{"off", "--dir", board}), cmdCheck([]string{"off", "--dir", board}); first != 0 || again == 0 {
		t.Errorf("check off twice: %d, %d", first, again)
	}

	headless["fake"] = []string{os.Args[0], "-p", wakePrompt}
	defer delete(headless, "fake")
	if code := cmdWake([]string{"@Cheap", "on", "--dir", board, "--app", "fake", "--per-hour", "3", "--", "--model", "small"}); code != 0 {
		t.Fatalf("wake on: exit %d", code)
	}
	rules, err := wake.Load(board + "/wake.json")
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := rules.Rule("cheap"); !ok || r.PerHour != 3 || r.Dir != mustDir(t) || strings.Join(r.Args[len(r.Args)-2:], " ") != "--model small" {
		t.Fatalf("rule: %+v", r)
	}
	for _, args := range [][]string{{"cheap"}, {"cheap", "maybe"}, {"cheap", "on"}, {"nobody", "off"}, {"cheap", "on", "--app", "fake", "--in", "nosuchfolder"}} {
		if code := cmdWake(append([]string{"--dir", board}, args...)); code == 0 {
			t.Errorf("wake %v should be refused", args)
		}
	}
	if code := cmdWake([]string{"cheap", "off", "--dir", board}); code != 0 {
		t.Fatalf("wake off: exit %d", code)
	}
}

func mustDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
