package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// ErrNotWaivable matches the error for a finding that there is nothing to waive about.
var ErrNotWaivable = errors.New("nothing to waive")

// Waive shows a finding of a goal under root and asks on in why it is wrong. With an
// answer the finding blocks nothing any more, until the goal is approved again. It runs
// nothing and accepts nothing: the next run does.
func Waive(ctx context.Context, root, goalID, findingID string, in io.Reader, out io.Writer) error {
	repo, err := gitx.Find(root)
	if err != nil {
		return err
	}
	online := repo
	repo = repo.Offline() // until the answer
	g, _, err := contract.Load(repo.Root, goalID)
	if err != nil {
		return needsApproval{err}
	}
	s, err := open(repo, goalID)
	if err != nil {
		return err
	}
	unlock, err := s.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	w := &whole{limits: standard(), repo: repo, s: s, g: g, purse: newPurse(standard(), g)}
	if w.approval, err = s.LoadApproval(); err != nil {
		return err
	}
	if w.g, _, _, err = w.verified(); err != nil {
		return err
	}
	refuse := func(why string) error {
		return fmt.Errorf("%w: %s", ErrNotWaivable, why)
	}
	r := &run{whole: w, task: w.g.Tasks[0]}
	all := []*run{r}
	if w.g.Large() {
		t := &team{whole: w}
		if t.lanes, err = t.read(); err != nil {
			return err
		}
		t.mark()
		all, r = t.all(), nil
		for _, one := range all {
			if id, ok := strings.CutPrefix(findingID, one.label()+"/"); ok {
				r, findingID = one, id
			}
		}
	} else {
		r.alone()
		if r.st, err = s.LoadTask(r.task.ID); err != nil {
			return err
		}
		if r.reviews, err = s.LoadReviews(r.task.ID); err != nil {
			return err
		}
	}
	unknown := func(id string) error {
		var left []string
		for _, one := range all {
			left = append(left, one.ids(idsOf(stillOpen(one.reviews)))...)
		}
		if len(left) == 0 {
			left = []string{"none"}
		}
		return refuse(fmt.Sprintf("there is no finding %s; open findings: %s", name(id), names(left)))
	}
	if r == nil {
		return unknown(findingID)
	}
	task := r.task.ID
	if r.st.Status == store.Accepted {
		return refuse("the work is already accepted")
	}
	var rv store.Review
	var f store.Finding
	for _, one := range r.reviews.List {
		if i := slices.IndexFunc(one.Findings, func(f store.Finding) bool { return f.ID == findingID }); i >= 0 {
			rv, f = one, one.Findings[i]
		}
	}
	if f.ID == "" {
		return unknown(r.id(findingID))
	}
	id := r.id(f.ID)
	if r.team != nil { // which of its approved tests a task was reviewed with differs
		r.hash = rv.ContractHash
	}
	if !f.Blocking() {
		return refuse(fmt.Sprintf("finding %s is a note, which blocks nothing", id))
	}
	if _, waived := r.reviews.Waived[f.ID]; waived {
		return refuse(fmt.Sprintf("finding %s is already waived", id))
	}

	var shown bytes.Buffer
	of := "task " + task
	if r.isFinal() {
		of = "all tasks together"
	}
	fmt.Fprintf(&shown, "Finding %s of goal %s, %s: %s\n  found by %s in attempt %d, commit %s\n  file: %s\n%s",
		id, r.g.ID, of, name(f.Kind), name(rv.By), rv.Attempt, rv.Commit, name(f.File), block([]byte(f.Situation)))
	switch {
	case f.Script == "":
		shown.WriteString("It came without a script.\n")
	case f.Shown:
		fmt.Fprintf(&shown, "Its script, which later attempts have to pass unless you waive the finding:\n%s", block([]byte(f.Script)))
	default:
		fmt.Fprintf(&shown, "Its script did not show the problem, so Draoi does not use it:\n%s", block([]byte(f.Script)))
	}
	shown.WriteString("\nWaiving it lasts until you approve the goal again. The checks and all other findings still count.\n")
	reason, err := answer(ctx, bufio.NewReader(in), out, append(shown.Bytes(), "Why is this finding wrong? (empty to stop) "...))
	if err != nil {
		return err
	}
	if reason == "" {
		return ErrDeclined
	}
	r.repo = online

	r.reviews.Waived[f.ID] = store.Waiver{Reason: reason, At: time.Now()}
	// The waiver first: after a kill between the two, settle finds that the state lacks it.
	if err := s.SaveReviews(task, r.reviews); err != nil {
		return err
	}
	settle(&r.st, r.reviews)
	if err := s.SaveTask(task, r.st); err != nil {
		return fmt.Errorf("finding %s is waived, but the task's state could not be saved; the next run makes up for it: %w", id, err)
	}
	fmt.Fprintf(out, "\nFinding %s is waived.\n  your reason: %s\n", id, strconv.Quote(reason))
	if left := against(r.reviews, r.st.Attempt); len(left) > 0 {
		fmt.Fprintf(out, "Attempt %d is still refused, because of: %s\n", r.st.Attempt, names(r.ids(left)))
	}
	if r.st.Status != store.Blocked {
		next := fmt.Sprintf("run \"draoi run %s\"", r.g.ID)
		spent := all[len(all)-1].st // with several tasks, of the goal
		r.purse.earlier(spent.ElapsedSec, spent.CostUSD)
		r.purse.bound(r.g)
		if limit, _ := r.purse.spent(); limit != "" && !r.counts(cleared(r.reviews, r.st.Attempt)) {
			if next = r.raise(limit, r.waits()); r.team != nil {
				next = r.team.raise(limit)
			}
		}
		fmt.Fprintf(out, "Next: %s\n", next)
	}
	return nil
}

