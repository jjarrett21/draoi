package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// approvedRef has all files that the last approval of a goal with several tasks covers, as
// the goal branch lacks the proof of open tasks, or has an older version of it. No task can
// have this name. An agent can move it, so what it holds counts only if its hash is
// Approval.Hash.
func approvedRef(goal string) string { return "refs/draoi/" + goal + "/_approved" }

// part is a task as an approval finds it, and what the approval makes of it.
type part struct {
	task    contract.Task
	state   store.TaskState
	reviews store.Reviews
	// Of accepted work that stays so if its check still passes: the attempt, and the commit
	// that its review is for. "" is a task that starts over.
	attempt int
	was     string
	proof   store.Evidence // that it passed: as saved before anything ran, then what keep saves

	ev     store.Evidence
	output []byte // of its check; nil if none ran

	// Of an open task: how it was before anything ran, and what finished says of that. An
	// approval that keeps the work has it as attempt number, and work is then that commit.
	last      *run
	work, why string
	number    int
	base      string // of one of several: the commit that its check ran on
}

// history is where the work comes from that finished found.
func (p *part) history() string {
	if p.state.Kept != "" {
		return "holds work kept from an earlier approval"
	}
	return "passed its check before a limit ended the run"
}

func (p *part) load(s *store.Store, reviewOff bool) (err error) {
	if p.state, err = s.LoadTask(p.task.ID); err != nil {
		return err
	}
	if p.reviews, err = s.LoadReviews(p.task.ID); reviewOff {
		return nil
	}
	return err
}

// restore saves the task's state, reviews and what shows its work passing as p has them, if
// that is not what is saved.
func (p *part) restore(s *store.Store, reviewOff bool) (err error) {
	if now, e := s.LoadTask(p.task.ID); e != nil || now != p.state {
		err = s.SaveTask(p.task.ID, p.state)
	}
	if now, e := s.LoadReviews(p.task.ID); !reviewOff && (e != nil || !reflect.DeepEqual(now, p.reviews)) {
		err = errors.Join(err, s.SaveReviews(p.task.ID, p.reviews))
	}
	if p.proof.Commit != "" {
		if now, e := s.LoadEvidence(p.task.ID, p.attempt); e != nil || now != p.proof {
			err = errors.Join(err, s.SaveEvidence(p.task.ID, p.attempt, p.proof))
		}
	}
	return err
}

// keep has the task stay accepted, now for commit under the contract that hash is of.
func (p *part) keep(s *store.Store, commit, hash string, reviewOff bool) error {
	if last := p.state.LastNumber(); p.state.Attempt != p.attempt {
		p.state.Attempt, p.state.Used = p.attempt, last
	}
	p.state.Status = store.Accepted
	p.state.Base = ""
	p.state.Settings = "" // approving accepts git's settings as they are
	p.state.Unpriced = false
	p.state.Uncosted = p.state.Uncosted && p.state.CostKnown // the budget is new to the agents that ran
	// For restore, which must not mix the old with the new.
	p.proof = p.ev
	err := errors.Join(s.SaveTask(p.task.ID, p.state), s.SaveEvidence(p.task.ID, p.attempt, p.ev))
	if reviewOff {
		return err
	}
	if i := settled(p.reviews, p.was); i >= 0 {
		p.reviews.List[i].Commit, p.reviews.List[i].ContractHash = commit, hash
	} else {
		p.reviews.List = append(p.reviews.List, store.Review{Attempt: p.attempt, Commit: commit, ContractHash: hash, By: "the person who approved", Done: true})
	}
	return errors.Join(err, s.SaveReviews(p.task.ID, p.reviews))
}

// reset has the task start over, but for work that the approval keeps. A process that could
// not be stopped stays recorded.
func (p *part) reset() {
	p.state = store.TaskState{Status: store.Pending, Attempt: p.state.LastNumber(), LeftPID: p.state.LeftPID, LeftPIDStart: p.state.LeftPIDStart}
	p.reviews = store.Reviews{}
	if p.number == 0 {
		return
	}
	p.state.Status, p.state.Attempt, p.state.OverLimit = store.Verifying, p.number, true
	p.state.Kept, p.state.KeptAs, p.state.KeptBy, p.state.Base = p.work, p.number, p.last.st.MadeBy, p.base
	if p.last.st.KeptAs == p.last.st.Attempt {
		p.state.KeptBy = p.last.st.KeptBy
	}
	if p.state.KeptBy == "" { // the state is from an older version
		p.state.KeptBy = "not on record"
	}
}

