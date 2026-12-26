package db

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
)

// ErrBadDoc reports a board from elsewhere that cannot be taken in.
var ErrBadDoc = errors.New("the shared board is not usable")

const docFormat = 1

// Doc is what a board can share: what is to be done and what is known. Who holds
// what, locks and read positions belong to one machine and stay there.
type Doc struct {
	Format   int          `json:"format"`
	Tasks    []DocTask    `json:"tasks"`
	Notes    []DocNote    `json:"notes,omitempty"`
	Goals    []Goal       `json:"goals,omitempty"`
	Messages []DocMessage `json:"messages,omitempty"`
}

// DocTask is a task without its holder. Its state is queued, done or failed.
type DocTask struct {
	ID       string `json:"id"`
	Thread   string `json:"thread"`
	Title    string `json:"title"`
	Contract string `json:"contract,omitempty"`
	Caps     string `json:"caps,omitempty"`
	Depends  string `json:"depends_on,omitempty"`
	State    string `json:"state"`
	Priority int    `json:"priority"`
	Assignee string `json:"assignee,omitempty"`
	Project  string `json:"project,omitempty"`
	Author   string `json:"author,omitempty"`
	Due      int    `json:"due,omitempty"`
	Link     string `json:"link,omitempty"`
	Created  int64  `json:"created"`
	Updated  int64  `json:"updated"`
}

type DocNote struct {
	Project string `json:"project,omitempty"`
	Memory
}

type DocMessage struct {
	Thread  string `json:"thread"`
	Actor   string `json:"actor"`
	Type    string `json:"type"`
	Content string `json:"content"`
	Created int64  `json:"created"`
}

// Held is a task that a merge closed under the agent working on it.
type Held struct {
	Task  Task   `json:"task"`
	Owner string `json:"owner"`
}

// MergeReport says what a merge did, or would do.
type MergeReport struct {
	Received  []string          `json:"received"` // changes made here
	Sent      []string          `json:"sent"`     // changes the other side lacked
	Conflicts []string          `json:"conflicts"`
	Renamed   map[string]string `json:"renamed,omitempty"` // tasks here whose id was taken there
	Stopped   []Held            `json:"stopped,omitempty"`
}

func bareName(s string, limit int) bool {
	return s != "" && len(s) <= limit && !strings.ContainsAny(s, ` /\,`) && !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}

// plain drops control characters, which could drive the terminal of a reader.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

// of gives all of a board to one project. What is shared through a repository
// does not name it: clones, forks and renamed remotes call it differently.
func (doc Doc) of(project string) Doc {
	doc.Tasks, doc.Notes = slices.Clone(doc.Tasks), slices.Clone(doc.Notes)
	for i := range doc.Tasks {
		doc.Tasks[i].Project = project
	}
	for i := range doc.Notes {
		doc.Notes[i].Project = project
	}
	return doc
}

// Check refuses a board that this one could not have made.
func (doc *Doc) Check() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrBadDoc}, args...)...)
	}
	if doc.Format > docFormat {
		return bad("it was written by a newer version of ob")
	}
	seen := map[string]bool{}
	for i := range doc.Tasks {
		t := &doc.Tasks[i]
		switch {
		case !bareName(t.ID, 90) || !bareName(t.Thread, 64) || seen[t.ID]:
			return bad("task %q", t.ID)
		case t.State != StateQueued && t.State != StateDone && t.State != StateFailed, t.Priority < 0, t.Priority > 3, t.Due < 0:
			return bad("the state or priority of %s", t.ID)
		case t.Assignee != "" && !bareName(t.Assignee, 64), t.Author != "" && !bareName(t.Author, 64):
			return bad("the names on %s", t.ID)
		}
		seen[t.ID] = true
		t.Title, t.Contract = strings.ReplaceAll(plain(t.Title), "\n", " "), plain(t.Contract)
		t.Caps, t.Depends, t.Link = plain(t.Caps), plain(t.Depends), plain(t.Link)
	}
	for i := range doc.Notes {
		n := &doc.Notes[i]
		if !bareName(n.Key, 40) || len(n.Text) > memoryBudget {
			return bad("note %q", n.Key)
		}
		n.Text = plain(n.Text)
	}
	for i := range doc.Messages {
		m := &doc.Messages[i]
		if !bareName(m.Thread, 64) || !bareName(m.Actor, 64) || !bareName(m.Type, 40) {
			return bad("a message in %q", m.Thread)
		}
		m.Content = plain(m.Content)
	}
	return nil
}

type taskMerge struct {
	id        string
	hasBase   bool
	newer     bool // theirs is
	conflicts *[]string
}

