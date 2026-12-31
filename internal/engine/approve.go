// Package engine drives a goal: approval, then the loop.
package engine

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/plan"
	"github.com/jjarrett21/draoi/internal/safefile"
	"github.com/jjarrett21/draoi/internal/store"
)

// ErrDeclined means the person did not say yes.
var ErrDeclined = errors.New("declined: nothing was changed")

// open returns what is saved about a goal in repo.
func open(repo gitx.Repo, goalID string) (*store.Store, error) {
	common, err := repo.CommonDir()
	if err != nil {
		return nil, err
	}
	return store.Open(repo.Root, common, goalID)
}

// Approve shows a goal under root, asks on in, and on a yes commits what it
// showed to the goal branch, once that commit has behaved as the task expects. Of several
// tasks, the branch gets the proof only of those whose work it has.
// The user's checkout is only read, apart from Draoi's own files under .draoi/.
func Approve(ctx context.Context, root, goalID string, personal contract.Personal, in io.Reader, out io.Writer) error {
	return approveWithin(ctx, standard(), root, goalID, personal, in, out)
}

func approveWithin(ctx context.Context, l limits, root, goalID string, personal contract.Personal, in io.Reader, out io.Writer) (err error) {
	r, err := gitx.Find(root)
	if err != nil {
		return err
	}
	root = r.Root
	online := r
	r = r.Offline() // until the yes
	// Validates the goal against the checkout and finds its proof files.
	g, _, err := loadGoal(r, goalID)
	if err != nil {
		return needsApproval{err}
	}
	s, err := open(r, goalID)
	if err != nil {
		return err
	}
	unlock, err := s.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	// Before the files are read, and before anything has run.
	if err := s.UpdateIgnore(); err != nil {
		return err
	}
	// Before any git call: a checkout can run a filter that an agent wrote. The old
	// approval stays in force until the branch moves.
	ctx, seal := newGuard(ctx, s, goalID)
	defer warnSettings(r, out)()
	defer seal.cancel()
	saving := false
	restore := func() error { return nil }
	defer func() {
		if !saving {
			if err = seal.leave(err); err != nil {
				err = errors.Join(err, restore())
			}
		}
	}()

	// Everything shown, run, hashed and committed comes from this one reading.
	files, err := readContract(root, g)
	if err != nil {
		return needsApproval{err}
	}
	g, cfg, hash, err := parse(files, goalID)
	if err != nil {
		return needsApproval{err}
	}
	setup, setupHash, err := resolve(cfg, personal)
	if err != nil {
		return needsApproval{err}
	}
	// Before the question: a yes would be of no use.
	used := []contract.Agent{setup.Build, setup.Takeover}
	if !g.ReviewOff {
		used = append(used, setup.Review)
	}
	for _, a := range used {
		if err := agent.Installed(a); err != nil {
			return err
		}
	}
	parts := partsOf(g)
	for _, p := range parts {
		if err := p.load(s, g.ReviewOff); err != nil {
			return err
		}
	}
	// Also for a goal that had several tasks before.
	final := &part{task: contract.Task{ID: store.Final}}
	if err := final.load(s, g.ReviewOff); err != nil {
		return err
	}
	if g.Large() || final.state != (store.TaskState{Status: store.Pending}) {
		parts = append(parts, final)
	}
	joined, err := s.LoadJoined()
	if err != nil {
		return err
	}
	rec, err := s.LoadRecord()
	if err != nil {
		return err
	}

	ref := "refs/heads/draoi/" + goalID
	if at, err := r.CheckedOut(ref); err != nil {
		return err
	} else if at != "" {
		return fmt.Errorf("branch draoi/%s is checked out in %s: switch that folder to another branch, then approve again", goalID, at)
	}
	old, err := r.Resolve(ref)
	if err != nil && !errors.Is(err, gitx.ErrNoRef) {
		return err
	}
	// One that cannot be read is not put back: an approval trusts only its hash.
	wasApproved, err := r.CommitAt(approvedRef(goalID))
	if gitx.Interrupted(err) {
		return err
	}
	canSave := func() error {
		if !g.Large() {
			return nil
		}
		if err := r.CanPutBack(approvedRef(goalID)); err != nil {
			return fmt.Errorf("the approved files cannot be saved in git: %w; then approve again", err)
		}
		return nil
	}
	if err := canSave(); err != nil {
		return err
	}
	base, from := old, "branch draoi/"+goalID
	if base == "" {
		from = "your HEAD"
		if base, err = r.Head(); err != nil {
			return err
		}
	}
	dirty, err := r.DirtyUnfiltered()
	if err != nil {
		return err
	}
	removed, err := stale(r, base, goalID, files)
	if err != nil {
		return err
	}
	// Whether git records the executable bit here.
	modes, err := r.FileMode()
	if err != nil {
		return err
	}
	list, err := acceptedOn(r, s, g, joined, parts, old, removed)
	if err != nil {
		return err
	}
	// What the goal branch will hold.
	view, kept := g, []string(nil)
	var early earlier
	if g.Large() {
		if kept, early, err = staysDone(r, s, g, files, parts, list, base, old, modes); err != nil {
			return err
		}
		view = g.View(kept, false)
	}
	if old != "" {
		if err := early.putBack(r, s, g, old, wasApproved); err != nil {
			return err
		}
	}

	var shown bytes.Buffer
	show(&shown, g, cfg, setup, files, removed, dirty, base, from, modes)
	for _, t := range g.Tasks {
		note := missesNote(root, goalID, t.ID)
		if g.Large() && note != "" {
			note = fmt.Sprintf("\nTask %s:%s", t.ID, note)
		}
		shown.WriteString(note)
	}
	moved := headNote(r, g, cfg, noted(rec, root))
	if moved != "" {
		fmt.Fprintf(&shown, "\nwarning: %s", moved)
	}
	if old != "" {
		if err := showBranch(&shown, r, g, cfg, files, slices.Concat(removed, early.clear, early.back), old, rec.Tip, moved != ""); err != nil {
			return err
		}
	}
	one := parts[0] // the only task, unless there are several
	// The states, approval and evidence as they are before anything runs.
	before := &whole{limits: l, repo: r, s: s, g: g, cfg: cfg, purse: newPurse(l, g)}
	spent := one.state
	if g.Large() {
		spent = final.state // of all tasks
	}
	before.purse.earlier(spent.ElapsedSec, spent.CostUSD)
	for _, p := range parts {
		if p.task.ID == store.Final || p.was != "" || g.Large() && slices.ContainsFunc(list, func(j store.Join) bool { return j.Task == p.task.ID }) {
			continue
		}
		p.last = &run{whole: before, task: p.task, st: p.state, reviews: p.reviews}
		if g.Large() {
			p.work, p.why = p.last.finishedPart(files, kept, old, wasApproved, modes)
		} else {
			p.work, p.why = p.last.finished(files, removed, old, modes)
		}
	}
	if g.Large() {
		showParts(&shown, parts, list, kept, early, g)
	} else {
		early.show(&shown, g)
		if old != "" && one.state.Status == store.Accepted && !g.ReviewOff && settled(one.reviews, old) < 0 {
			fmt.Fprintln(&shown, "\nwarning: the accepted work has no review on record. If its check still passes, a yes accepts it without one.")
		}
		if one.work != "" || one.why != "" {
			fmt.Fprintf(&shown, "\nAttempt %d %s. ", one.state.Attempt, one.history())
			if one.work != "" {
				fmt.Fprintf(&shown, "A yes keeps its work, commit %s. The next run puts it through everything again, before any builder starts.\n", one.work)
			} else {
				fmt.Fprintf(&shown, "A yes does not use its work, and starts again from the approved work, because %s.\n", one.why)
			}
		}
	}
	if warning := unset(cfg, used...); warning != "" {
		fmt.Fprintf(&shown, "\n%s", warning)
	}
	if err := ask(ctx, bufio.NewReader(in), out, shown.Bytes(), "Approve and run these commands?"); err != nil {
		return err
	}
	r = online
	before.repo = r
	now, err := readContract(root, g)
	if err != nil {
		return needsApproval{err}
	}
	if changed := differing(files, now); len(changed) > 0 {
		return needsApproval{fmt.Errorf("%s changed while the question was open: run approve again", names(changed))}
	}
	var nowHash string
	if personal, err = personal.Again(); err == nil {
		_, nowHash, err = resolve(cfg, personal)
	}
	if err != nil || nowHash != setupHash {
		return needsApproval{errors.Join(errors.New("the agents changed while the question was open: run approve again"), err)}
	}
	// The check can change it, for this approval and every later one.
	config := personal.See()
	defer func() {
		if changed := configNote(config, "the check of this approval"); changed != "" {
			fmt.Fprintf(out, "\nwarning: %s", changed)
		}
	}()
	at, err := seeHead(r)
	if err != nil {
		return err
	}
	// What runs from here on can be an agent's code, which can write to the saved
	// state and move HEAD.
	restore = func() error {
		// With a branch and no record, the next approve must still say so.
		if now, _ := r.Resolve(ref); old == "" && (seal.err != nil || now != old) {
			rec.Tip = base
		}
		if noted(rec, root) == (headAt{}) && headNote(r, g, cfg, at) != "" {
			note(rec, root, at)
		}
		err := s.SaveRecord(rec)
		for _, p := range parts {
			err = errors.Join(err, p.restore(s, g.ReviewOff))
		}
		if now, e := s.LoadJoined(); e != nil || !reflect.DeepEqual(now, joined) {
			err = errors.Join(err, s.SaveJoined(joined))
		}
		if wasApproved != "" {
			if now, e := r.CommitAt(approvedRef(goalID)); e != nil || now != wasApproved {
				err = errors.Join(err, r.PutBack(approvedRef(goalID), wasApproved))
			}
		}
		return err
	}
	// Before anything runs: an orphan of a killed run could disturb it.
	for _, p := range parts {
		if err := stopLeftover(&p.state, (&terminal{out: out}).say); err != nil {
			return err
		}
	}

	removed = append(removed, early.clear...) // files has the approved versions
	with := files
	if !g.Large() { // else partial takes them
		with = slices.Concat(files, early.put)
	}
	commit, err := build(r, with, removed, base, approves(goalID))
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Before anything runs: the commit must hold what was shown.
	if err := verify(r, g, commit, hash, with, modes); err != nil {
		return err
	}

	all, viewHash := commit, hash
	if g.Large() {
		if commit, viewHash, err = partial(r, files, view, early.put, removed, base, approves(goalID), modes); err != nil {
			return err
		}
		if err := tryAll(ctx, r, g, view, cfg, files, parts, kept, commit, viewHash, old != "", modes, seal, out); err != nil {
			return err
		}
	} else if err := one.tryAlone(ctx, r, s, g, cfg, files, commit, hash, old, modes, seal, out); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	// Before the branch moves, so that no approval has a state whose commit is not there.
	var carried []string
	for _, p := range parts {
		if p.work == "" || p.was != "" {
			continue
		}
		n, work, err := p.last.carry(ctx, p.work, p.last.base, cmp.Or(p.base, commit))
		if cerr := ctx.Err(); err != nil && (cerr != nil || gitx.Interrupted(err)) {
			return errors.Join(cerr, err)
		}
		if err == nil {
			p.number, p.work = n, work
			carried = append(carried, fmt.Sprintf("%s (attempt %d as attempt %d)", p.task.ID, p.last.st.Attempt, n))
			l.step()
		} else if g.Large() {
			why := name(err.Error())
			if both := (gitx.Conflict{}); errors.As(err, &both) {
				why = "it conflicts with what the goal branch has now. Both changed: " + names(both.Paths)
			}
			fmt.Fprintf(out, "\nwarning: the work of task %s, attempt %d, could not be kept, so the task starts over: %s\n", p.task.ID, p.last.st.Attempt, why)
		} else {
			fmt.Fprintf(out, "\nwarning: the work of attempt %d could not be kept, so the goal starts again from the approved work: %s\n", p.last.st.Attempt, name(err.Error()))
		}
	}
	// Again, as a check can have put something there: the old approval is removed next.
	if err := canSave(); err != nil {
		return err
	}
	// Approval is saved last, so a stop from here on leaves the goal unapproved.
	if err := moveUnapproved(s, seal.want, func() error {
		l.step()
		return r.MoveRef(ref, commit, old)
	}); err != nil {
		return err
	}
	l.step()
	joined = store.Joined{}
	for _, j := range list {
		if slices.Contains(kept, j.Task) {
			joined.List = append(joined.List, store.Join{Task: j.Task, Attempt: j.Attempt, Commit: commit})
		}
	}
	// From here on, a failure keeps what is new, in all that is saved.
	err = s.SaveJoined(joined)
	l.step()
	if g.Large() {
		wasApproved = all
		err = errors.Join(err, r.PutBack(approvedRef(goalID), all))
		l.step()
	}
	for _, p := range parts {
		if p.was != "" {
			err = errors.Join(err, p.keep(s, commit, viewHash, g.ReviewOff))
			l.step()
			continue
		}
		p.reset()
		err = errors.Join(err, p.saveOpen(s))
		l.step()
	}
	// What the check left in the record must not outlast a stop from here on.
	if err = errors.Join(err, s.SaveRecord(rec)); err != nil {
		return err
	}
	l.step()
	saving = true
	if err := s.SaveApproval(store.Approval{Hash: hash, Setup: setupHash, BaseCommit: commit, At: time.Now()}); err != nil {
		return err
	}
	l.step()
	// Only now: until an approval is saved, the next one must show them again.
	rec.Tip = commit
	note(rec, root, headAt{})
	if moved := headNote(r, g, cfg, at); moved != "" {
		note(rec, root, at)
		fmt.Fprintf(out, "\nwarning: %s", moved)
	}
	if err := s.SaveRecord(rec); err != nil {
		return err
	}
	if len(kept) > 0 {
		fmt.Fprintf(out, "\nThe accepted work still passes, so these tasks stay accepted: %s", strings.Join(kept, ", "))
	} else if one.was != "" {
		fmt.Fprintf(out, "\nThe accepted work still passes, so task %s stays accepted.", one.task.ID)
	}
	if g.Large() && len(carried) > 0 {
		fmt.Fprintf(out, "\nThe work of these tasks is kept, to be judged again by the next run: %s", strings.Join(carried, ", "))
	} else if one.number > 0 {
		fmt.Fprintf(out, "\nThe work of attempt %d is kept as attempt %d, to be judged again by the next run.", one.last.st.Attempt, one.number)
	}
	fmt.Fprintf(out, "\nApproved. Branch draoi/%s is at %s.\n", goalID, commit)
	return nil
}

