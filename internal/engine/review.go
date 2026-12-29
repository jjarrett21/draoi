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

// stopped ends the run for an error of gates. Work that passed its checks stays
// verifying, so that it is not lost.
func (r *run) stopped(err error) (Outcome, error) {
	var over overLimit
	if errors.As(err, &over) {
		return r.outOf(over.limit, over.why)
	}
	return "", err
}

// superseded reports whether the commit of review i was reviewed again later.
func superseded(rs store.Reviews, i int) bool {
	return slices.ContainsFunc(rs.List[i+1:], func(later store.Review) bool { return later.Done && later.Commit == rs.List[i].Commit })
}

// unresolved is every blocking finding that nobody waived. Of the reviews of one
// commit only the last counts.
func unresolved(rs store.Reviews) []store.Finding {
	var found []store.Finding
	for i, rv := range rs.List {
		if superseded(rs, i) {
			continue
		}
		for _, f := range rv.Findings {
			if _, waived := rs.Waived[f.ID]; f.Blocking() && !waived {
				found = append(found, f)
			}
		}
	}
	return found
}

// pick returns those of found that ids names.
func pick(found []store.Finding, ids []string) []store.Finding {
	return slices.DeleteFunc(slices.Clone(found), func(f store.Finding) bool { return !slices.Contains(ids, f.ID) })
}

// settled is the index of the review that lets commit be accepted, or -1. The caller
// looks at the contract it was made under.
func settled(rs store.Reviews, commit string) int {
	for i := len(rs.List) - 1; i >= 0; i-- {
		if rv := rs.List[i]; rv.Commit == commit {
			if rv.Done && len(rv.Still) == 0 && len(unresolved(store.Reviews{List: []store.Review{rv}, Waived: rs.Waived})) == 0 {
				return i
			}
			break
		}
	}
	return -1
}

// fate is what became of finding f of review i.
func fate(rs store.Reviews, i int, f store.Finding) string {
	if _, waived := rs.Waived[f.ID]; waived {
		return "waived"
	}
	for _, later := range rs.List[i+1:] {
		if !later.Done {
			continue
		}
		for _, again := range later.Findings {
			if again.Blocking() && again.Kind == f.Kind && again.File == f.File {
				return "found again as " + name(again.ID)
			}
		}
		if later.Commit == rs.List[i].Commit {
			return "dropped, since another review of the same work did not find it"
		}
		return "fixed"
	}
	return "open"
}

// lets reports whether commit may be on the goal branch as far as reviews go.
func (r *run) lets(commit string) bool {
	if r.g.ReviewOff {
		return true
	}
	i := settled(r.reviews, commit)
	return i >= 0 && r.reviews.List[i].ContractHash == r.approval.Hash
}

func (r *run) noReview() string {
	return fmt.Sprintf("branch draoi/%s has no review on record that lets it be accepted", r.g.ID)
}

