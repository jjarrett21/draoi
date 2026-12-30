package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/review"
	"github.com/jjarrett21/draoi/internal/store"
)

const reviewOff = "Review: off in GOAL.md. Work is accepted on its checks alone."

// overLimit is the error of a review that a limit of GOAL.md ended.
type overLimit struct{ limit, why string }

func (e overLimit) Error() string { return e.why }

// cutOff is the error of a review that its share of the money ended, while the goal has more.
type cutOff struct{ why string }

func (e cutOff) Error() string { return e.why }

// stopped ends the run for an error of gates. Work that passed its checks stays
// verifying, so that it is not lost.
func (r *run) stopped(err error) (Outcome, error) {
	var over overLimit
	if errors.As(err, &over) {
		return r.outOf(over.limit, over.why)
	}
	return "", err
}

// standing is every blocking finding of rv that nobody waived.
func standing(rs store.Reviews, rv store.Review) []store.Finding {
	var found []store.Finding
	for _, f := range rv.Findings {
		if _, waived := rs.Waived[f.ID]; f.Blocking() && !waived {
			found = append(found, f)
		}
	}
	return found
}

// unresolved is every blocking finding that nobody waived.
func unresolved(rs store.Reviews) []store.Finding {
	var found []store.Finding
	for _, rv := range rs.List {
		found = append(found, standing(rs, rv)...)
	}
	return found
}

// pick returns those of found that ids names.
func pick(found []store.Finding, ids []string) []store.Finding {
	return slices.DeleteFunc(slices.Clone(found), func(f store.Finding) bool { return !slices.Contains(ids, f.ID) })
}

// settled is the index of the review that lets commit be accepted, or -1. The caller
// looks at the contract it was made under. An entry that says only what kept the commit
// from a review means nothing once all of that is waived.
func settled(rs store.Reviews, commit string) int {
	for i := len(rs.List) - 1; i >= 0; i-- {
		if rv := rs.List[i]; rv.Commit == commit {
			if len(standing(rs, rv)) > 0 || slices.ContainsFunc(rv.Still, func(id string) bool { _, ok := rs.Waived[id]; return !ok }) {
				break
			}
			if rv.Done {
				return i
			}
		}
	}
	return -1
}

const foundAgain = "found again as "

// fate is what became of finding f of review i.
func fate(rs store.Reviews, i int, f store.Finding) string {
	if _, waived := rs.Waived[f.ID]; waived {
		return "waived"
	}
	became := "open"
	for _, later := range rs.List[i+1:] {
		if !later.Done {
			if slices.Contains(later.Still, f.ID) {
				became = "open" // it blocks again
			}
			continue
		}
		if became != "open" {
			continue // the first review after it says
		}
		became = "fixed"
		for _, again := range later.Findings {
			if again.Blocking() && again.Kind == f.Kind && again.File == f.File {
				became = foundAgain + name(again.ID)
				break
			}
		}
	}
	return became
}

// stillOpen is every blocking finding that nothing has settled yet.
func stillOpen(rs store.Reviews) []store.Finding {
	var found []store.Finding
	for i, rv := range rs.List {
		for _, f := range rv.Findings {
			if f.Blocking() && fate(rs, i, f) == "open" {
				found = append(found, f)
			}
		}
	}
	return found
}

// lets reports whether commit may be on the goal branch as far as reviews go.
func (r *run) lets(commit string) bool {
	if r.g.ReviewOff {
		return true
	}
	i := settled(r.reviews, commit)
	return i >= 0 && r.reviews.List[i].ContractHash == r.hash
}

// spares is the index of the finished review that spares commit one of its own, because a
// person waived all that blocked in it, or -1. It is of commit, or of another with the
// same files. That one's tree can be read this late: git checks what it reads of a commit
// against its hash. If git cannot read one, it spares nothing.
//
// One of several tasks can have to wait to join after its review, also for the next run. So any
// review that lets commit join spares it another. After a kill there is none: see disbelieve.
func (r *run) spares(commit string) int {
	if r.team != nil && !r.g.ReviewOff && r.lets(commit) {
		return settled(r.reviews, commit)
	}
	waived := func(commit string) int {
		i := settled(r.reviews, commit)
		if i >= 0 && r.reviews.List[i].ContractHash == r.hash && slices.ContainsFunc(r.reviews.List[i].Findings, store.Finding.Blocking) {
			return i
		}
		return -1
	}
	if i := waived(commit); i >= 0 || commit == "" {
		return i
	}
	for _, rv := range r.reviews.List {
		if i := waived(rv.Commit); i >= 0 {
			tree, err := r.repo.Tree(commit)
			if other, oerr := r.repo.Tree(rv.Commit); err == nil && oerr == nil && other == tree {
				return i
			}
		}
	}
	return -1
}