// finished is the commit of an attempt that passed its check under the old approval, on
// top of base, before a limit ended the run, if files change nothing that it was built
// or checked with. why says what keeps such work from being used. Both are "" if there is
// none, or if a run failed on it since and no approval had kept it. What it reads only
// suggests that the work is finished: the next run judges it.
func (r *run) finished(files []file, removed []string, base string, modes bool) (commit, why string) {
	if r.st.Status != store.Verifying || r.st.Baseline {
		return "", ""
	}
	var err error
	if r.approval, err = r.s.LoadApproval(); err != nil || r.approval.BaseCommit != base {
		if !r.st.OverLimit && r.st.Kept == "" {
			return "", ""
		}
		return "", fmt.Sprintf("branch draoi/%s is not at a commit that is still approved", r.g.ID)
	}
	r.alone()
	changed, before, err := r.edited(files, removed, modes)
	return r.usable(changed, before, err)
}

// finishedPart is finished for an open task of a goal with several, whose approved files are
// at approved. The goal branch is at old, and the tasks in kept stay accepted. What changed
// for other tasks does not matter.
func (r *run) finishedPart(files []file, kept []string, old, approved string, modes bool) (commit, why string) {
	if r.st.Status != store.Verifying || r.st.Baseline {
		return "", ""
	}
	var err error
	if r.approval, err = r.s.LoadApproval(); err != nil || r.st.Base == "" || old == "" {
		switch {
		case !r.st.OverLimit && r.st.Kept == "":
			return "", ""
		case old == "":
			return "", fmt.Sprintf("branch draoi/%s is gone", r.g.ID)
		case err != nil:
			return "", "the approval that it was made under is not in force any more"
		}
		return "", "the commit that it is built on is not on record"
	}
	r.base = r.st.Base
	// Which other tasks had joined below it decides the hash, so that of the evidence counts.
	if ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt); err == nil {
		r.hash = ev.ContractHash
	}
	changed, before, err := r.editedPart(files, approved, modes)
	if commit, why = r.usable(changed, before, err); commit == "" {
		return "", why
	}
	if open := slices.DeleteFunc(slices.Clone(r.task.DependsOn), func(d string) bool { return slices.Contains(kept, d) }); len(open) > 0 {
		return "", "these tasks that it depends on are open again: " + names(open)
	}
	return commit, ""
}

