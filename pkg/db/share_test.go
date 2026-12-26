package db

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func freshBoard(t *testing.T) *DB {
	t.Helper()
	d, err := OpenFile(filepath.Join(t.TempDir(), "board.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func addTask(t *testing.T, d *DB, id, title, project, author string) {
	t.Helper()
	thread, _, _ := strings.Cut(id, ".")
	if _, err := d.AddTask(Task{ID: id, Channel: "c", Thread: thread, Title: title, Priority: 2, Project: project, Author: author}); err != nil {
		t.Fatal(err)
	}
}

// remote is what lies between two boards that share a project.
type remote struct {
	t   *testing.T
	doc Doc
}

func (r *remote) sync(d *DB, project string, messages bool) *MergeReport {
	r.t.Helper()
	doc, report, err := d.Merge("c", Share{Name: "git:origin", Project: project, Messages: messages, Theirs: r.doc})
	if err != nil {
		r.t.Fatal(err)
	}
	r.doc = doc
	if err := d.SetBase("git:origin", doc); err != nil {
		r.t.Fatal(err)
	}
	return report
}

func titles(t *testing.T, d *DB) map[string]string {
	t.Helper()
	list, err := d.ListTasks("", "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, task := range list {
		out[task.ID] = task.Title
	}
	return out
}

func TestHistoryKeepsEveryChange(t *testing.T) {
	d := freshBoard(t)
	addTask(t, d, "s.T1", "parser", "", "ann")
	if _, err := d.ClaimTask("s.T1", "bob", 60); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RenewTask("s.T1", "bob", 90); err != nil {
		t.Fatal(err)
	}
	urgent := 0
	if err := d.Redefine("s.T1", "the parser", "keep ids", &urgent); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReleaseTask("s.T1", "bob", ""); err != nil {
		t.Fatal(err)
	}
	list, err := d.History("s.T1", 10)
	if err != nil || len(list) != 4 { // renewing a lease changes nothing
		t.Fatalf("history: %+v %v", list, err)
	}
	if c := list[1]; *c.State != StateClaimed || *c.Owner != "bob" || c.Title != nil {
		t.Errorf("claim: %+v", c)
	}
	if c := list[2]; c.State != nil || *c.Title != "the parser" || *c.Contract != "keep ids" || *c.Priority != 0 {
		t.Errorf("redefinition: %+v", c)
	}
	if c := list[3]; *c.State != StateQueued || *c.Owner != "" {
		t.Errorf("release: %+v", c)
	}
	if list, _ := d.History("s.T1", 1); len(list) != 1 || *list[0].State != StateQueued {
		t.Errorf("the limit keeps the latest: %+v", list)
	}
}

func TestHistorySurvivesARebuild(t *testing.T) {
	dir, path := filledBoard(t, 400, 200)
	overwrite(t, path, 0.5, 0.6)
	d, rec := recovered(t, dir)
	defer d.Close()
	if rec == nil {
		t.Fatal("not rebuilt")
	}
	if list, err := d.History("T1", 10); err != nil || len(list) != 1 {
		t.Fatalf("copying must add nothing: %+v %v", list, err)
	}
	if _, err := d.ClaimTask("T1", "bob", 60); err != nil {
		t.Fatal(err)
	}
	if list, err := d.History("T1", 10); err != nil || len(list) != 2 {
		t.Fatalf("history goes on: %+v %v", list, err)
	}
}

func TestMergeOfFields(t *testing.T) {
	task := func(title, state string, updated int64) Doc {
		return Doc{Tasks: []DocTask{{ID: "s.T1", Thread: "s", Title: title, State: state, Created: 1, Updated: updated}}}
	}
	base := task("a", StateQueued, 1)
	for name, c := range map[string]struct {
		base, ours, theirs Doc
		title, state       string
		conflicts          int
	}{
		"different fields":     {base, task("b", StateQueued, 5), task("a", StateDone, 3), "b", StateDone, 0},
		"only theirs":          {base, base, task("c", StateFailed, 3), "c", StateFailed, 0},
		"both, theirs later":   {base, task("b", StateQueued, 3), task("c", StateQueued, 5), "c", StateQueued, 1},
		"both, ours later":     {base, task("b", StateQueued, 5), task("c", StateQueued, 3), "b", StateQueued, 1},
		"both the same":        {base, task("b", StateDone, 5), task("b", StateDone, 3), "b", StateDone, 0},
		"never met, disagrees": {Doc{}, task("b", StateQueued, 5), task("c", StateQueued, 3), "b", StateQueued, 1},
	} {
		got, conflicts := merge(c.base, c.ours, c.theirs)
		if len(got.Tasks) != 1 || got.Tasks[0].Title != c.title || got.Tasks[0].State != c.state || len(conflicts) != c.conflicts {
			t.Errorf("%s: %+v %q", name, got.Tasks, conflicts)
		}
	}
}

func TestMergeOfNotes(t *testing.T) {
	note := func(key, text string) DocNote { return DocNote{Project: "p", Memory: Memory{Key: key, Text: text}} }
	base := Doc{Notes: []DocNote{note("a", "1"), note("b", "1"), note("c", "1"), note("d", "1")}}
	ours := Doc{Notes: []DocNote{note("b", "1"), note("c", "2"), note("d", "2"), note("mine", "1")}}
	theirs := Doc{Notes: []DocNote{note("a", "1"), note("d", "3"), note("theirs", "1")}}
	got, conflicts := merge(base, ours, theirs)
	var keys []string
	for _, n := range got.Notes {
		keys = append(keys, n.Key+n.Text)
	}
	// a: deleted by us. b: deleted by them. c: deleted by them, changed by us.
	if want := []string{"c2", "d2", "mine1", "theirs1"}; !slices.Equal(keys, want) || len(conflicts) != 1 {
		t.Errorf("notes %q, want %q; conflicts %q", keys, want, conflicts)
	}
}

func TestSharingBetweenMachines(t *testing.T) {
	a, b, r := freshBoard(t), freshBoard(t), &remote{t: t}
	addTask(t, a, "s.T1", "from a", "owner/repo", "ann")
	addTask(t, a, "other.T1", "secret", "owner/private", "ann")
	addTask(t, b, "s.T1", "from b", "fork/repo", "bob")
	if _, err := b.AddTask(Task{ID: "s.T2", Channel: "c", Thread: "s", Title: "later", DependsOn: "s.T1", Project: "fork/repo", Author: "bob"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ClaimTask("s.T1", "bob", 60); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.AcquireLock("k", "k", "s.T1", "bob"); err != nil {
		t.Fatal(err)
	}

	r.sync(a, "owner/repo", false)
	if len(r.doc.Tasks) != 1 || r.doc.Tasks[0].Project != "" {
		t.Fatalf("only the project, unnamed, may leave: %+v", r.doc.Tasks)
	}
	report := r.sync(b, "fork/repo", false)
	if report.Renamed["s.T1"] != "s.T1-2" {
		t.Fatalf("the unpublished task moves: %+v", report)
	}
	moved, err := b.GetTask("s.T1-2")
	if err != nil || moved.Owner == nil || *moved.Owner != "bob" || moved.Title != "from b" {
		t.Fatalf("it keeps its holder: %+v %v", moved, err)
	}
	if locks, _ := b.ListLocks(); len(locks) != 1 || locks[0].OwnerTask != "s.T1-2" {
		t.Errorf("its lock follows: %+v", locks)
	}
	if later, _ := b.GetTask("s.T2"); later.DependsOn != "s.T1-2" {
		t.Errorf("what waits for it follows: %q", later.DependsOn)
	}
	if got, _ := b.GetTask("s.T1"); got.Project != "fork/repo" {
		t.Errorf("what comes in belongs to the project as it is called here: %q", got.Project)
	}

	r.sync(a, "owner/repo", false)
	if got := titles(t, a); len(got) != 4 || got["s.T1-2"] != "from b" || got["s.T1"] != "from a" {
		t.Errorf("a has %v", got)
	}
	for range 2 {
		if again := r.sync(a, "owner/repo", false); len(again.Received)+len(again.Sent)+len(again.Conflicts) != 0 {
			t.Errorf("nothing changed, yet %+v", again)
		}
		if again := r.sync(b, "fork/repo", false); len(again.Received)+len(again.Sent)+len(again.Conflicts) != 0 {
			t.Errorf("nothing changed, yet %+v", again)
		}
	}
}

func TestClosedElsewhereStopsTheHolder(t *testing.T) {
	a, b, r := freshBoard(t), freshBoard(t), &remote{t: t}
	addTask(t, a, "s.T1", "work", "p", "ann")
	r.sync(a, "p", false)
	r.sync(b, "p", false)
	if _, err := a.ClaimTask("s.T1", "ann", 60); err != nil {
		t.Fatal(err)
	}
	if report := r.sync(a, "p", false); len(report.Sent) != 0 {
		t.Errorf("who holds a task stays on the machine: %q", report.Sent)
	}
	if _, _, err := a.AcquireLock("k", "k", "s.T1", "ann"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CompleteTask("s.T1", "bob", true); err != nil {
		t.Fatal(err)
	}
	r.sync(b, "p", false)
	dry, report, err := a.Merge("c", Share{Name: "git:origin", Project: "p", Theirs: r.doc, Dry: true})
	if now, _ := a.GetTask("s.T1"); err != nil || len(report.Received) != 1 || len(dry.Tasks) != 1 || now.State != StateClaimed {
		t.Fatalf("a dry run changes nothing: %+v %+v %v", now, report, err)
	}
	report = r.sync(a, "p", false)
	now, _ := a.GetTask("s.T1")
	if now.State != StateDone || now.Owner != nil || len(report.Stopped) != 1 || report.Stopped[0].Owner != "ann" {
		t.Errorf("task %+v, report %+v", now, report)
	}
	if locks, _ := a.ListLocks(); len(locks) != 0 {
		t.Errorf("its locks go: %+v", locks)
	}
}

// Two projects may use the same room names, on machines that share only one.
func TestIdsOfOtherProjectsAreLeftAlone(t *testing.T) {
	a, b, r := freshBoard(t), freshBoard(t), &remote{t: t}
	addTask(t, a, "chat.T1", "shared", "p", "ann")
	addTask(t, b, "chat.T1", "unrelated", "q", "bob")
	r.sync(a, "p", false)
	for range 2 {
		if report := r.sync(b, "p", false); len(report.Renamed) != 0 || len(report.Sent) != 0 {
			t.Fatalf("report %+v", report)
		}
		if got := titles(t, b); len(got) != 2 || got["chat.T1"] != "unrelated" || got["chat.T1-2"] != "shared" {
			t.Fatalf("b has %v", got)
		}
	}
	if _, err := b.CompleteTask("chat.T1-2", "bob", true); err != nil {
		t.Fatal(err)
	}
	r.sync(b, "p", false)
	r.sync(a, "p", false)
	if got, _ := a.GetTask("chat.T1"); got.State != StateDone || len(titles(t, a)) != 1 {
		t.Errorf("its own name is used on the way back: %+v", got)
	}
}

func TestSharedMessages(t *testing.T) {
	a, b, r := freshBoard(t), freshBoard(t), &remote{t: t}
	addTask(t, a, "s.T1", "work", "p", "ann")
	addTask(t, a, "mixed.T1", "work", "p", "ann")
	addTask(t, a, "mixed.T2", "work", "q", "ann")
	for _, room := range []string{"s", "mixed", "talk"} {
		if _, err := a.AppendEvent("c", room, "ann", "note", "@bob hello "+room, []string{"@bob"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	r.sync(a, "p", false)
	if len(r.doc.Messages) != 0 {
		t.Fatalf("sent unasked: %+v", r.doc.Messages)
	}
	r.sync(a, "p", true)
	if len(r.doc.Messages) != 1 || r.doc.Messages[0].Thread != "s" {
		t.Fatalf("only rooms of the project alone: %+v", r.doc.Messages)
	}
	if report := r.sync(b, "p", false); len(r.doc.Messages) != 1 {
		t.Errorf("a board without messages must pass on those of others: %+v", report)
	}
	if list, _ := b.RecentEvents("s", 10); len(list) != 0 {
		t.Errorf("taken in unasked: %+v", list)
	}
	r.sync(b, "p", true)
	r.sync(b, "p", true)
	list, _ := b.RecentEvents("s", 10)
	if len(list) != 1 || len(list[0].Mentions) != 0 {
		t.Errorf("once, and waking nobody: %+v", list)
	}
}

func TestBadBoardsAreRefused(t *testing.T) {
	good := DocTask{ID: "s.T1", Thread: "s", Title: "x", State: StateQueued, Created: 1}
	with := func(change func(*DocTask)) Doc {
		task := good
		change(&task)
		return Doc{Tasks: []DocTask{task}}
	}
	for name, doc := range map[string]Doc{
		"newer format": {Format: docFormat + 1},
		"state":        with(func(t *DocTask) { t.State = StateClaimed }),
		"priority":     with(func(t *DocTask) { t.Priority = 9 }),
		"id":           with(func(t *DocTask) { t.ID = "a b" }),
		"room":         with(func(t *DocTask) { t.Thread = "../x" }),
		"twice":        {Tasks: []DocTask{good, good}},
		"note":         {Notes: []DocNote{{Memory: Memory{Key: "k", Text: strings.Repeat("x", memoryBudget+1)}}}},
		"message":      {Messages: []DocMessage{{Thread: "s", Actor: "", Type: "note"}}},
	} {
		if _, _, err := freshBoard(t).Merge("c", Share{Name: "git:o", Project: "p", Theirs: doc}); !errors.Is(err, ErrBadDoc) {
			t.Errorf("%s: %v", name, err)
		}
	}
	doc := with(func(t *DocTask) { t.Title = "red\x1b[31m\nline" })
	if err := doc.Check(); err != nil || doc.Tasks[0].Title != "red[31m line" {
		t.Errorf("terminal codes are dropped: %q %v", doc.Tasks[0].Title, err)
	}
}

func TestBranchAndMerge(t *testing.T) {
	d := freshBoard(t)
	addTask(t, d, "s.T1", "one", "", "ann")
	if _, err := d.ClaimTask("s.T1", "ann", 60); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "board.sqlite")
	if err := d.SnapshotTo(file); err != nil {
		t.Fatal(err)
	}
	b, err := OpenFile(file)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.StartBranch("c", "plan"); err != nil {
		t.Fatal(err)
	}
	if got, _ := b.GetTask("s.T1"); got.State != StateQueued || got.Owner != nil || got.Channel != "plan" {
		t.Errorf("nobody holds anything in a branch: %+v", got)
	}
	if _, err := d.MergeBranch("c", d, "c", false); !errors.Is(err, ErrNotBranch) {
		t.Errorf("a plain channel: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	addTask(t, b, "s.T2", "planned", "", "ann")
	addTask(t, d, "s.T2", "meanwhile", "", "bob")
	if err := b.SetGoal(Goal{Thread: "s", Text: "ship", Author: "ann"}); err != nil {
		t.Fatal(err)
	}
	if report, err := d.MergeBranch("c", b, "plan", true); err != nil || len(report.Sent) != 2 || len(titles(t, d)) != 2 {
		t.Fatalf("dry: %+v %v", report, err)
	}
	if _, err := d.MergeBranch("c", b, "plan", false); err != nil {
		t.Fatal(err)
	}
	for _, board := range []*DB{d, b} {
		if got := titles(t, board); got["s.T2"] != "meanwhile" || got["s.T2-2"] != "planned" {
			t.Errorf("after the merge: %v", got)
		}
	}
	if held, _ := d.GetTask("s.T1"); held.State != StateClaimed || *held.Owner != "ann" {
		t.Errorf("work in hand goes on: %+v", held)
	}
	if goals, _ := d.Goals(); len(goals) != 1 {
		t.Errorf("goals: %+v", goals)
	}
	if report, err := d.MergeBranch("c", b, "plan", false); err != nil || len(report.Sent)+len(report.Received) != 0 {
		t.Errorf("a second merge: %+v %v", report, err)
	}
}