// counts reports whether commit needs no review any more, as spares says.
func (r *run) counts(commit string) bool { return r.spares(commit) >= 0 }

// disbelieve takes the contract off every saved review but those of tasks whose work the goal
// branch holds, so that none lets work be accepted: a killed run did not write them back
// from memory. Saved at once, as only this run knows of the kill. Findings still block.
func (r *run) disbelieve() error {
	if r.g.ReviewOff {
		return nil
	}
	for i := range r.reviews.List {
		if rv := &r.reviews.List[i]; r.isFinal() || !r.onBranch(rv.Commit) {
			rv.ContractHash = ""
		}
	}
	return r.s.SaveReviews(r.task.ID, r.reviews)
}

func (r *run) noReview() string {
	return fmt.Sprintf("branch draoi/%s has no review on record that lets it be accepted", r.g.ID)
}

// findings is what the next worker is told of: what the last finished review found,
// with what kept later work from one, or on a fresh start everything since approval.
func (r *run) findings(fresh bool) []store.Finding {
	all := unresolved(r.reviews)
	if fresh {
		return all
	}
	var ids []string
	for i := len(r.reviews.List) - 1; i >= 0; i-- {
		rv := r.reviews.List[i]
		for _, f := range rv.Findings {
			ids = append(ids, f.ID)
		}
		ids = append(ids, rv.Still...)
		if rv.Done {
			break
		}
	}
	return pick(all, ids)
}

// record adds rv to the reviews and saves them.
func (r *run) record(rv store.Review) error {
	r.reviews.List = append(r.reviews.List, rv)
	return r.s.SaveReviews(r.task.ID, r.reviews)
}

// refuse is the verdict on work that found speaks against.
func (r *run) refuse(why string, found []store.Finding) verdict {
	r.proven = false
	var list, entries []string
	for _, f := range found {
		list = append(list, fmt.Sprintf("%s (%s in %s)", name(r.id(f.ID)), name(f.Kind), name(f.File)))
		entries = append(entries, f.Kind+"\x00"+f.File)
	}
	slices.Sort(entries)
	return verdict{why: why + ": " + strings.Join(list, ", "), findings: strings.Join(slices.Compact(entries), "\n")}
}

// refused is the verdict on work that is the same as some that a review refused, so
// that asking again until a review finds nothing gets nowhere.
func (r *run) refused(n int, commit, tree string) (verdict, bool, error) {
	for _, rv := range r.reviews.List {
		found := standing(r.reviews, rv)
		if !rv.Done || len(found) == 0 || r.trees[rv.Commit] != tree {
			continue
		}
		if rv.Attempt == n { // the run was stopped before it could count the failure
			return r.refuse("the review found problems that block the work", found), true, nil
		}
		v := r.refuse(fmt.Sprintf("the same work as attempt %d, which a review refused", rv.Attempt), found)
		if r.onBranch(commit) {
			return v, true, nil
		}
		return v, true, r.record(store.Review{Attempt: n, Commit: commit, ContractHash: r.hash, Takeover: r.st.Takeover, Still: idsOf(found)})
	}
	return verdict{}, false, nil
}

// over is the error for work that passed its check when a limit ended the run.
func (r *run) over(n int, limit, why string) error {
	if r.isFinal() {
		return overLimit{limit, why + ". All checks passed, but the review of the whole goal is not finished"}
	}
	return overLimit{limit, fmt.Sprintf("%s. Attempt %d passed its check but its review is not finished. Its work is kept as %s", why, n, r.attemptRef(n))}
}

// scripts runs the scripts that showed a bug in the work of earlier attempts on
// attempt n's commit. still has the ids of those that do not pass, and log is that
// of the first, for the caller to close.
func (r *run) scripts(ctx context.Context, n int, commit string) (still []string, log *os.File, err error) {
	earlier := r.reviews
	earlier.List = slices.DeleteFunc(slices.Clone(earlier.List), func(rv store.Review) bool { return rv.Attempt == n })
	for _, f := range unresolved(earlier) {
		if !f.Shown {
			continue
		}
		// Work that the branch holds, or that needs no review any more, starts no agent.
		if limit, why := r.purse.spent(); limit != "" && !r.onBranch(commit) && !r.counts(commit) {
			log.Close()
			return nil, nil, r.over(n, limit, why)
		}
		_, v, err := r.script(ctx, n, commit, f)
		if err != nil {
			log.Close()
			return nil, nil, err
		}
		if v.why != "" {
			still = append(still, f.ID)
			if log == nil {
				log = v.log
				continue
			}
		}
		v.log.Close()
	}
	return still, log, nil
}