func (p *part) saveOpen(s *store.Store) error {
	err := errors.Join(s.SaveTask(p.task.ID, p.state), s.SaveReviews(p.task.ID, p.reviews))
	if err == nil && p.output != nil {
		err = replace(s.BaselineLog(p.task.ID), string(p.output))
	}
	return err
}

// try runs the task's check on commit. p.output is nil after an error that leaves nothing
// to show.
func (p *part) try(ctx context.Context, r gitx.Repo, view contract.Goal, cfg contract.Config, commit string, seal *guard, out io.Writer) error {
	log, err := os.CreateTemp("", "draoi-baseline-*")
	if err != nil {
		return err
	}
	defer os.Remove(log.Name())
	defer func() { log.Close() }() // it can be replaced
	kind := "baseline"
	if p.was != "" {
		kind = "task"
	}
	var checkErr error
	p.ev, checkErr = gate.Check(ctx, r, view, cfg, gate.CheckSpec{Kind: kind, Command: p.task.Check, Commit: commit, Timeout: view.CheckTimeout, Log: &log, OnEnd: seal.look, Hold: func(ctx context.Context) (func(), error) {
		return store.Use(ctx, p.task.Uses, waits((&terminal{out: out}).say, "task "+p.task.ID))
	}})
	if seal.err != nil {
		return seal.err
	}
	// Through the handle: the check could have put something else at its path.
	output, err := io.ReadAll(io.NewSectionReader(log, 0, math.MaxInt64))
	if err != nil {
		return errors.Join(checkErr, err)
	}
	p.output = output
	return checkErr
}

func (p *part) passed() bool { return p.ev.ExitCode == 0 && !p.ev.TimedOut }

// baseline is what is wrong with how the check of an open task went, or nil. A task that
// waits for others only may not pass: what TASK.md says of it counts once they are done.
func (p *part) baseline(goal string, onBranch bool) error {
	if len(p.task.DependsOn) > 0 && (!p.passed() || p.task.Baseline == "pass") {
		return nil
	}
	err := gate.Baseline(p.ev, string(p.output), p.task)
	if err != nil && onBranch && p.task.Baseline != "pass" && p.passed() {
		err = fmt.Errorf("%w\nbranch draoi/%s may already hold finished work; to start over, delete it with \"git branch -D draoi/%s\", which drops that branch", err, goal, goal)
	}
	return err
}

// acceptedOn lists the accepted work that the goal branch, at old, holds, in the order it got
// there. It fails if a task of that work is no longer in g.
func acceptedOn(r gitx.Repo, s *store.Store, g contract.Goal, joined store.Joined, parts []*part, old string, removed []string) ([]store.Join, error) {
	if old == "" {
		return nil, nil
	}
	list := slices.Clone(joined.List)
	add := func(j store.Join) {
		if !slices.ContainsFunc(list, func(o store.Join) bool { return o.Task == j.Task }) {
			list = append(list, j)
		}
	}
	if joined.Next != nil { // stopped before it was in the list
		on, err := r.Descends(old, joined.Next.Commit)
		if gitx.Interrupted(err) {
			return nil, err
		}
		if on { // not if the commit is unknown
			add(*joined.Next)
		}
	}
	if g.Large() && len(list) == 0 {
		gone, err := lone(r, s, g.ID, old, removed)
		if err != nil {
			return nil, err
		}
		if gone != "" {
			add(store.Join{Task: gone})
		}
	}
	for _, p := range parts {
		if p.state.Status == store.Accepted && p.task.ID != store.Final {
			add(store.Join{Task: p.task.ID, Attempt: p.state.Attempt})
		}
	}
	for _, j := range list {
		if !slices.ContainsFunc(g.Tasks, func(t contract.Task) bool { return t.ID == j.Task }) {
			return nil, needsApproval{fmt.Errorf("task %s is no longer in the goal, but branch draoi/%s holds its accepted work: put %s back, or start over without that work: \"git branch -D draoi/%s\" drops the branch", j.Task, g.ID, taskFile(g.ID, j.Task), g.ID)}
		}
	}
	return list, nil
}