// findings is what the next worker is told of: what the last failed attempt was
// refused for, or on a fresh start everything since approval.
func (r *run) findings(fresh bool) []store.Finding {
	all := unresolved(r.reviews)
	if fresh {
		return all
	}
	var ids []string
	for _, rv := range r.reviews.List {
		if rv.Attempt == r.st.LastCounted {
			for _, f := range rv.Findings {
				ids = append(ids, f.ID)
			}
			ids = append(ids, rv.Still...)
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
		list = append(list, fmt.Sprintf("%s (%s in %s)", name(f.ID), name(f.Kind), name(f.File)))
		entries = append(entries, f.Kind+"\x00"+f.File)
	}
	slices.Sort(entries)
	return verdict{why: why + ": " + strings.Join(list, ", "), findings: strings.Join(slices.Compact(entries), "\n")}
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
	return r.judge(ctx, "finding", "script of finding "+f.ID, f.Script, commit, path)
}

// review has the review agent look at attempt n's commit, which passed its checks,
// and saves what it found. One that did not review it gets a second try.
func (r *run) review(ctx context.Context, n int, commit string) (store.Review, error) {
	rv := store.Review{Attempt: n, Commit: commit, ContractHash: r.approval.Hash, By: r.agents.Review.Name, Takeover: r.st.Takeover, Done: true}
	path := filepath.Join(r.s.AttemptDir(r.task.ID, n), "review.log")
	var whys []string
	for {
		fmt.Fprintf(r.out, "Review of attempt %d\n", n)
		found, why, err := r.inspect(ctx, n, commit, path)
		if err != nil {
			return store.Review{}, err
		}
		if why == "" {
			rv.Findings = found
			break
		}
		if whys = append(whys, why); len(whys) == 2 {
			return store.Review{}, fmt.Errorf("%w: agent %s did not review attempt %d, and a second try went no better: %s; the output of the last try is in %s",
				gate.ErrEnvironment, name(r.agents.Review.Name), n, strings.Join(slices.Compact(whys), "; then: "), name(path))
		}
		fmt.Fprintf(r.out, "The review does not count: %s\nTrying once more\n", name(why))
	}
	for i := range rv.Findings {
		f := &rv.Findings[i]
		if !f.Blocking() || f.Script == "" {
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
	over := func(limit, why string) error {
		return overLimit{limit, fmt.Sprintf("%s. Attempt %d passed its checks but has no review yet. Its work is kept as %s", why, n, r.attemptRef(n))}
	}
	// Before the agent starts: to it, no money left would read as no limit.
	if limit, why := r.spent(); limit != "" {
		return nil, "", over(limit, why)
	}
	dir, remove, err := r.repo.AddWorktree(commit)
	if err != nil {
		return nil, "", fmt.Errorf("%w: add the review worktree: %w", gate.ErrEnvironment, err)
	}
	defer func() {
		if err := remove(); err != nil {
			fmt.Fprintf(r.out, "warning: could not remove the review worktree: %s\n", name(err.Error()))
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
	if err := r.handOver(dir, commit); err != nil {
		return nil, "", fmt.Errorf("%w: prepare the review: %w", gate.ErrEnvironment, err)
	}
	text := reviewPrompt(r.dogma, r.g, r.task, r.approval.BaseCommit, commit)
	if err := replace(filepath.Join(filepath.Dir(path), "review.md"), text); err != nil {
		return nil, "", err
	}
	end, err := r.start(ctx, r.agents.Review, dir, text, log, n, fmt.Sprintf("the review of attempt %d", n))
	switch {
	case err != nil:
		return nil, "", err
	case end.limit != "":
		return nil, "", over(end.limit, end.why)
	case end.timedOut > 0:
		return nil, fmt.Sprintf("it timed out after %s", end.timedOut), nil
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

// handOver gives the reviewer in dir the change and the task check's output, in place
// of whatever the commit or its setup has there.
func (r *run) handOver(dir, commit string) error {
	// Setup can have put a link in its place.
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return errors.Join(fmt.Errorf("worktree %s is no longer a folder", dir), err)
	}
	given := filepath.Join(dir, review.Dir)
	if err := gitx.RemoveAll(given); err != nil {
		return err
	}
	if err := os.Mkdir(given, 0o755); err != nil {
		return err
	}
	diff, err := create(filepath.Join(given, "changes.diff"))
	if err != nil {
		return err
	}
	defer diff.Close()
	if err := r.repo.Diff(r.approval.BaseCommit, commit, diff); err != nil {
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
			fmt.Fprintf(b, "not reviewed, because the scripts of these findings still failed on it: %s\n", names(rv.Still))
			continue
		}
		fmt.Fprintf(b, "reviewed by %s, findings: %d\n", name(rv.By), len(rv.Findings))
		for _, f := range rv.Findings {
			fmt.Fprintf(b, "- finding %s: %s, %s", name(f.ID), name(f.Severity), name(f.Kind))
			if f.Blocking() {
				fmt.Fprintf(b, ", %s", fate(r.reviews, i, f))
			}
			fmt.Fprintf(b, "\n  file: %s\n%s", name(f.File), block([]byte(f.Situation)))
			switch {
			case !f.Blocking():
			case f.Script == "":
				b.WriteString("  It came without a script.\n")
			case f.Shown:
				fmt.Fprintf(b, "  Its script showed the problem. You can keep it as a test:\n%s", block([]byte(f.Script)))
			default:
				b.WriteString("  But its script did not show the problem, so Draoi does not use the script.\n")
			}
		}
	}
}