// usable is what finished returns for an attempt that can have passed. changed, before and err
// are what edited says.
func (r *run) usable(changed []string, before contract.Goal, err error) (commit, why string) {
	limit := ""
	if err == nil {
		r.purse.bound(before)
		limit, _ = r.purse.spent()
	}
	switch {
	case !r.st.OverLimit && limit == "" && r.st.Kept == "":
		return "", ""
	case !r.st.OverLimit && limit == "":
		return "", "the last run could not finish judging it"
	case len(against(r.reviews, r.st.Attempt)) > 0:
		return "", "these findings speak against it: " + names(against(r.reviews, r.st.Attempt))
	case err != nil:
		return "", "the files approved before cannot be read: " + name(err.Error())
	case len(changed) > 0:
		return "", "more than limits, agents and \"review\" changed: " + names(changed)
	}
	ref := r.attemptRef(r.st.Attempt)
	if commit, err = r.repo.CommitAt(ref); err != nil {
		return "", fmt.Sprintf("%s cannot be read: %s", ref, name(err.Error()))
	}
	ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt)
	// Kept work need not have any yet, but what there is under this approval counts.
	needed := commit != r.st.Kept || err == nil && ev.Commit == commit && ev.ContractHash == r.hash
	if needed && (err != nil || ev.Kind != "task" || !ev.Proves(commit, r.hash)) {
		return "", "the saved evidence does not show that " + ref + " passed"
	}
	if why, n, err := r.inScope(commit); err != nil {
		return "", "its changes cannot be read: " + name(err.Error())
	} else if why != "" {
		return "", name(strings.ReplaceAll(why, "\n", " "))
	} else if n == 0 {
		return "", "it holds no changes"
	}
	return commit, ""
}