// lone is the only task that the goal had, if it is among removed and its work was
// accepted, or "". Its own state is gone with its folder, but not the goal's evidence.
func lone(r gitx.Repo, s *store.Store, goal, old string, removed []string) (string, error) {
	tasks, err := tasksAt(r, old, goal)
	if err != nil {
		return "", err
	}
	if len(tasks) != 1 || !contract.ValidName(tasks[0]) || !slices.Contains(removed, taskFile(goal, tasks[0])) {
		return "", nil
	}
	ev, err := s.LoadGoalEvidence()
	if err != nil || ev.Kind != "goal" || !ev.Proves(ev.Commit, ev.ContractHash) {
		return "", nil // nothing says that it was accepted
	}
	if on, err := r.Descends(old, ev.Commit); err != nil || !on {
		return "", nil
	}
	return tasks[0], nil
}

// tasksAt lists the tasks that a goal has at commit.
func tasksAt(r gitx.Repo, commit, goal string) (tasks []string, err error) {
	files, err := r.Files(commit)
	for _, p := range files {
		if id, ok := taskOf(goal, p); ok {
			tasks = append(tasks, id)
		}
	}
	return tasks, err
}

// unedited reports whether the task's files are those that its accepted work passed with, and
// notes that work if so. It checks out nothing, as nobody has been asked yet.
func (p *part) unedited(r gitx.Repo, s *store.Store, goal string, attempt int, files []file, modes bool) (bool, error) {
	ev, err := s.LoadEvidence(p.task.ID, attempt)
	if err != nil || ev.Kind != "task" || !ev.Proves(ev.Commit, ev.ContractHash) {
		return false, nil
	}
	for _, path := range append(slices.Clone(p.task.Proof), taskFile(goal, p.task.ID)) {
		data, exec, err := r.File(ev.Commit, path)
		if gitx.Interrupted(err) || errors.Is(err, gitx.ErrNotHere) {
			return false, err
		}
		i := slices.IndexFunc(files, func(f file) bool { return f.path == path })
		if err != nil || i < 0 || !sameText(data, files[i].data) || modes && exec != files[i].exec {
			return false, nil
		}
	}
	p.attempt, p.was, p.proof = attempt, ev.Commit, ev
	return true, nil
}

// staysDone finds which tasks of g stay accepted when it is approved on top of base, where its
// branch, at old, has the accepted work of list. early is what becomes of the proof of the others.
func staysDone(r gitx.Repo, s *store.Store, g contract.Goal, files []file, parts []*part, list []store.Join, base, old string, modes bool) (kept []string, early earlier, err error) {
	for _, j := range list {
		i := slices.IndexFunc(parts, func(p *part) bool { return p.task.ID == j.Task })
		if ok, err := parts[i].unedited(r, s, g.ID, j.Attempt, files, modes); err != nil {
			return nil, early, err
		} else if ok {
			kept = append(kept, j.Task)
		}
	}
	early, err = earlierProof(r, s, g, g.View(kept, false), files, list, base, old)
	return kept, early, err
}

// only is what of files a commit holds for view.
func only(files []file, view contract.Goal) []file {
	paths := append(goalFiles(view), ownFiles...)
	return slices.DeleteFunc(slices.Clone(files), func(f file) bool { return !slices.Contains(paths, f.path) })
}

// earlier is what an approval does with the proof of open tasks that the repo has already.
type earlier struct {
	off       []string // taken off the goal branch
	committed bool     // one of them is as approved, so no older version is known
	stay      []file   // in an older version, which other tests can need
	from      string   // the commit that has that version
	put       []file   // those of stay that the goal branch has in another version, or not at all
	foreign   []string // those of stay that are not as they were where the branch left HEAD
	gone      []string // what becomes of the tests that only the earlier approval had
	clear     []string // what the commit is built without, before its files are written
	back      []string // tests of the person that the goal branch lacks and gets back: also in put
	backAs    string   // in which version
}

