package main

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// repo runs git in one folder, whatever repository the environment points to:
// inside a git hook that may be another one.
type repo string

var gitRouting = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_PREFIX", "GIT_NAMESPACE"}

func (r repo) command(args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", string(r)}, args...)...)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		return slices.Contains(gitRouting, strings.ToUpper(name))
	}), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	return cmd
}

// git returns what git prints. Its error holds what git said was wrong.
func (r repo) git(args ...string) (string, error) { return r.feed("", args...) }

func (r repo) feed(stdin string, args ...string) (string, error) {
	cmd := r.command(args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if said := strings.TrimSpace(string(exit.Stderr)); said != "" {
			err = &gitError{said: said, code: exit.ExitCode()}
		}
	}
	return strings.TrimRight(string(out), "\r\n"), err
}

type gitError struct {
	said string
	code int
}

func (e *gitError) Error() string { return "git: " + e.said }

// patient is git for commands that may reach over the network and hang there.
func (r repo) patient(limit time.Duration, args ...string) (string, error) {
	cmd := r.command(args...)
	var said, out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &said
	// Helpers that git started may keep the pipes open after it is gone.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return "", err
	}
	timer := time.AfterFunc(limit, func() { _ = cmd.Process.Kill() })
	err := cmd.Wait()
	switch {
	case !timer.Stop():
		return "", errors.New("git: no answer after " + limit.String())
	case err != nil:
		return "", &gitError{said: strings.TrimSpace(said.String()), code: cmd.ProcessState.ExitCode()}
	}
	return strings.TrimRight(out.String(), "\r\n"), nil
}

func lines(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' })
}

// mainBranch names what work in the repository is merged into, as origin has it
// if there is one.
func (r repo) mainBranch() string {
	if ref, err := r.git("symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && ref != "" {
		return ref
	}
	for _, name := range []string{"origin/main", "origin/master", "main", "master"} {
		if _, err := r.git("rev-parse", "--verify", "--quiet", name+"^{commit}"); err == nil {
			return name
		}
	}
	return ""
}