// edited names the files that differ from those of the approved commit in more than
// limits, agents, what a task uses and whether there is a review. before is the goal as it
// was approved.
func (r *run) edited(files []file, removed []string, modes bool) (changed []string, before contract.Goal, err error) {
	before = r.g
	// The goal had several tasks then, and the commit lacks the proof of open ones.
	if slices.ContainsFunc(removed, func(p string) bool { _, ok := taskOf(r.g.ID, p); return ok }) {
		return removed, before, nil
	}
	var old, now []file
	for _, f := range files {
		data, exec, err := r.repo.File(r.approval.BaseCommit, f.path)
		if err == nil {
			old = append(old, file{f.path, contract.LF(data), exec && modes})
		} else if !errors.Is(err, gitx.ErrNoRef) {
			return nil, before, err
		}
		now = append(now, file{f.path, contract.LF(f.data), f.exec && modes})
	}
	goal := ".draoi/goals/" + r.g.ID + "/GOAL.md"
	free := []string{goal, ".draoi/config.json", ".draoi/.gitignore"}
	changed = slices.DeleteFunc(differing(old, now), func(p string) bool { return slices.Contains(free, p) })
	changed = append(changed, removed...)
	all, before, err := r.compared(old, changed)
	if err != nil && len(changed) > 0 { // which is why, if a file is new or gone
		return changed, before, nil
	}
	return all, before, err
}

// editedPart is edited for a task of a goal with several, whose files the last approval left
// at approved. The files of other tasks are left out.
func (r *run) editedPart(files []file, approved string, modes bool) (changed []string, before contract.Goal, err error) {
	was, err := goalAt(r.repo, approved, r.g.ID)
	if err != nil {
		return nil, r.g, err
	}
	old, err := filesAt(r.repo, was, approved)
	if err != nil {
		return nil, r.g, err
	}
	if hash, err := sum(old, was); err != nil || hash != r.approval.Hash {
		return nil, r.g, errors.New("they are not the ones that were approved")
	}
	own := append(slices.Clone(r.task.Proof), taskFile(r.g.ID, r.task.ID), ".draoi/DOGMA.md")
	pick := func(from []file) (list []file) {
		for _, f := range from {
			if slices.Contains(own, f.path) {
				list = append(list, file{f.path, contract.LF(f.data), f.exec && modes})
			}
		}
		return list
	}
	return r.compared(old, differing(pick(old), pick(files)))
}

// compared completes what edited returns: old is all files as approved, and changed those
// that differ, before a look at what the goal's files say.
func (r *run) compared(old []file, changed []string) ([]string, contract.Goal, error) {
	before, goal := r.g, ".draoi/goals/"+r.g.ID+"/GOAL.md"
	g, cfg, hash, err := parse(old, r.g.ID)
	if err != nil || hash != r.approval.Hash {
		return nil, before, errors.Join(errors.New("they are not the ones that were approved"), err)
	}
	before = g
	for _, was := range g.Tasks {
		is := r.task
		if was.Uses, is.Uses = nil, nil; reflect.DeepEqual(was, is) {
			changed = slices.DeleteFunc(changed, func(p string) bool { return p == taskFile(g.ID, is.ID) })
		}
	}
	if !reflect.DeepEqual(lasting(g), lasting(r.g)) {
		changed = append(changed, goal)
	}
	if !reflect.DeepEqual(shared(cfg), shared(r.cfg)) {
		changed = append(changed, ".draoi/config.json")
	}
	return changed, before, nil
}

// lasting is what GOAL.md says besides its limits and whether there is a review.
func lasting(g contract.Goal) contract.Goal {
	g.Tasks = nil
	g.Attempts, g.AttemptTimeout, g.CheckTimeout, g.GoalTimeout, g.BudgetUSD, g.Parallel, g.ReviewOff = 0, 0, 0, 0, 0, 0, false
	return g
}