// earlierProof looks at base, the goal branch at old if there is one. An older version stays
// if it does not fail for want of work: it is the repo's own, or accepted work passes with it.
func earlierProof(r gitx.Repo, s *store.Store, g, view contract.Goal, files []file, list []store.Join, base, old string) (e earlier, err error) {
	e.from = base
	left := base
	var before []string
	if old != "" {
		head, err := r.Head()
		if err != nil {
			return e, err
		}
		if left, err = r.MergeBase(head, old); err != nil {
			return e, err
		}
		if left == "" {
			left = head
		}
		tasks, err := tasksAt(r, old, g.ID)
		if err != nil {
			return e, err
		}
		// The approval of a single task puts its failing proof on the branch; that of several
		// never does. Of the versions before it, only that of the person's branch is sure not
		// to be one that an agent committed on the way.
		if len(tasks) < 2 && !passes(r, s, g, list, old) {
			e.from = left
			if before, err = proofAt(r, old, g.ID, tasks); err != nil {
				return e, err
			}
		}
	}
	on, err := r.Files(base)
	if err != nil {
		return e, err
	}
	fixed := append(goalFiles(view), ownFiles...)
	for _, p := range g.ProofFiles() {
		if slices.Contains(fixed, p) {
			continue
		}
		i := slices.IndexFunc(files, func(f file) bool { return f.path == p })
		data, exec, err := r.File(e.from, p)
		if err != nil && !noFile(err) {
			return e, err
		}
		same := err == nil && sameText(data, files[i].data)
		if err != nil || same {
			if slices.Contains(on, p) {
				e.off = append(e.off, p)
				e.clear = append(e.clear, p)
				e.committed = e.committed || same
			}
			continue
		}
		f := file{p, data, exec}
		e.stay = append(e.stay, f)
		if e.from != base {
			e.put = append(e.put, f)
			if slices.Contains(on, p) {
				e.clear = append(e.clear, p)
			}
		}
		if e.from != left {
			if was, _, err := r.File(left, p); err != nil || !sameText(was, data) {
				e.foreign = append(e.foreign, p)
			}
		}
	}
	for _, p := range before {
		if slices.Contains(g.ProofFiles(), p) || slices.Contains(fixed, p) || !slices.Contains(on, p) {
			continue
		}
		data, exec, err := r.File(left, p)
		if err != nil && !noFile(err) {
			return e, err
		}
		none := err != nil
		now, nowExec, err := r.File(base, p)
		if err != nil && !noFile(err) {
			return e, err
		}
		if !none && err == nil && sameText(now, data) {
			continue
		}
		note := ""
		if approval, aerr := s.LoadApproval(); aerr != nil {
			note = ", and no approval is left to compare it with"
		} else if was, wasExec, aerr := r.File(approval.BaseCommit, p); aerr != nil || err != nil || !bytes.Equal(was, now) || wasExec != nowExec {
			note = ", and is not as approved there now" // showBranch leaves it out
		}
		if none {
			e.gone = append(e.gone, name(p)+": is taken off the goal branch"+note)
		} else {
			e.gone = append(e.gone, name(p)+": goes back to the version of commit "+left+note)
			e.put = append(e.put, file{p, data, exec})
		}
		e.clear = append(e.clear, p)
	}
	return e, nil
}

// putBack finds the tests that the person's branch has, that the last approval, of several tasks,
// took off the goal branch, at old, and that no task of g lists now. That approval is at
// approved. The version is that of where the branches parted, so that a merge changes nothing.
func (e *earlier) putBack(r gitx.Repo, s *store.Store, g contract.Goal, old, approved string) error {
	if tasks, err := tasksAt(r, old, g.ID); err != nil || len(tasks) < 2 || approved == "" {
		return err
	}
	head, err := r.Head()
	if err != nil {
		return err
	}
	left, err := r.MergeBase(head, old)
	if err != nil {
		return err
	}
	if left == "" {
		left = head
	}
	changes, err := compare(r, left, old)
	if err != nil {
		return err
	}
	maps.DeleteFunc(changes, func(p, what string) bool { return what != "removed" || slices.Contains(g.ProofFiles(), p) })
	if len(changes) == 0 {
		return nil
	}
	last, err := goalAt(r, approved, g.ID)
	if err != nil {
		return err
	}
	var files []file
	for _, p := range last.ProofFiles() {
		if changes[p] == "" {
			continue
		}
		if _, _, err := r.File(head, p); errors.Is(err, gitx.ErrNoRef) {
			continue // a merge has nothing to delete
		} else if err != nil && !noFile(err) {
			return err
		}
		data, exec, err := r.File(left, p)
		if noFile(err) {
			continue // a link, which stays with the warning
		}
		if err != nil {
			return err
		}
		files = append(files, file{p, data, exec})
	}
	if len(files) == 0 {
		return nil
	}
	note := ""
	if approval, err := s.LoadApproval(); err != nil {
		note = ", though no approval is left to say that it was listed"
	} else if ok, err := holdsApproved(r, last, approved, approval.Hash); err != nil || !ok {
		return err
	}
	for _, f := range files {
		e.back = append(e.back, f.path)
	}
	e.backAs = "the version of commit " + left + note
	e.put = append(e.put, files...)
	return nil
}

