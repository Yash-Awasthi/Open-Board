package mcp

import (
	"context"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Project names the git repository dir is in, the same for every clone and
// worktree of it: owner/repo from its remote, else the main folder's name. It
// is empty outside a repository.
func Project(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	git := func(args ...string) string {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if name := repoName(git("config", "--get", "remote.origin.url")); name != "" {
		return name
	}
	if common := git("rev-parse", "--path-format=absolute", "--git-common-dir"); common != "" {
		return strings.ToLower(filepath.Base(strings.TrimSuffix(filepath.ToSlash(common), "/.git")))
	}
	return ""
}

// repoName turns a remote such as git@host:owner/repo.git into owner/repo. A
// remote on this disk names nothing that another clone would share.
func repoName(remote string) string {
	var path string
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		path = u.Path
	} else if host, rest, ok := strings.Cut(remote, ":"); ok && len(host) > 1 && !strings.ContainsAny(host, `/\`) {
		path = rest
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if strings.ContainsAny(path, " \\,") {
		return ""
	}
	return strings.ToLower(path)
}

// project is the repository this session works in, looked up once. A remote
// client's is unknown.
func (s *session) project() string {
	if s.c.PID == 0 {
		return ""
	}
	s.projectOnce.Do(func() { s.projectName = Project(".") })
	return s.projectName
}