// shared is cfg without the agents. A list that is empty is as good as none.
func shared(cfg contract.Config) contract.Config {
	cfg.Agent, cfg.Model, cfg.AllowedTools, cfg.FakeScript, cfg.Agents, cfg.Roles = "", "", nil, nil, nil, nil
	for _, list := range []*[]string{&cfg.Env, &cfg.Protected, &cfg.Risky} {
		if len(*list) == 0 {
			*list = nil
		}
	}
	return cfg
}

// carry puts work, built on the approved commit from, on top of onto, as a new attempt.
func (r *run) carry(ctx context.Context, work, from, onto string) (n int, commit string, err error) {
	if n, err = r.free(ctx); err != nil {
		return 0, "", err
	}
	if commit, err = r.repo.Replay(work, from, onto, fmt.Sprintf("draoi: goal %s task %s attempt %d, kept as attempt %d", r.g.ID, r.task.ID, r.st.Attempt, n)); err != nil {
		return 0, "", err
	}
	if err := r.repo.PutBack(r.attemptRef(n), commit); err != nil {
		return 0, "", err
	}
	return n, commit, nil
}

// moveUnapproved removes the old approval and then moves the branch, so that no
// approval is ever in force over a branch it did not approve. If the move fails,
// first is put back: what this command saw before anything ran, not what is on
// disk by now.
func moveUnapproved(s *store.Store, first store.Seen, move func() error) error {
	if err := s.RemoveApproval(); err != nil {
		return err
	}
	err := move()
	if err != nil {
		err = errors.Join(err, s.PutBackApproval(first))
	}
	return err
}

// file is one file of the contract as it was read from the checkout.
type file struct {
	path string
	data []byte
	exec bool
}

func (f file) equal(o file) bool {
	return f.path == o.path && f.exec == o.exec && bytes.Equal(f.data, o.data)
}

// errLink means that the path itself is a symlink, and is behind none.
var errLink = errors.New("is a symlink")

// lstat is os.Lstat for rel under root that refuses to pass through, or end at,
// a symlink, so that neither a read nor a write can leave root. A missing path
// is fs.ErrNotExist.
func lstat(root, rel string) (fs.FileInfo, error) {
	parts := strings.Split(rel, "/")
	for i := range parts {
		sub := strings.Join(parts[:i+1], "/")
		info, err := os.Lstat(filepath.Join(root, sub))
		switch {
		case err != nil:
			return nil, err
		case info.Mode()&fs.ModeSymlink != 0 && i == len(parts)-1:
			return nil, fmt.Errorf("%s %w", name(sub), errLink)
		case info.Mode()&fs.ModeSymlink != 0:
			return nil, fmt.Errorf("%s is a symlink", name(sub))
		case i == len(parts)-1:
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("%s is not a regular file", name(sub))
			}
			return info, nil
		case !info.IsDir():
			return nil, fmt.Errorf("%s is not a folder", name(sub))
		}
	}
	return nil, fs.ErrNotExist
}

func readFile(root, rel string) (file, error) {
	info, err := lstat(root, rel)
	if err != nil {
		return file{}, err
	}
	data, err := safefile.ReadFile(filepath.Join(root, rel), syscall.O_NOFOLLOW)
	return file{path: rel, data: data, exec: info.Mode()&0o100 != 0}, err
}

// holds reports whether dir has f, comparing the executable bit only if modes.
func holds(dir string, f file, modes bool) bool {
	got, err := readFile(dir, f.path)
	return err == nil && bytes.Equal(contract.LF(got.data), contract.LF(f.data)) && (!modes || got.exec == f.exec)
}

// ownFiles are what every goal of a repo shares.
var ownFiles = []string{".draoi/.gitignore", ".draoi/config.json", ".draoi/DOGMA.md"}

// goalFiles lists the files that only g consists of.
func goalFiles(g contract.Goal) []string {
	dir := ".draoi/goals/" + g.ID
	paths := append(g.ProofFiles(), dir+"/GOAL.md")
	for _, t := range g.Tasks {
		paths = append(paths, taskFile(g.ID, t.ID))
	}
	return paths
}

func taskFile(goal, task string) string {
	return ".draoi/goals/" + goal + "/tasks/" + task + "/TASK.md"
}

// readContract reads every file an approval of g commits, sorted by path.
func readContract(root string, g contract.Goal) ([]file, error) {
	return readFiles(root, append(goalFiles(g), ownFiles...), math.MaxInt)
}

// readFiles reads paths, sorted, of at most most bytes together. A missing one is an error,
// unless every repo may lack it.
func readFiles(root string, paths []string, most int) ([]file, error) {
	slices.Sort(paths)
	var files []file
	for _, p := range slices.Compact(paths) {
		f, err := readFile(root, p)
		// Draoi's .gitignore appears with its first lock or save, which a clone
		// that only verifies has not had. The hash leaves it out.
		if (p == ".draoi/DOGMA.md" || p == ".draoi/.gitignore") && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if most -= len(f.data); most < 0 {
			return nil, fmt.Errorf("the files of the goal are together larger than %d MiB", safefile.MaxFile>>20)
		}
		files = append(files, f)
	}
	return files, nil
}

// copied writes files to a private folder.
func copied(files []file) (dir string, remove func(), err error) {
	if dir, err = os.MkdirTemp("", "draoi-contract-*"); err != nil {
		return "", nil, err
	}
	made := dir
	remove = func() { os.RemoveAll(made) }
	// Load refuses paths reached through a symlink, such as macOS's temp folder.
	if dir, err = filepath.EvalSymlinks(dir); err == nil {
		err = writeFiles(dir, files)
	}
	if err != nil {
		remove()
		return "", nil, err
	}
	return dir, remove, nil
}

// parse loads and hashes the contract from a private copy of files.
func parse(files []file, goalID string) (g contract.Goal, cfg contract.Config, hash string, err error) {
	dir, remove, err := copied(files)
	if err != nil {
		return
	}
	defer remove()
	if g, cfg, err = contract.Load(dir, goalID); err != nil {
		return
	}
	hash, err = contract.Hash(dir, g)
	return
}