// holdsApproved reports whether the files of g at commit have this hash. It checks out nothing.
func holdsApproved(r gitx.Repo, g contract.Goal, commit, hash string) (bool, error) {
	files, err := filesAt(r, g, commit)
	if err != nil {
		return false, err
	}
	got, err := sum(files, g)
	return err == nil && got == hash, nil
}

// filesAt is what commit has of the files of g. It checks out nothing.
func filesAt(r gitx.Repo, g contract.Goal, commit string) (files []file, err error) {
	for _, p := range append(goalFiles(g), ownFiles...) {
		data, exec, err := r.File(commit, p)
		if noFile(err) {
			continue // the hash says if it is needed
		}
		if err != nil {
			return nil, err
		}
		files = append(files, file{p, data, exec})
	}
	return files, nil
}

// goalAt is the goal at commit, with no more than what names its files.
func goalAt(r gitx.Repo, commit, goal string) (g contract.Goal, err error) {
	g.ID = goal
	tasks, err := tasksAt(r, commit, goal)
	if err != nil {
		return g, err
	}
	for _, id := range tasks {
		g.Tasks = append(g.Tasks, contract.Task{ID: id})
	}
	g.Proof, err = proofAt(r, commit, goal, tasks)
	return g, err
}

func noFile(err error) bool { return errors.Is(err, gitx.ErrNoRef) || errors.Is(err, gitx.ErrNotFile) }

