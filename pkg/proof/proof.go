// Package proof runs the command that finished work on a repository must pass. The
// user of this machine sets it, never the board: whoever may write a message would
// otherwise choose what runs here.
package proof

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
)

// DefaultMinutes is how long a check may take.
const DefaultMinutes = 15

// tailBytes is how much of the output of a failed check is told.
const tailBytes = 1500

// Rule is the check of one repository.
type Rule struct {
	Command []string `json:"command"`
	Dir     string   `json:"dir"`
	// Everyone includes agents that are no helpers.
	Everyone bool `json:"everyone,omitempty"`
	Minutes  int  `json:"minutes,omitempty"`
}

// Config maps a repository, such as owner/repo, to its check.
type Config struct {
	Projects map[string]Rule `json:"projects"`
}

// Load reads the config at path. Without a file nothing is checked.
func Load(path string) (*Config, error) {
	cfg := &Config{}
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, cfg)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if cfg.Projects == nil {
		cfg.Projects = map[string]Rule{}
	}
	return cfg, nil
}

// Save writes the config, replacing the file at once so that no reader sees half.
func (c *Config) Save(path string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// Folder is where an agent that works in a folder called name has its files: the
// worktree of that name, or else the folder of the rule.
func (r Rule) Folder(name string) string {
	if name == "" || strings.EqualFold(filepath.Base(r.Dir), name) {
		return r.Dir
	}
	out, err := exec.Command("git", "-C", r.Dir, "worktree", "list", "--porcelain").Output()
	if err != nil {
		return r.Dir
	}
	for _, line := range strings.Split(string(out), "\n") {
		path, ok := strings.CutPrefix(strings.TrimSpace(line), "worktree ")
		if ok && strings.EqualFold(filepath.Base(filepath.FromSlash(path)), name) {
			return filepath.FromSlash(path)
		}
	}
	return r.Dir
}

// Timeout is how long the check may take.
func (r Rule) Timeout() time.Duration {
	if r.Minutes > 0 {
		return time.Duration(r.Minutes) * time.Minute
	}
	return DefaultMinutes * time.Minute
}

// Run runs the check in dir. When it does not pass, said is the end of its output.
func (r Rule) Run(ctx context.Context, dir string) (said string, err error) {
	if len(r.Command) == 0 {
		return "", errors.New("the check has no command")
	}
	ctx, cancel := context.WithTimeout(ctx, r.Timeout())
	defer cancel()
	program := r.Command[0]
	if strings.ContainsAny(program, `/\`) && !filepath.IsAbs(program) {
		program = filepath.Join(dir, program)
	}
	cmd := exec.CommandContext(ctx, program, r.Command[1:]...)
	cmd.Dir = dir
	// On Windows what it started would go on after it.
	cmd.Cancel = func() error { return agents.TerminatePID(cmd.Process.Pid) }
	cmd.WaitDelay = 5 * time.Second
	var out tail
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("it took longer than %s", r.Timeout())
	}
	return out.String(), err
}

// tail keeps the end of what is written to it.
type tail struct{ data []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if over := len(t.data) - tailBytes; over > 0 {
		t.data = append(t.data[:0], t.data[over:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.TrimSpace(strings.ToValidUTF8(string(t.data), "")) }