// sum is the hash that a commit with files has for view, which files need have no more than.
func sum(files []file, view contract.Goal) (string, error) {
	dir, remove, err := copied(files)
	if err != nil {
		return "", err
	}
	defer remove()
	return contract.Hash(dir, view)
}

// resolve returns the agent of each role, and their hash.
func resolve(cfg contract.Config, p contract.Personal) (setup contract.Setup, hash string, err error) {
	if setup, err = cfg.Resolve(p); err == nil {
		hash, err = setup.Hash()
	}
	return setup, hash, err
}

// writeFiles writes files under root, never through a symlink.
func writeFiles(root string, files []file) error {
	for _, f := range files {
		full := filepath.Join(root, f.path)
		_, err := lstat(root, f.path)
		if err == nil {
			err = os.Remove(full)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if f.exec {
			mode = 0o755
		}
		if err := safefile.WriteNew(full, f.data, mode); err != nil {
			return err
		}
	}
	return nil
}

// differing names the files that are not the same in a and b.
func differing(a, b []file) []string {
	var changed []string
	for _, pair := range [][2][]file{{a, b}, {b, a}} {
		for _, f := range pair[0] {
			if !slices.ContainsFunc(pair[1], f.equal) {
				changed = append(changed, f.path)
			}
		}
	}
	slices.Sort(changed)
	return slices.Compact(changed)
}

// checkout adds a worktree at commit and requires it to hold the commit's files.
func checkout(r gitx.Repo, commit string) (dir string, remove func() error, err error) {
	dir, remove, err = r.AddWorktree(commit)
	if err != nil {
		return "", nil, err
	}
	conflicts, err := r.CheckoutConflicts(dir, commit)
	if err == nil && len(conflicts) > 0 {
		err = fmt.Errorf("%w: commit %s does not check out to the files it records: %s", gate.ErrCheckout, commit, names(conflicts))
	}
	if err != nil {
		return "", nil, errors.Join(err, remove())
	}
	return dir, remove, nil
}

// stale lists the contract files on base that are not among files: those the
// person removed or renamed.
func stale(r gitx.Repo, base, goalID string, files []file) ([]string, error) {
	all, err := r.Files(base)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(p string) bool {
		_, task := taskOf(goalID, p)
		return !task && p != ".draoi/DOGMA.md" || slices.ContainsFunc(files, func(f file) bool { return f.path == p })
	}), nil
}

// taskOf is the folder, under the goal's tasks, of a TASK.md at p.
func taskOf(goal, p string) (id string, ok bool) {
	id, ok = strings.CutPrefix(p, ".draoi/goals/"+goal+"/tasks/")
	return path.Dir(id), ok && path.Base(p) == "TASK.md"
}

// approves is the message of an approval's commits.
func approves(goal string) string { return "draoi: approve goal " + goal }

// build commits files on top of base, without the removed ones.
func build(r gitx.Repo, files []file, removed []string, base, message string) (commit string, err error) {
	dir, remove, err := checkout(r, base)
	if err != nil {
		return "", err
	}
	defer remove() // a worktree left behind is pruned by the next run

	clean, err := r.CommitAll(dir, base, "draoi: check normalization")
	if err != nil {
		return "", err
	}
	if clean != base {
		changed, err := r.ChangedFiles(base, clean)
		if err != nil {
			return "", err
		}
		return "", altered{changed, fmt.Errorf("the repo is not normalized: git would change %s on the next commit; run \"git add --renormalize .\", commit, and run this again", names(changed))}
	}

	for _, p := range removed {
		_, err := lstat(dir, p) // never through a symlink
		// The repo's own test can be one, and this removes only the link. Draoi makes none.
		if err == nil || errors.Is(err, errLink) && !strings.HasPrefix(p, ".draoi/") {
			err = os.Remove(filepath.Join(dir, p))
		}
		if err != nil {
			return "", fmt.Errorf("remove from the goal branch: %w", err)
		}
	}
	if err := writeFiles(dir, files); err != nil {
		return "", fmt.Errorf("copy into the goal branch: %w", err)
	}
	return r.CommitAll(dir, base, message)
}

// asAccepted reports whether paths are, in files, what they were in the commit
// that attempt's saved evidence shows passing. Anything that cannot be read
// makes it false, which sends the task back to a baseline run.
func asAccepted(r gitx.Repo, s *store.Store, task string, attempt int, paths []string, files []file, modes bool) bool {
	ev, err := s.LoadEvidence(task, attempt)
	if err != nil || ev.Kind != "task" || ev.ExitCode != 0 || ev.TimedOut || ev.Commit == "" {
		return false
	}
	dir, remove, err := checkout(r, ev.Commit)
	if err != nil {
		return false
	}
	defer remove()
	for _, p := range paths {
		i := slices.IndexFunc(files, func(f file) bool { return f.path == p })
		if i < 0 || !holds(dir, files[i], modes) {
			return false
		}
	}
	return true
}