func (r *run) script(ctx context.Context, n int, commit string, f store.Finding) (store.Evidence, verdict, error) {
	path := filepath.Join(r.s.AttemptDir(r.task.ID, n), "finding-"+f.ID+".log")
	return r.judge(ctx, "finding", "script of finding "+r.id(f.ID), r.task.Uses, f.Script, commit, path)
}

// review has the review agent look at attempt n's commit, which passed its checks,
// and saves what it found. One that did not review it gets a second try, and so does one that
// its share of the money cut off.
func (r *run) review(ctx context.Context, n int, commit string) (store.Review, error) {
	rv := store.Review{Attempt: n, Commit: commit, ContractHash: r.hash, By: r.agents.Review.Name, Takeover: r.st.Takeover, Done: true}
	path := filepath.Join(r.s.AttemptDir(r.task.ID, n), "review.log")
	var whys []string
	var cut cutOff
	again := false
	for {
		r.say("Review of %s", r.named(n))
		found, why, err := r.inspect(ctx, n, commit, path)
		if errors.As(err, &cut) && !again {
			again = true
			r.say("The review does not count: %s\nTrying once more", err)
			continue
		}
		if err != nil {
			return store.Review{}, err
		}
		if why == "" {
			rv.Findings = found
			break
		}
		if whys = append(whys, why); len(whys) == 2 {
			return store.Review{}, fmt.Errorf("%w: agent %s did not review %s, and a second try went no better: %s; the output of the last try is in %s",
				gate.ErrEnvironment, name(r.agents.Review.Name), r.named(n), strings.Join(slices.Compact(whys), "; then: "), name(path))
		}
		r.say("The review does not count: %s\nTrying once more", name(why))
	}
	for i := range rv.Findings {
		f := &rv.Findings[i]
		if !f.Blocking() || f.Script == "" {
			continue
		}
		if limit, why := r.purse.spent(); limit != "" {
			return store.Review{}, r.over(n, limit, why)
		}
		// One that cannot be read would fail for ever, whatever the work is.
		if ok, err := gate.Parses(ctx, f.Script); err != nil {
			return store.Review{}, err
		} else if !ok {
			continue
		}
		ev, v, err := r.script(ctx, n, commit, *f)
		if err != nil {
			return store.Review{}, err
		}
		v.log.Close()
		// The shell gives 126 and 127 for what it cannot run, which shows nothing.
		f.Shown = !ev.TimedOut && ev.ExitCode != 0 && ev.ExitCode != 126 && ev.ExitCode != 127
	}
	return rv, r.record(rv)
}

// inspect starts the review agent once, in a worktree of its own, and returns what it
// found, or why that is not a review. Nothing else it leaves is used.
func (r *run) inspect(ctx context.Context, n int, commit, path string) (found []store.Finding, why string, err error) {
	// Before the agent starts: to it, no money left would read as no limit.
	if limit, why := r.purse.spent(); limit != "" {
		return nil, "", r.over(n, limit, why)
	}
	dir, remove, err := r.repo.AddWorktree(commit)
	if err != nil {
		return nil, "", fmt.Errorf("%w: add the review worktree: %w", gate.ErrEnvironment, err)
	}
	defer func() {
		if err := remove(); err != nil {
			r.say("warning: could not remove the review worktree: %s", name(err.Error()))
		}
	}()
	log, err := create(path)
	if err != nil {
		return nil, "", err
	}
	defer log.Close()
	if err := r.setup(ctx, dir, log); err != nil {
		return nil, "", err
	}
	if err := r.unchanged(); err != nil {
		return nil, "", err
	}
	from, prompt := r.base, ""
	if r.isFinal() {
		from = r.from
		prompt = wholePrompt(r.dogma, r.g, from, commit)
	} else {
		prompt = reviewPrompt(r.dogma, r.g, r.task, from, commit)
	}
	if err := r.handOver(dir, from, commit); err != nil {
		return nil, "", fmt.Errorf("%w: prepare the review: %w", gate.ErrEnvironment, err)
	}
	if err := replace(filepath.Join(filepath.Dir(path), "review.md"), prompt); err != nil {
		return nil, "", err
	}
	end, err := r.start(ctx, r.agents.Review, dir, prompt, log, n, "the review of "+r.named(n))
	switch {
	case err != nil:
		return nil, "", err
	case end.limit != "":
		return nil, "", r.over(n, end.limit, end.why)
	case end.timedOut > 0:
		return nil, fmt.Sprintf("it timed out after %s", end.timedOut), nil
	case end.used > 0:
		return nil, "", cutOff{fmt.Sprintf("the review used up its share ($%.2f) of budget_usd before it was done", end.used)}
	case end.failed != nil:
		return nil, end.failed.Error(), nil
	}
	used := 0
	for _, rv := range r.reviews.List {
		if rv.Attempt == n {
			used += len(rv.Findings)
		}
	}
	found, err = review.Read(dir, n, used)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "it left no " + review.File, nil
	} else if err != nil {
		return nil, err.Error(), nil
	}
	return found, "", nil
}