// pick is the three-way choice for one field. Where both sides changed it, the
// later change to the task wins and the other value is reported.
func pick[T comparable](m taskMerge, field string, base, ours, theirs T) T {
	switch {
	case ours == theirs, m.hasBase && theirs == base:
		return ours
	case m.hasBase && ours == base:
		return theirs
	}
	kept, lost := ours, theirs
	if m.newer {
		kept, lost = theirs, ours
	}
	*m.conflicts = append(*m.conflicts, fmt.Sprintf("%s %s: kept %q, not %q", m.id, field, short(kept), short(lost)))
	return kept
}

func short(v any) string {
	s := []rune(strings.Join(strings.Fields(fmt.Sprint(v)), " "))
	if len(s) > 80 {
		return string(s[:80]) + "..."
	}
	return string(s)
}

func byID(list []DocTask) map[string]DocTask {
	out := make(map[string]DocTask, len(list))
	for _, t := range list {
		out[t.ID] = t
	}
	return out
}

// sameTask tells one task from another that got its id on another machine.
func sameTask(a, b DocTask) bool { return a.Created == b.Created && a.Author == b.Author }

// clashes gives new ids to our tasks whose id means another task on the other
// side. Theirs is already known to others, so ours moves.
func clashes(ours, theirs Doc, taken map[string]bool) map[string]string {
	their := byID(theirs.Tasks)
	out := map[string]string{}
	for _, t := range ours.Tasks {
		if other, ok := their[t.ID]; ok && !sameTask(t, other) {
			out[t.ID] = freeID(t.ID, taken)
		}
	}
	return out
}

// freeID takes the next free id after id.
func freeID(id string, taken map[string]bool) string {
	for n := 2; ; n++ {
		if next := fmt.Sprintf("%s-%d", id, n); !taken[next] {
			taken[next] = true
			return next
		}
	}
}

// localNames finds what to call their tasks here where a task of another project
// already has the id. Both keep their own, so sharing one project leaves the
// others alone. here holds every task on the board.
func localNames(here []DocTask, theirs Doc, project string, taken map[string]bool) map[string]string {
	mine := byID(here)
	out := map[string]string{}
	for _, t := range theirs.Tasks {
		if o, ok := mine[t.ID]; !ok || o.Project == project {
			continue
		}
		for _, o := range here { // brought in earlier
			if n, ok := strings.CutPrefix(o.ID, t.ID+"-"); ok && strings.Trim(n, "0123456789") == "" && o.Project == project && sameTask(o, t) {
				out[t.ID] = o.ID
				break
			}
		}
		if out[t.ID] == "" {
			out[t.ID] = freeID(t.ID, taken)
		}
	}
	return out
}

func (doc Doc) renamed(names map[string]string) Doc {
	if len(names) == 0 {
		return doc
	}
	doc.Tasks = slices.Clone(doc.Tasks)
	for i := range doc.Tasks {
		t := &doc.Tasks[i]
		if to, ok := names[t.ID]; ok {
			t.ID = to
		}
		t.Depends = renameDeps(t.Depends, names)
	}
	doc.sort()
	return doc
}

func renameDeps(depends string, renamed map[string]string) string {
	ids := SplitDeps(depends)
	for i, id := range ids {
		if to, ok := renamed[id]; ok {
			ids[i] = to
		}
	}
	return strings.Join(ids, ",")
}

// merge combines ours and theirs, which both started from base. Clashing ids
// must have been renamed before.
func merge(base, ours, theirs Doc) (Doc, []string) {
	out := Doc{Format: docFormat}
	conflicts := []string{}
	old, mine, their := byID(base.Tasks), byID(ours.Tasks), byID(theirs.Tasks)
	all := maps.Clone(mine)
	maps.Copy(all, their)
	for id := range all {
		o, here := mine[id]
		t, there := their[id]
		if !here || !there {
			out.Tasks = append(out.Tasks, all[id]) // tasks are never deleted
			continue
		}
		b, ok := old[id]
		m := taskMerge{id: id, hasBase: ok && sameTask(b, t), newer: t.Updated > o.Updated, conflicts: &conflicts}
		out.Tasks = append(out.Tasks, DocTask{
			ID: id, Created: o.Created, Author: o.Author, Updated: max(o.Updated, t.Updated),
			Thread:   pick(m, "room", b.Thread, o.Thread, t.Thread),
			Title:    pick(m, "title", b.Title, o.Title, t.Title),
			Contract: pick(m, "contract", b.Contract, o.Contract, t.Contract),
			Caps:     pick(m, "caps", b.Caps, o.Caps, t.Caps),
			Depends:  pick(m, "depends_on", b.Depends, o.Depends, t.Depends),
			State:    pick(m, "state", b.State, o.State, t.State),
			Priority: pick(m, "priority", b.Priority, o.Priority, t.Priority),
			Assignee: pick(m, "assignee", b.Assignee, o.Assignee, t.Assignee),
			Project:  pick(m, "project", b.Project, o.Project, t.Project),
			Due:      pick(m, "due", b.Due, o.Due, t.Due),
			Link:     pick(m, "link", b.Link, o.Link, t.Link),
		})
	}
	out.Notes = mergeSet(base.Notes, ours.Notes, theirs.Notes, noteID, func(n DocNote) string { return n.Text }, &conflicts)
	out.Goals = mergeSet(base.Goals, ours.Goals, theirs.Goals, goalID, func(g Goal) string { return g.Text }, &conflicts)

	seen := map[DocMessage]bool{}
	for _, m := range append(slices.Clone(theirs.Messages), ours.Messages...) {
		if !seen[m] {
			seen[m] = true
			out.Messages = append(out.Messages, m)
		}
	}
	out.sort()
	slices.Sort(conflicts)
	return out, conflicts
}

