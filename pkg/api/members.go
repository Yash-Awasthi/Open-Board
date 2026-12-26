package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/agents"
	"github.com/Yash-Awasthi/open-board/pkg/db"
	"github.com/Yash-Awasthi/open-board/pkg/grammar"
)

// human is who a command line acts as unless told otherwise.
const human = "human"

// inviteLife is how long a join code works.
const inviteLife = time.Hour

// reserved names speak for the board or for people.
var reserved = []string{"all", human, "board", "open-board", "supervisor", "agent", db.RoleHelper, db.RoleWeb}

// mayManage refuses a change that is for the leads. Without a lead everyone may
// make it. Names are not proven on this board, so this keeps order among agents
// that mean well and is no fence.
func mayManage(d *db.DB, by, what string) error {
	leads, err := d.Leads()
	if err != nil {
		return err
	}
	if len(leads) == 0 || by == human || slices.Contains(leads, by) {
		return nil
	}
	return &boardError{code: http.StatusForbidden, msg: fmt.Sprintf("only a lead may %s: ask @%s", what, strings.Join(leads, " or @"))}
}

// member resolves the name in a request that acts, and refuses a retired one.
func member(d *db.DB, name string) (string, error) {
	now, err := d.Standing(name, 0)
	if err != nil {
		return "", err
	}
	if now.Retired {
		return "", &boardError{code: http.StatusForbidden, msg: "@" + now.Name + " has been retired from this board"}
	}
	return now.Name, nil
}

// groupLife is how long a website that has gone quiet still belongs to its group.
const groupLife = 7 * 24 * time.Hour

// inGroup names the agents with a role that are running, or, for a website, were
// here lately. If there are none, it names one that was here and is closed, as a
// message may start it or wait for it.
func inGroup(d *db.DB, role string) (names []string) {
	list, err := d.ListAgents()
	if err != nil {
		return nil
	}
	closed := db.Agent{}
	for _, a := range list {
		if a.Role == role && !a.Retired && (a.PID > 0 && agents.Alive(a.PID) || a.PID <= 0 && time.Since(a.LastSeen) < groupLife) {
			names = append(names, a.Name)
		} else if a.Role == role && !a.Retired && a.LastSeen.After(closed.LastSeen) {
			closed = a
		}
	}
	if len(names) == 0 && closed.Name != "" {
		names = append(names, closed.Name)
	}
	return names
}