func idsOf(found []store.Finding) []string {
	var ids []string
	for _, f := range found {
		ids = append(ids, f.ID)
	}
	return ids
}

// against is the id of every finding that nobody waived and that keeps attempt n out.
func against(rs store.Reviews, n int) []string {
	var ids []string
	for _, rv := range rs.List {
		if rv.Attempt != n {
			continue
		}
		for _, id := range append(idsOf(standing(rs, rv)), rv.Still...) {
			if _, waived := rs.Waived[id]; !waived && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// cleared returns the commit of attempt n if it is on record and nothing stands against
// it, or else "".
func cleared(rs store.Reviews, n int) string {
	commit := ""
	for _, rv := range rs.List {
		if rv.Attempt == n {
			commit = rv.Commit
		}
	}
	if len(against(rs, n)) > 0 {
		return ""
	}
	return commit
}

// settle brings st up to date with the waivers that it does not know of yet. An attempt
// that only waived findings kept out is no longer a failure, and if it is the last one,
// the next run judges it again.
func settle(st *store.TaskState, rs store.Reviews) {
	before := rs
	before.Waived = map[string]store.Waiver{}
	var ids []string
	for id := range rs.Waived {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	known := strings.Fields(st.Waived)
	for _, id := range ids {
		if slices.Contains(known, id) {
			before.Waived[id] = rs.Waived[id]
		}
	}
	if len(before.Waived) == len(rs.Waived) {
		return
	}
	st.Waived = strings.Join(ids, " ")
	if st.Status == store.Accepted {
		return
	}
	seen, fewer := map[int]bool{}, false
	back := 0 // an attempt before the last that is to be judged again
	for _, rv := range rs.List {
		n := rv.Attempt
		if seen[n] || len(against(before, n)) == 0 || len(against(rs, n)) > 0 {
			continue
		}
		seen[n] = true
		last := n == st.Attempt
		// A run that was stopped while it judged the last attempt has not counted it.
		judging := !st.Baseline && (st.Status == store.Running || st.Status == store.Verifying)
		counted := !last || st.LastCounted == n && !judging
		if counted && rv.Takeover == st.Takeover && st.Counted > 0 {
			st.Counted--
			fewer = true
		}
		if last || n == st.LastCounted { // it was the last failure
			st.Reason, st.LastFailure, st.LastFailureHash, st.LastTree, st.LastFindings = "", "", "", "", ""
		}
		if last {
			st.Status, st.Baseline = store.Verifying, false
		} else if n == st.LastCounted && !st.RestartClean {
			back = n
		}
	}
	// The attempts after it were stopped before they counted. Their numbers stay used.
	if back > 0 && st.Status == store.Pending {
		st.Used = st.LastNumber()
		st.Attempt, st.Status, st.Baseline = back, store.Verifying, false
	}
	// With one fewer it is under its limit: fail blocks as soon as the limit is reached.
	if st.Status == store.Blocked && fewer {
		st.Status = store.Pending
	}
}