// tryAlone runs the check of a goal's one task on commit, the new approval commit. p.was is
// set if that shows that its accepted work, on the goal branch at old, stays accepted.
func (p *part) tryAlone(ctx context.Context, r gitx.Repo, s *store.Store, g contract.Goal, cfg contract.Config, files []file, commit, hash, old string, modes bool, seal *guard, out io.Writer) error {
	// An accepted task may stay so only if its task file and proof are those of
	// the commit that was accepted. The goal branch can hold later edits.
	if old != "" && p.state.Status == store.Accepted {
		paths := append(slices.Clone(p.task.Proof), taskFile(g.ID, p.task.ID))
		if asAccepted(r, s, p.task.ID, p.state.Attempt, paths, files, modes) {
			p.attempt, p.was = p.state.Attempt, old
		}
	}
	checkErr := p.try(ctx, r, g, cfg, commit, seal, out)
	if p.output == nil {
		return checkErr
	}
	heading := "Baseline output of %s:"
	switch {
	case checkErr != nil:
		heading = "The check %s could not be completed. Output, from setup if setup failed:"
	case p.was != "":
		heading = "Output of the re-check of the accepted work, %s:"
	}
	fmt.Fprintf(out, "\n"+heading+"\n%s", name(p.task.Check), block(p.output))
	if checkErr != nil {
		return checkErr
	}
	if p.ev.ContractHash != hash {
		return mismatch(errors.New("contract hash differs"))
	}
	if p.was != "" && p.passed() {
		return nil
	}
	p.was = ""
	if err := p.baseline(g.ID, old != ""); err != nil {
		return needsApproval{err}
	}
	return nil
}

// verify requires a fresh checkout of commit to hold what was shown.
func verify(r gitx.Repo, g contract.Goal, commit, hash string, files []file, modes bool) error {
	dir, remove, err := checkout(r, commit)
	if err != nil {
		return err
	}
	defer remove()
	got, err := contract.Hash(dir, g)
	if err == nil && got != hash {
		err = errors.New("contents differ")
	}
	// The hash leaves out .draoi/.gitignore and the executable bits.
	var paths []string
	for _, f := range files {
		if holds(dir, f, modes) {
			continue
		}
		paths = append(paths, f.path)
		if err == nil {
			err = fmt.Errorf("%s differs or is missing", name(f.path))
		}
	}
	if err == nil {
		return nil
	}
	return mismatch(altered{paths, err})
}

// altered is an error for files that git does not commit as they are.
type altered struct {
	paths []string
	error
}

func mismatch(err error) error {
	return needsApproval{fmt.Errorf("the new commit does not hold the files you were shown (%w); a likely cause is .gitignore keeping a contract or proof file out of the commit", err)}
}

func missesPath(goal, task string) string {
	return ".draoi/goals/" + goal + "/tasks/" + task + "/misses.json"
}

// missesNote says which bugs the tests of a drafted goal were said to miss, or is "". An
// agent said so, and nothing depends on it.
func missesNote(root, goal, task string) string {
	_, err := lstat(root, missesPath(goal, task))
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	var misses []string
	if err == nil {
		misses, err = plan.ReadMissesAt(filepath.Join(root, ".draoi/goals", goal, "tasks"), task+"/misses.json")
	}
	if err != nil {
		return fmt.Sprintf("\nnote: what the reviewer of the draft said cannot be shown: %s\n", name(err.Error()))
	}
	if len(misses) == 0 {
		return ""
	}
	return "\nWhen this goal was planned, the review agent said that its tests would miss these bugs:\n" + blocks(misses)
}

func blocks(texts []string) string {
	var b strings.Builder
	for _, text := range texts {
		b.WriteString("-\n" + block([]byte(text)))
	}
	return b.String()
}

const riskyUnreviewed = "WARNING: review is off in GOAL.md, so no second agent looks for what the checks miss in this risky work. Turn it on, or read every line of the change yourself before you merge it."

func show(out io.Writer, g contract.Goal, cfg contract.Config, setup contract.Setup, files []file, removed, dirty []string, base, from string, modes bool) {
	task := g.Tasks[0]
	if g.Large() {
		fmt.Fprintf(out, "Goal %s, %d tasks, on top of commit %s (%s)\n\nFiles to be committed to draoi/%s, the tests of a task together with its accepted work:\n", g.ID, len(g.Tasks), base, from, g.ID)
	} else {
		fmt.Fprintf(out, "Goal %s, task %s, on top of commit %s (%s)\n\nFiles to be committed to draoi/%s:\n", g.ID, task.ID, base, from, g.ID)
	}
	for _, f := range files {
		mode := ""
		if f.exec && modes {
			mode = " (executable)"
		}
		fmt.Fprintf(out, "\n--- %s%s\n%s", name(f.path), mode, block(f.data))
	}

	if len(removed) > 0 {
		fmt.Fprintln(out, "\nFiles that will be removed from the goal branch:")
		for _, p := range removed {
			fmt.Fprintf(out, "  %s\n", name(p))
		}
	}

	fmt.Fprintln(out, "\nCommands that will run:")
	if cfg.Setup != "" {
		fmt.Fprintf(out, "  setup, before every check and attempt: %s\n", name(cfg.Setup))
	}
	if g.Large() {
		fmt.Fprintf(out, "  the check of each task, shown with it below\n  goal check, after all tasks pass: %s\n", name(g.Check))
	} else {
		fmt.Fprintf(out, "  task check, now and after every attempt: %s\n", name(task.Check))
		fmt.Fprintf(out, "  goal check, after the task passes: %s\n", name(g.Check))
	}
	showAgent(out, "agent", setup.Build)
	if setup.Takeover.Name != setup.Build.Name {
		showAgent(out, "takeover", setup.Takeover)
	}
	switch {
	case g.ReviewOff:
		fmt.Fprintf(out, "  %s\n", reviewOff)
	case setup.Review.Name == setup.Build.Name || setup.Review.Name == setup.Takeover.Name:
		fmt.Fprintf(out, "  review: %s, the agent shown above\n", name(setup.Review.Name))
	default:
		showAgent(out, "review", setup.Review)
	}
	if !g.ReviewOff {
		fmt.Fprintln(out, "  The reviewer can add small scripts, which Draoi runs on this computer to check later attempts.")
	}
	if len(cfg.Env) > 0 {
		fmt.Fprintf(out, "  extra environment variables passed in: %s\n", names(cfg.Env))
	}

	budget := "no limit"
	if g.BudgetUSD > 0 {
		budget = "$" + strconv.FormatFloat(g.BudgetUSD, 'f', -1, 64)
	}
	each := ""
	if g.Large() {
		each = " for each task"
	}
	fmt.Fprintf(out, "\nLimits: attempts %d%s, then %d more for the takeover, %s per attempt, %s per check, %s for the goal, budget %s\n",
		g.Attempts, each, g.Attempts, g.AttemptTimeout, g.CheckTimeout, g.GoalTimeout, budget)

	if g.Large() {
		showTasks(out, g, cfg)
	} else if risky := cfg.RiskyPaths(task); len(risky) > 0 {
		fmt.Fprintf(out, "\nRISKY: task %s owns risky paths: %s\n", task.ID, names(risky))
		if g.ReviewOff {
			fmt.Fprintln(out, riskyUnreviewed)
		}
	}

	dirty = slices.DeleteFunc(dirty, func(p string) bool {
		return slices.Contains(removed, p) || slices.ContainsFunc(files, func(f file) bool { return f.path == p })
	})
	if len(dirty) > 0 {
		fmt.Fprintln(out, "\nUncommitted files that will not be included:")
		for _, p := range dirty {
			fmt.Fprintf(out, "  %s\n", name(p))
		}
	}
}