// proofAt lists the proof that a goal, with these tasks, has at commit, or nothing if its
// files are not valid there. It checks out nothing, as nobody has been asked yet.
func proofAt(r gitx.Repo, commit, goal string, tasks []string) ([]string, error) {
	paths := []string{".draoi/goals/" + goal + "/GOAL.md"}
	for _, id := range tasks {
		if !contract.ValidName(id) {
			return nil, nil
		}
		paths = append(paths, taskFile(goal, id))
	}
	var files []file
	for _, p := range paths {
		data, _, err := r.File(commit, p)
		if noFile(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		files = append(files, file{path: p, data: data})
	}
	dir, remove, err := copied(files)
	if err != nil {
		return nil, err
	}
	defer remove()
	proof, err := contract.ListedProof(dir, goal, tasks)
	if err != nil {
		return nil, nil
	}
	return proof, nil
}

func sameText(a, b []byte) bool { return bytes.Equal(contract.LF(a), contract.LF(b)) }

// passes reports whether saved evidence shows accepted work of list passing with the proof
// that the goal branch, at old, has.
func passes(r gitx.Repo, s *store.Store, g contract.Goal, list []store.Join, old string) bool {
	return slices.ContainsFunc(list, func(j store.Join) bool {
		ev, err := s.LoadEvidence(j.Task, j.Attempt)
		if err != nil || ev.Kind != "task" || !ev.Proves(ev.Commit, ev.ContractHash) {
			return false
		}
		on, err := r.Descends(old, ev.Commit)
		if err != nil || !on {
			return false
		}
		changed, err := r.ChangedFiles(ev.Commit, old)
		return err == nil && !slices.ContainsFunc(changed, func(p string) bool { return slices.Contains(g.ProofFiles(), p) })
	})
}

// show says what becomes of the files, and shows those that the person's branch never had.
func (e earlier) show(out io.Writer, g contract.Goal) {
	if len(e.off) > 0 {
		fmt.Fprintln(out, "\nTests that leave the goal branch until the work they are for is accepted:")
		for _, p := range e.off {
			fmt.Fprintf(out, "  %s\n", name(p))
		}
		if e.committed {
			fmt.Fprintln(out, "If other tests need one of these files, change it without committing it. The goal branch then keeps the version from before.")
		}
	}
	if len(e.gone) > 0 {
		fmt.Fprintf(out, "\nTests of the earlier approval that no task lists now, and that fail without its work:\n  %s\n", strings.Join(e.gone, "\n  "))
	}
	if len(e.back) > 0 {
		fmt.Fprintln(out, "\nTests of yours that an earlier approval took off the goal branch, and that no task lists now. They go back on it, or a merge would delete them:")
		for _, p := range e.back {
			fmt.Fprintf(out, "  %s: %s\n", name(p), e.backAs)
		}
	}
	if len(e.stay) > 0 {
		fmt.Fprintf(out, "\nTests that the goal branch has in an older version for now, that of commit %s:\n", e.from)
	}
	for _, f := range e.stay {
		var tasks []string
		for _, t := range g.Tasks {
			if slices.Contains(t.Proof, f.path) {
				tasks = append(tasks, t.ID)
			}
		}
		with := "once all tasks are done"
		if len(tasks) > 0 {
			with = "with the accepted work of " + strings.Join(tasks, ", ")
		}
		fmt.Fprintf(out, "  %s: the version shown above comes in %s\n", name(f.path), with)
		if slices.Contains(e.foreign, f.path) {
			fmt.Fprintf(out, "  Your own branch does not have the older one:\n%s", block(f.data))
		}
	}
}

// partial builds what a goal with several tasks has approved on its branch, on top of base:
// files for view and those in older, which the hash leaves out, without the paths in removed.
func partial(r gitx.Repo, files []file, view contract.Goal, older []file, removed []string, base, message string, modes bool) (commit, hash string, err error) {
	files = only(files, view)
	if hash, err = sum(files, view); err != nil {
		return "", "", err
	}
	files = append(files, older...)
	if commit, err = build(r, files, removed, base, message); err != nil {
		return "", "", err
	}
	return commit, hash, verify(r, view, commit, hash, files, modes)
}

// tryAll runs the check of every task: of accepted work on commit, which is for view, and of
// an open task on that and its own proof. The error names every task that is not as it
// should be.
func tryAll(ctx context.Context, r gitx.Repo, g, view contract.Goal, cfg contract.Config, files []file, parts []*part, kept []string, commit, hash string, onBranch, modes bool, seal *guard, out io.Writer) error {
	type trial struct {
		p            *part
		view         contract.Goal
		commit, hash string
	}
	var trials []trial
	// All of them before anything runs.
	for _, p := range parts {
		if p.task.ID == store.Final {
			continue
		}
		t := trial{p, view, commit, hash}
		if p.was == "" {
			if err := ctx.Err(); err != nil {
				return err
			}
			var err error
			t.view = g.View(append(slices.Clone(kept), p.task.ID), false)
			if t.commit, t.hash, err = partial(r, files, t.view, nil, nil, commit, approves(g.ID), modes); err != nil {
				return err
			}
			p.base = t.commit
		}
		trials = append(trials, t)
	}
	fmt.Fprintln(out)
	var problems []error
	for _, t := range trials {
		p, id := t.p, t.p.task.ID
		what := "Baseline of task " + id
		if p.was != "" {
			what = "Accepted task " + id
		}
		if err := p.try(ctx, r, t.view, cfg, t.commit, seal, out); err != nil {
			if p.output != nil {
				fmt.Fprintf(out, "%s: the check could not be completed. Output, from setup if setup failed:\n%s", what, block(p.output))
			}
			return errors.Join(append(problems, fmt.Errorf("task %s: %w", id, err))...)
		}
		if p.ev.ContractHash != t.hash {
			return mismatch(errors.New("contract hash differs"))
		}
		went := describe(p.ev, t.hash)
		if p.was != "" {
			if p.passed() {
				fmt.Fprintf(out, "%s: its check still passes\n", what)
				continue
			}
			fmt.Fprintf(out, "%s: %s. Its output:\n%s", what, went, block(p.output))
			problems = append(problems, fmt.Errorf("task %s: its accepted work does not pass its check any more: the check %s. If a tool or this computer is why, repair that and approve again. If not, put it right on branch draoi/%s, or change %s or its tests, which opens the task again, and approve again", id, went, g.ID, taskFile(g.ID, id)))
			continue
		}
		err := p.baseline(g.ID, onBranch)
		switch {
		case err != nil:
			fmt.Fprintf(out, "%s: not as expected. Its output:\n%s", what, block(p.output))
			problems = append(problems, fmt.Errorf("task %s: %w", id, err))
		case gate.Baseline(p.ev, string(p.output), p.task) != nil:
			fmt.Fprintf(out, "%s: %s. It waits for other tasks, so TASK.md counts when it starts\n", what, went)
		case p.passed():
			fmt.Fprintf(out, "%s: passes, as expected\n", what)
		default:
			fmt.Fprintf(out, "%s: fails, as expected\n", what)
		}
	}
	if len(problems) > 0 {
		return needsApproval{errors.Join(problems...)}
	}
	return nil
}

// showTasks says of each task what its file means for the work, and in which order it goes.
func showTasks(out io.Writer, g contract.Goal, cfg contract.Config) {
	risky, waits := false, false
	for _, t := range g.Order() {
		fmt.Fprintf(out, "\nTask %s\n  check, now and after every attempt: %s\n", t.ID, name(t.Check))
		if len(t.DependsOn) > 0 {
			waits = true
			fmt.Fprintf(out, "  waits for: %s\n", names(t.DependsOn))
		}
		if len(t.Uses) > 0 {
			fmt.Fprintf(out, "  uses: %s\n", names(t.Uses))
		}
		fmt.Fprintf(out, "  owns: %s\n", names(t.Owns))
		if paths := cfg.RiskyPaths(t); len(paths) > 0 {
			risky = true
			fmt.Fprintf(out, "  RISKY: owns risky paths: %s\n", names(paths))
		}
		if list := covered(g, t); len(list) > 0 {
			fmt.Fprintln(out, "  covers:")
			for _, q := range list {
				fmt.Fprintf(out, "    %s\n", name(q))
			}
		}
	}
	if waits {
		fmt.Fprintln(out, "\nWhile a task waits for others, its check may fail for any reason. When it starts, its check has to do what its TASK.md says.")
	}
	if risky && g.ReviewOff {
		fmt.Fprintf(out, "\n%s\n", riskyUnreviewed)
	}
	fmt.Fprintf(out, "\nOrder of the work: %s\nAt most %d tasks at the same time (parallel). They share the goal's time and money.\n", inWords(g), g.Parallel)
}

// inWords groups the tasks of g by what they wait for.
func inWords(g contract.Goal) string {
	var groups []string
	members := map[string][]string{}
	for _, t := range g.Order() {
		slices.Sort(t.DependsOn) // of a copy
		after := "first"
		if len(t.DependsOn) > 0 {
			after = "after " + strings.Join(slices.Compact(t.DependsOn), ", ")
		}
		if members[after] == nil {
			groups = append(groups, after)
		}
		members[after] = append(members[after], t.ID)
	}
	for i, after := range groups {
		groups[i] = after + ": " + strings.Join(members[after], ", ")
	}
	return strings.Join(groups, "; ")
}

// showParts says what a yes does with the work that there is already. list is the accepted.
func showParts(out io.Writer, parts []*part, list []store.Join, kept []string, early earlier, g contract.Goal) {
	line := func(text string, what []string) {
		if len(what) > 0 {
			fmt.Fprintf(out, "\n"+text+": %s\n", strings.Join(what, ", "))
		}
	}
	var changed, again, unreviewed []string
	for _, p := range parts {
		switch id := p.task.ID; {
		case id == store.Final:
		case p.was != "":
			if !g.ReviewOff && settled(p.reviews, p.was) < 0 {
				unreviewed = append(unreviewed, id)
			}
		case slices.ContainsFunc(list, func(j store.Join) bool { return j.Task == id }):
			changed = append(changed, id)
		case p.work != "":
		case p.state.LastNumber() > 0:
			again = append(again, fmt.Sprintf("%s (%d attempts so far)", id, p.state.LastNumber()))
		}
	}
	line("Accepted already, and stays so if its check passes on the new commit", kept)
	line("warning: a yes keeps work that was accepted without a review on record", unreviewed)
	line("Accepted before, but open again, as TASK.md or its tests changed or its evidence is gone", changed)
	line("A yes starts these tasks over from the goal branch", again)
	for _, p := range parts {
		if p.work != "" {
			fmt.Fprintf(out, "\nTask %s: attempt %d %s. A yes keeps its work, commit %s. The next run judges it again, before it starts a builder for the task.\n", p.task.ID, p.state.Attempt, p.history(), p.work)
		} else if p.why != "" {
			fmt.Fprintf(out, "\nTask %s: attempt %d %s. A yes does not use its work, because %s.\n", p.task.ID, p.state.Attempt, p.history(), p.why)
		}
	}
	early.show(out, g)
}

// partsOf lists the tasks of g in the order of the work.
func partsOf(g contract.Goal) []*part {
	var parts []*part
	for _, t := range g.Order() {
		parts = append(parts, &part{task: t})
	}
	return parts
}