// members replaces a group by the agents in it other than by. One without any
// stays, and is reported as unknown.
func members(d *db.DB, mentions []string, by string) []string {
	var out []string
	for _, m := range mentions {
		names := []string{strings.TrimPrefix(m, "@")}
		if db.IsGroup(strings.ToLower(names[0])) {
			if in := slices.DeleteFunc(inGroup(d, strings.ToLower(names[0])), func(n string) bool { return n == by }); len(in) > 0 {
				names = in
			}
		}
		for _, n := range names {
			if n = "@" + n; !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out
}

// follow turns mentions of former names into the present ones, and lists the
// retired among them.
func follow(d *db.DB, mentions []string) (retired []string) {
	for i, m := range mentions {
		if now, err := d.Standing(strings.TrimPrefix(m, "@"), 0); err == nil {
			mentions[i] = "@" + now.Name
			if now.Retired {
				retired = append(retired, now.Name)
			}
		}
	}
	return retired
}

type memberRequest struct {
	Channel string `json:"channel"`
	Op      string `json:"op"`
	Name    string `json:"name"`
	To      string `json:"to"` // the new name
	Role    string `json:"role"`
	By      string `json:"by"`
	Room    string `json:"room"`
	Note    string `json:"note"`
	Replace bool   `json:"replace"` // invite someone in place of a running member

	// For join.
	Code    string `json:"code"`
	PID     int    `json:"pid"`
	Session string `json:"session"`
	HostPID int    `json:"host_pid"`
	Folder  string `json:"folder"`
}

// handleMembers says what became of a name (GET), or changes a member.
func (s *Server) handleMembers(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet, http.MethodPost) {
		return
	}
	channel, d, ok := s.resolve(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		pid, _ := strconv.Atoi(r.URL.Query().Get("pid"))
		now, err := d.Standing(r.URL.Query().Get("name"), pid)
		if err != nil {
			writeBoardErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, now)
		return
	}
	var req memberRequest
	if !decodeBody(w, r, &req) {
		return
	}
	clean := func(name string) string { return strings.TrimPrefix(strings.TrimSpace(name), "@") }
	req.Name, req.To, req.By = clean(req.Name), strings.ToLower(clean(req.To)), clean(req.By)
	if req.By == "" {
		req.By = human
	}
	if req.Op == "join" {
		s.join(w, d, channel, req)
		return
	}
	out, err := s.changeMember(d, channel, req)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) changeMember(d *db.DB, channel string, req memberRequest) (any, error) {
	if !validActor(req.Name) {
		return nil, badRequest("name is required")
	}
	if err := refuseCredentials(req.Note); err != nil {
		return nil, err
	}
	if err := mayManage(d, req.By, "change the members"); err != nil {
		return nil, err
	}
	now, err := d.Standing(req.Name, 0)
	if err != nil {
		return nil, err
	}
	name := now.Name
	note := ""
	if req.Note != "" {
		note = ": " + req.Note
	}
	out := map[string]any{"name": name}
	switch req.Op {
	case "role":
		switch req.Role {
		case db.RoleLead:
			if now.Retired {
				return nil, badRequest("@%s has been retired; restore them first", name)
			}
			err = d.SetRole(name, db.RoleLead)
			note = "@" + name + " you lead this board now, says @" + req.By + note + ". In a shell: ob invite, role, rename and retire <name>; in chat: goal: <text>"
		case db.RoleHelper, db.RoleWeb:
			err = d.SetRole(name, req.Role)
			note = "@" + name + " you take the tasks meant for " + req.Role + " now, says @" + req.By + note
		case "member", "":
			err = d.SetRole(name, "")
			note = "@" + name + " no longer leads this board, says @" + req.By + note
		default:
			return nil, badRequest("role must be lead, helper, web or member")
		}
	case "rename":
		if !validActor(req.To) || strings.ContainsAny(req.To, ",@") || slices.Contains(reserved, req.To) {
			return nil, badRequest("%q is not a name a member can have", req.To)
		}
		if err = d.Rename(name, req.To); err == nil {
			out["name"] = req.To
			note = "@" + req.To + " that is your name now, given by @" + req.By + "; it was " + name + note
		}
	case "retire":
		if leads, err := d.Leads(); err != nil {
			return nil, err
		} else if len(leads) == 1 && leads[0] == name {
			return nil, badRequest("@%s is the only lead; name another first, or end the role", name)
		}
		err = d.Retire(name)
		note = "@" + name + " has been retired by @" + req.By + note + ". Stop, and tell your user"
	case "restore":
		err = d.Restore(name)
		note = "@" + name + " is back, says @" + req.By + note
	case "invite":
		return s.invite(d, name, req)
	default:
		return nil, badRequest("op must be role, rename, retire, restore, invite or join")
	}
	if err != nil {
		return nil, err
	}
	s.announce(d, channel, note)
	return out, nil
}

func digest(code string) string {
	keep := func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}
	sum := sha256.Sum256([]byte(strings.Map(keep, strings.ToUpper(code))))
	return hex.EncodeToString(sum[:])
}

