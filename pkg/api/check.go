package api

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/grammar"
	"github.com/Yash-Awasthi/open-board/pkg/proof"
	"github.com/Yash-Awasthi/open-board/pkg/tasks"
)

// checkTries is how often a task may fail its check before whoever asked for it
// has to look.
const checkTries = 3

// checks knows the tasks whose work is being checked.
type checks struct {
	mu      sync.Mutex
	running map[string]bool
	failed  map[string]int
	turn    sync.Mutex // one check at a time
}

// checkFirst starts the check that the work of agent must pass before the task
// counts as done, and returns its command, or nothing if there is none.
func (s *Server) checkFirst(d *db.DB, channel, taskID, agent, summary, thread string) (string, error) {
	if s.CheckPath == "" {
		return "", nil
	}
	cfg, err := proof.Load(s.CheckPath)
	if err != nil || len(cfg.Projects) == 0 {
		return "", err
	}
	t, err := d.GetTask(taskID)
	if err != nil {
		return "", err
	}
	rule, ok := cfg.Projects[t.Project]
	if !ok || t.Owner == nil || *t.Owner != agent || t.State != db.StateClaimed && t.State != db.StateWorking {
		return "", nil // for CompleteTask to accept or refuse
	}
	who, err := d.GetAgent(agent)
	if err != nil || !rule.Everyone && who.Role != "helper" {
		return "", nil
	}
	command, key := strings.Join(rule.Command, " "), channel+" "+taskID
	s.checks.mu.Lock()
	defer s.checks.mu.Unlock()
	if s.checks.running[key] {
		return command, nil
	}
	if s.checks.running == nil {
		s.checks.running, s.checks.failed = map[string]bool{}, map[string]int{}
	}
	s.checks.running[key] = true
	go s.check(d, channel, t, rule, who, summary, thread)
	return command, nil
}

func (s *Server) check(d *db.DB, channel string, t *db.Task, rule proof.Rule, who *db.Agent, summary, thread string) {
	key := channel + " " + t.ID
	s.checks.turn.Lock()
	// The holder may close, and nobody else should get the task meanwhile.
	_, err := d.RenewTask(t.ID, who.Name, tasks.NormalizeLease(int(rule.Timeout().Seconds())))
	said := ""
	if err == nil {
		said, err = rule.Run(context.Background(), rule.Folder(who.Folder))
	}
	s.checks.turn.Unlock()

	s.checks.mu.Lock()
	delete(s.checks.running, key)
	if err != nil {
		s.checks.failed[key]++
	}
	tries := s.checks.failed[key]
	if err == nil || tries >= checkTries {
		delete(s.checks.failed, key)
	}
	s.checks.mu.Unlock()

	if err == nil {
		if _, err = s.finish(d, channel, t.ID, who.Name, summary, thread, false); err != nil {
			s.logf("%s passed its check but is not done: %v", t.ID, err)
		}
		return
	}
	now, getErr := d.GetTask(t.ID)
	if getErr != nil || now.Owner == nil || *now.Owner != who.Name {
		return // taken back meanwhile
	}
	if said != "" && refuseCredentials(said) != nil {
		said = "(its output seems to hold a credential)"
	}
	text := fmt.Sprintf("`%s` failed: %v\n%s", strings.Join(rule.Command, " "), err, said)
	if tries < checkTries {
		s.tell(d, channel, now, []string{who.Name}, "board", "help",
			fmt.Sprintf("help: @%s %s is not done yet, fix this and finish it again: %s", who.Name, t.ID, text), map[string]any{})
		s.notifyPost()
		return
	}
	if now, err = d.SetTaskState(t.ID, who.Name, db.StateFailed); err != nil {
		s.logf("%s failed its checks but is still open: %v", t.ID, err)
		return
	}
	releaseTaskLocks(d, t.ID)
	_ = d.SetAgentState(who.Name, "idle")
	s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: now})
	s.tell(d, channel, now, []string{asker(d, now, who.Name), who.Name}, "board", "failed",
		fmt.Sprintf("failed: %s did not pass its check %d times. %s", t.ID, checkTries, text), map[string]any{})
	s.notifyPost()
}

// finish completes a task and tells the room and whoever comes next.
func (s *Server) finish(d *db.DB, channel, taskID, agent, summary, thread string, force bool) (map[string]any, error) {
	t, err := d.CompleteTask(taskID, agent, force)
	if err != nil {
		return nil, err
	}
	released, _ := d.ReleaseLocksForTask(taskID)
	if summary = strings.TrimSpace(summary); summary == "" {
		summary = t.Title
	}
	if thread == "" {
		thread = t.Thread
	}
	content := fmt.Sprintf("done: %s %s", taskID, summary)
	event, err := d.AppendEvent(channel, thread, agent, "done", content, grammar.ExtractMentions(content), "")
	if err != nil {
		return nil, err
	}
	_ = d.SetAgentState(agent, "idle")

	s.Broadcast(envelope{Channel: channel, Type: "message.posted", Event: event})
	s.notifyPost()
	s.Broadcast(envelope{Channel: channel, Type: "task.updated", Task: t})
	if released > 0 {
		s.Broadcast(envelope{Channel: channel, Type: "system", Message: fmt.Sprintf("released %d lock(s) held by %s", released, taskID)})
	}
	s.maybeSnapshot(channel, thread)
	return map[string]any{"task": t, "event": event, "released_locks": released,
		"unblocked": s.startNext(d, channel, taskID, agent)}, nil
}