// showAgent shows all of a on a line that starts with label, and lines under it. What
// Draoi says itself comes before anything from a file.
func showAgent(out io.Writer, label string, a contract.Agent) {
	source := "the repo's config"
	if a.Personal {
		source = "your personal config"
	}
	fmt.Fprintf(out, "  %s: %s (%s, from %s)", label, name(a.Name), kind(a), source)
	if a.Model != "" {
		fmt.Fprintf(out, ", model %s", name(a.Model))
	}
	if len(a.AllowedTools) > 0 {
		fmt.Fprintf(out, ", allowed tools %s", names(a.AllowedTools))
	}
	fmt.Fprintln(out)
	if len(a.Command) > 0 {
		// Quoted, so that it shows where each argument ends.
		fmt.Fprintf(out, "  agent command: %s\n", name(fmt.Sprintf("%q", a.Command)))
	}
	for i, command := range a.FakeScript {
		fmt.Fprintf(out, "  fake agent, attempt %d: %s\n", i+1, name(command))
	}
	if len(a.Env) > 0 {
		fmt.Fprintf(out, "  extra environment variables, for this agent only: %s\n", names(a.Env))
	}
}

// unset warns of the variables that "env" names for agents and that are not set, or
// is "".
func unset(cfg contract.Config, agents ...contract.Agent) string {
	env := slices.Clone(cfg.Env)
	for _, a := range agents {
		env = append(env, a.Env...)
	}
	var missing []string
	for _, v := range env {
		if _, ok := os.LookupEnv(v); !ok && !slices.Contains(missing, v) {
			missing = append(missing, v)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("warning: \"env\" names variables that are not set here, so nothing gets them: %s\n", names(missing))
}

// configNote says that the personal config changed during something, or is "". It
// may hold a secret, so nothing of it is shown.
func configNote(before contract.Seen, during string) string {
	if !before.Changed() {
		return ""
	}
	return fmt.Sprintf("your personal config, %s, changed while %s was going. Unless you did that yourself, read it before you approve any goal, in this repo or another.\n", name(before.Path), during)
}

// kind is what runs a, in a word.
func kind(a contract.Agent) string {
	if len(a.Command) > 0 {
		return "command"
	}
	return a.Use
}

// ask writes shown and question, and returns nil only for y or yes.
func ask(ctx context.Context, in *bufio.Reader, out io.Writer, shown []byte, question string) error {
	line, err := answer(ctx, in, out, append(shown, "\n"+question+" [y/N] "...))
	if err == nil && !strings.EqualFold(line, "y") && !strings.EqualFold(line, "yes") {
		err = ErrDeclined
	}
	return err
}

// answer writes shown, which ends in a question, and returns the line that answers it.
// It does not wait for input once ctx ends. A command that asks more than once passes the
// same in each time: it can hold the next answers already.
func answer(ctx context.Context, in *bufio.Reader, out io.Writer, shown []byte) (string, error) {
	// In one write, so that no answer counts if any of it was not shown.
	if _, err := out.Write(shown); err != nil {
		return "", fmt.Errorf("show what the question is about: %w", err)
	}
	var line string
	read := make(chan error, 1)
	go func() {
		text, err := in.ReadString('\n')
		line = strings.TrimSpace(text)
		read <- err
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case err := <-read:
		if cerr := ctx.Err(); cerr != nil {
			return "", cerr
		}
		if err != nil { // an answer cut off by end of input is none
			return "", ErrDeclined
		}
		return line, nil
	}
}

// Visible returns s with everything a terminal would act on or hide, such as
// escapes, a bare carriage return and bidirectional controls, written out as
// text. Newlines and tabs are kept.
func Visible(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\n' || r == '\t' || unicode.IsGraphic(r):
			b.WriteString(s[i : i+n])
		default:
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		}
		i += n
	}
	return b.String()
}

// block shows file contents or output, indented so that no line in it can pass
// for one of Draoi's own.
func block(data []byte) string {
	if len(data) == 0 {
		return "  (empty)\n"
	}
	return "  | " + strings.ReplaceAll(strings.TrimSuffix(Visible(string(data)), "\n"), "\n", "\n  | ") + "\n"
}

// name shows a file name or command on one line.
func name(s string) string {
	if !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsGraphic(r) }) {
		return strconv.Quote(s)
	}
	return s
}

func names(list []string) string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = name(s)
	}
	return strings.Join(out, ", ")
}