// emptyFolder makes the folder sub of the worktree dir, in place of whatever is there.
func emptyFolder(dir, sub string) error {
	// Setup can have put a link in its place.
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return errors.Join(fmt.Errorf("worktree %s is no longer a folder", dir), err)
	}
	path := filepath.Join(dir, sub)
	if err := gitx.RemoveAll(path); err != nil {
		return err
	}
	return os.Mkdir(path, 0o755)
}

// handOver gives the reviewer in dir the change since from and the check's output, in place
// of whatever the commit or its setup has there.
func (r *run) handOver(dir, from, commit string) error {
	given := filepath.Join(dir, review.Dir)
	if err := emptyFolder(dir, review.Dir); err != nil {
		return err
	}
	diff, err := create(filepath.Join(given, "changes.diff"))
	if err != nil {
		return err
	}
	defer diff.Close()
	if err := r.repo.Diff(from, commit, diff); err != nil {
		return err
	}
	log, err := create(filepath.Join(given, "check.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	_, err = io.Copy(log, io.NewSectionReader(r.checkLog, 0, math.MaxInt64))
	return err
}

// reportReviews writes the report's part about the reviews.
func (r *run) reportReviews(b *strings.Builder) {
	b.WriteString("\n## Review\n")
	if r.g.ReviewOff {
		fmt.Fprintln(b, reviewOff)
		return
	}
	if r.agents.Review.Name != "" {
		fmt.Fprintf(b, "Reviewer: %s\n", brief(r.agents.Review))
	}
	if len(r.reviews.List) == 0 {
		b.WriteString("No finished review is on record.\n")
	}
	for i, rv := range r.reviews.List {
		fmt.Fprintf(b, "\nAttempt %d, commit %s: ", rv.Attempt, name(rv.Commit))
		if !rv.Done {
			fmt.Fprintf(b, "not reviewed, because these findings still stand: %s\n", names(r.ids(rv.Still)))
			continue
		}
		if rv.From != "" {
			fmt.Fprintf(b, "has the same change as commit %s, which was reviewed\n", name(rv.From))
			continue
		}
		// An id is used once, so this is the copy that gates made of an earlier review.
		if of := slices.IndexFunc(r.reviews.List[:i], func(o store.Review) bool {
			return len(rv.Findings) > 0 && slices.Contains(o.Findings, rv.Findings[0])
		}); of >= 0 {
			fmt.Fprintf(b, "has the same files as attempt %d, which was reviewed\n", r.reviews.List[of].Attempt)
			continue
		}
		fmt.Fprintf(b, "reviewed by %s, findings: %d\n", name(rv.By), len(rv.Findings))
		for _, f := range rv.Findings {
			fmt.Fprintf(b, "- finding %s: %s, %s", name(r.id(f.ID)), name(f.Severity), name(f.Kind))
			if f.Blocking() {
				became := fate(r.reviews, i, f)
				if id, again := strings.CutPrefix(became, foundAgain); again {
					became = foundAgain + r.id(id)
				}
				fmt.Fprintf(b, ", %s", became)
			}
			fmt.Fprintf(b, "\n  file: %s\n%s", name(f.File), block([]byte(f.Situation)))
			w, waived := r.reviews.Waived[f.ID]
			if waived && f.Blocking() {
				fmt.Fprintf(b, "  the reason a person gave: %s\n", strconv.Quote(w.Reason))
			}
			switch {
			case !f.Blocking():
			case f.Script == "":
				b.WriteString("  It came without a script.\n")
			case waived:
				fmt.Fprintf(b, "  Its script, which Draoi does not use any more:\n%s", block([]byte(f.Script)))
			case f.Shown:
				fmt.Fprintf(b, "  Its script showed the problem. You can keep it as a test:\n%s", block([]byte(f.Script)))
			default:
				b.WriteString("  But its script did not show the problem, so Draoi does not use the script.\n")
			}
		}
	}
}