func noteID(n DocNote) string { return "note " + n.Key + " " + n.Project }
func goalID(g Goal) string    { return strings.TrimSpace("goal of " + g.Thread + " " + g.Agent) }

// mergeSet merges what can also be deleted. A change wins over a deletion. Of two
// changes ours stays, as nothing says which is later.
func mergeSet[T comparable](base, ours, theirs []T, id func(T) string, text func(T) string, conflicts *[]string) []T {
	index := func(list []T) map[string]T {
		m := map[string]T{}
		for _, v := range list {
			m[id(v)] = v
		}
		return m
	}
	old, mine, their := index(base), index(ours), index(theirs)
	all := maps.Clone(mine)
	maps.Copy(all, their)
	var out []T
	for key := range all {
		b, had := old[key]
		o, here := mine[key]
		t, there := their[key]
		switch {
		case here && there && (o == t || had && t == b):
			out = append(out, o)
		case here && there && had && o == b:
			out = append(out, t)
		case here && there:
			out = append(out, o)
			*conflicts = append(*conflicts, fmt.Sprintf("%s: kept %q, not %q", strings.TrimSpace(key), short(text(o)), text(t)))
		case here && !(had && o == b):
			out = append(out, o)
		case there && !(had && t == b):
			out = append(out, t)
		}
	}
	return out
}

func (doc *Doc) sort() {
	slices.SortFunc(doc.Tasks, func(a, b DocTask) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(doc.Notes, func(a, b DocNote) int { return cmp.Compare(noteID(a), noteID(b)) })
	slices.SortFunc(doc.Goals, func(a, b Goal) int { return cmp.Compare(goalID(a), goalID(b)) })
	slices.SortStableFunc(doc.Messages, func(a, b DocMessage) int { return cmp.Compare(a.Created, b.Created) })
}

// Diff lists what turns a into b, a line for each task, note and goal.
func Diff(a, b Doc) []string {
	out := []string{}
	old := byID(a.Tasks)
	for _, t := range b.Tasks {
		o, ok := old[t.ID]
		if !ok {
			out = append(out, fmt.Sprintf("+ %s %s (%s)", t.ID, short(t.Title), t.State))
			continue
		}
		var changed []string
		for _, f := range []struct {
			name     string
			from, to any
		}{
			{"state", o.State, t.State}, {"title", o.Title, t.Title}, {"contract", o.Contract, t.Contract},
			{"priority", o.Priority, t.Priority}, {"depends_on", o.Depends, t.Depends}, {"assignee", o.Assignee, t.Assignee},
			{"room", o.Thread, t.Thread}, {"caps", o.Caps, t.Caps}, {"due", o.Due, t.Due}, {"link", o.Link, t.Link}, {"project", o.Project, t.Project},
		} {
			if f.from != f.to {
				changed = append(changed, fmt.Sprintf("%s %q, was %q", f.name, short(f.to), short(f.from)))
			}
		}
		if len(changed) > 0 {
			out = append(out, "~ "+t.ID+" "+strings.Join(changed, "; "))
		}
	}
	out = append(out, diffSet(a.Notes, b.Notes, noteID)...)
	out = append(out, diffSet(a.Goals, b.Goals, goalID)...)
	if n := len(newMessages(a, b)); n > 0 {
		out = append(out, fmt.Sprintf("+ %d messages", n))
	}
	return out
}

func newMessages(a, b Doc) []DocMessage {
	have := map[DocMessage]bool{}
	for _, m := range a.Messages {
		have[m] = true
	}
	return slices.DeleteFunc(slices.Clone(b.Messages), func(m DocMessage) bool { return have[m] })
}

func diffSet[T comparable](a, b []T, id func(T) string) (out []string) {
	old := map[string]T{}
	for _, v := range a {
		old[id(v)] = v
	}
	for _, v := range b {
		o, ok := old[id(v)]
		if !ok {
			out = append(out, "+ "+strings.TrimSpace(id(v)))
		} else if o != v {
			out = append(out, "~ "+strings.TrimSpace(id(v)))
		}
		delete(old, id(v))
	}
	for _, key := range slices.Sorted(maps.Keys(old)) {
		out = append(out, "- "+strings.TrimSpace(key))
	}
	return out
}
