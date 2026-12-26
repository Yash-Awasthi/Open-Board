// Package wake launches a sleeping agent when a message mentions it, so idle
// agents cost nothing until someone needs them. Wake is opt-in: without a
// config file the broker never starts a process.
package wake

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
)

// DefaultCooldown stops a chatty thread from spawning an agent on every line.
const DefaultCooldown = 60 * time.Second

// Agent is one wake rule: a manifest id, or an explicit command.
type Agent struct {
	Manifest        string   `json:"manifest,omitempty"`
	Command         string   `json:"command,omitempty"`
	Args            []string `json:"args,omitempty"`
	CooldownSeconds int      `json:"cooldown_seconds,omitempty"`
	// Dir is the folder a command runs in, and PerHour how often it may start.
	Dir     string `json:"dir,omitempty"`
	PerHour int    `json:"per_hour,omitempty"`
}

// Config maps an agent name to how it starts.
type Config struct {
	Agents map[string]Agent `json:"agents"`
}

// Load reads a wake config. A missing file is not an error: wake is optional.
func Load(path string) (*Config, error) {
	cfg := &Config{Agents: map[string]Agent{}}
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("read wake config: %w", err)
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse wake config %s: %w", path, err)
	}
	normalized := make(map[string]Agent, len(cfg.Agents))
	for name, rule := range cfg.Agents {
		normalized[normalize(name)] = rule
	}
	cfg.Agents = normalized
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

func normalize(name string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "@"))
}

// Rule returns the wake rule for an agent name.
func (c *Config) Rule(name string) (Agent, bool) {
	if c == nil || c.Agents == nil {
		return Agent{}, false
	}
	rule, ok := c.Agents[normalize(name)]
	return rule, ok
}

// Launcher starts agents for mentions, at most once per cooldown.
type Launcher struct {
	cfg      *Config
	registry *agents.Registry
	dir      string
	clock    func() time.Time
	// Supervisor, when set, launches manifest rules itself so their exits can
	// be supervised and their tasks requeued after a failure.
	Supervisor *agents.Supervisor
	// Failed, when set, hears of a started command that ended with an error.
	Failed func(agent, channel, thread string, err error)

	mu      sync.Mutex
	last    map[string]time.Time
	starts  map[string][]time.Time // in the past hour
	running map[string]bool

	path string // of the file cfg came from, if it is followed
	read time.Time
}

// Follow makes the launcher take over changes to the config file at path.
func (l *Launcher) Follow(path string) {
	l.path = path
	if info, err := os.Stat(path); err == nil {
		l.read = info.ModTime()
	}
}

// config is the present one. A file that cannot be read changes nothing.
func (l *Launcher) config() *Config {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" {
		return l.cfg
	}
	info, err := os.Stat(l.path)
	if err != nil || info.ModTime().Equal(l.read) {
		return l.cfg
	}
	if cfg, err := Load(l.path); err == nil {
		l.cfg, l.read = cfg, info.ModTime()
	}
	return l.cfg
}

// Starts reports whether a message to name can start it.
func (l *Launcher) Starts(name string) bool {
	if l == nil {
		return false
	}
	_, ok := l.config().Rule(name)
	return ok
}

// NewLauncher builds a launcher. dir is the board directory that holds logs.
func NewLauncher(cfg *Config, registry *agents.Registry, dir string) *Launcher {
	return &Launcher{cfg: cfg, registry: registry, dir: dir, clock: time.Now, last: map[string]time.Time{}, starts: map[string][]time.Time{}, running: map[string]bool{}}
}

// Enabled reports whether any wake rule exists.
func (l *Launcher) Enabled() bool {
	if l == nil {
		return false
	}
	cfg := l.config()
	return cfg != nil && len(cfg.Agents) > 0
}

// Wake starts an agent for a mention. It returns false when no rule matches or
// the agent is cooling down. The caller decides whether the agent is already
// working.
func (l *Launcher) Wake(agentName, channel, thread, message string) (bool, error) {
	if !l.Enabled() {
		return false, nil
	}
	rule, ok := l.config().Rule(agentName)
	if !ok {
		return false, nil
	}

	cooldown := DefaultCooldown
	if rule.CooldownSeconds > 0 {
		cooldown = time.Duration(rule.CooldownSeconds) * time.Second
	}
	name := normalize(agentName)
	now := l.clock()
	l.mu.Lock()
	if last, seen := l.last[name]; l.running[name] || seen && now.Sub(last) < cooldown {
		l.mu.Unlock()
		return false, nil
	}
	recent := slices.DeleteFunc(l.starts[name], func(at time.Time) bool { return now.Sub(at) >= time.Hour })
	if rule.PerHour > 0 && len(recent) >= rule.PerHour {
		l.starts[name] = recent
		l.mu.Unlock()
		return false, nil
	}
	l.last[name], l.starts[name] = now, append(recent, now)
	l.mu.Unlock()

	vars := map[string]string{
		"agent":   name,
		"channel": channel,
		"thread":  thread,
		"message": oneLine(message, 500),
	}
	if l.Supervisor != nil && rule.Manifest != "" {
		if l.Supervisor.Running(name) {
			return false, nil
		}
		args := append([]string(nil), rule.Args...)
		for i := range args {
			args[i] = substitute(args[i], vars)
		}
		p, err := l.Supervisor.Start(rule.Manifest, args, channel, thread, message)
		if err != nil {
			return false, err
		}
		return p != nil, nil
	}

	command, args, err := l.resolve(rule)
	if err != nil {
		return false, err
	}
	for i := range args {
		args[i] = substitute(args[i], vars)
	}

	logDir := filepath.Join(l.dir, channel, "agents")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return false, err
	}
	logPath := filepath.Join(logDir, name+"-wake.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return false, err
	}
	fmt.Fprintf(logFile, "\n--- %s wake for %s/%s ---\n", now.Format(time.RFC3339), channel, thread)

	cmd := exec.Command(command, args...)
	cmd.Dir = rule.Dir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return false, fmt.Errorf("wake %s: %w", name, err)
	}
	l.mu.Lock()
	l.running[name] = true
	l.mu.Unlock()
	go func() {
		err := cmd.Wait()
		logFile.Close()
		l.mu.Lock()
		delete(l.running, name)
		l.mu.Unlock()
		if err != nil && l.Failed != nil {
			l.Failed(name, channel, thread, err)
		}
	}()
	return true, nil
}

func (l *Launcher) resolve(rule Agent) (string, []string, error) {
	if rule.Command != "" {
		return rule.Command, append([]string(nil), rule.Args...), nil
	}
	if rule.Manifest == "" {
		return "", nil, fmt.Errorf("wake rule needs a command or a manifest")
	}
	if l.registry == nil {
		return "", nil, fmt.Errorf("wake rule names manifest %q but no manifests are loaded", rule.Manifest)
	}
	manifest, ok := l.registry.Get(rule.Manifest)
	if !ok {
		return "", nil, fmt.Errorf("wake rule names unknown manifest %q", rule.Manifest)
	}
	exe, err := l.registry.ResolveExecutable(manifest)
	if err != nil {
		return "", nil, err
	}
	args := rule.Args
	if len(args) == 0 {
		args = manifest.Args
	}
	return exe, append([]string(nil), args...), nil
}

func substitute(s string, vars map[string]string) string {
	for key, value := range vars {
		s = strings.ReplaceAll(s, "{"+key+"}", value)
	}
	return s
}

func oneLine(s string, max int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " ")
	if len(s) > max {
		return s[:max]
	}
	return s
}