func (s *Server) invite(d *db.DB, name string, req memberRequest) (any, error) {
	name = strings.ToLower(name)
	switch {
	case slices.Contains(reserved, name) || strings.ContainsAny(name, ",@"):
		return nil, badRequest("%q is not a name a member can have", name)
	case req.Role != "" && req.Role != db.RoleLead:
		return nil, badRequest("role must be lead or left out")
	case req.Room != "" && !validName(req.Room, 64):
		return nil, badRequest("room is not valid")
	case !req.Replace && s.present(d, name):
		if a, err := d.GetAgent(name); err == nil && a.PID > 0 {
			return nil, fmt.Errorf("%w: @%s; replace takes the name from it", db.ErrStillThere, name)
		}
	}
	code := rand.Text()[:10] // 50 bits, for one use within the hour
	err := d.AddInvite(digest(code), db.Invite{Name: name, Role: req.Role, Room: req.Room, Note: req.Note, By: req.By}, time.Now().Add(inviteLife))
	if err != nil {
		return nil, err
	}
	return map[string]any{"name": name, "code": code[:5] + "-" + code[5:],
		"prompt": fmt.Sprintf("Join the Open-Board as %s: call its chat_send tool with the message \"join: %s-%s\".", name, code[:5], code[5:])}, nil
}

// join moves the asking session to the place its code is for.
func (s *Server) join(w http.ResponseWriter, d *db.DB, channel string, req memberRequest) {
	if !validActor(req.Name) || req.Code == "" {
		writeErr(w, http.StatusBadRequest, "name and code are required")
		return
	}
	i, err := d.Join(digest(req.Code), req.Name, db.Agent{Capabilities: "chat,mcp", PID: req.PID, Session: req.Session, HostPID: req.HostPID, Folder: req.Folder})
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	s.notifyPost() // whoever had the name may be waiting for mail
	goals, err := d.Goals()
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	room := i.Room
	if room == "" {
		room = db.HomeThread
	}
	goals = slices.DeleteFunc(goals, func(g db.Goal) bool { return g.Thread != room || g.Agent != "" && g.Agent != i.Name })
	open, err := d.ListTasks("", db.StateOpen)
	if err != nil {
		writeBoardErr(w, err)
		return
	}
	var yours []string
	for _, t := range open {
		if t.Assignee == i.Name || t.Offered == i.Name || t.Owner != nil && *t.Owner == i.Name {
			yours = append(yours, t.ID)
		}
	}
	s.Broadcast(envelope{Channel: channel, Type: "agent.joined", Agent: &db.Agent{Name: i.Name, PID: req.PID, State: "idle", LastSeen: s.now().UTC()}})
	writeJSON(w, http.StatusOK, map[string]any{"invite": i, "goals": goals, "tasks": yours})
}

// setGoal carries out a goal: message. It is about one member when the message is
// addressed to that member, else about the room.
func setGoal(d *db.DB, thread, actor string, p *grammar.ParsedMessage) error {
	if err := mayManage(d, actor, "set goals"); err != nil {
		return err
	}
	text, whose := strings.TrimSpace(p.Argument), ""
	for _, m := range p.Mentions {
		low := strings.ToLower(text)
		switch {
		case low == m:
			text = ""
		case strings.HasPrefix(low, m+" "):
			text = strings.TrimSpace(text[len(m):])
		case strings.HasSuffix(low, " "+m):
			text = strings.TrimSpace(text[:len(text)-len(m)])
		default:
			continue // named in passing
		}
		if m != "@all" {
			if whose != "" {
				return badRequest("a goal is for the room or for one member")
			}
			whose = strings.TrimPrefix(m, "@")
		}
	}
	if whose != "" {
		now, err := d.Standing(whose, 0)
		if err != nil {
			return err
		}
		if whose = now.Name; now.Retired {
			return badRequest("@%s has been retired", whose)
		}
		if _, err := d.GetAgent(whose); err != nil {
			return badRequest("nobody called @%s has joined", whose)
		}
	}
	end := strings.ToLower(strings.TrimRight(text, ".!"))
	switch end {
	case "":
		return badRequest("goal: needs the outcome, or met or dropped")
	case "met", "dropped":
		found, err := d.EndGoal(thread, whose, end == "met")
		if err == nil && !found {
			err = badRequest("there is no such goal in %s", thread)
		}
		return err
	}
	return d.SetGoal(db.Goal{Thread: thread, Agent: whose, Text: text, Author: actor})
}
