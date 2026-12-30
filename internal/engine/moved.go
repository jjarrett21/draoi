package engine

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// head is where the person's HEAD is. Its zero value is one that is not known.
type headAt struct{ commit, branch string }

func seeHead(r gitx.Repo) (headAt, error) {
	branch, err := r.HeadBranch()
	if err != nil {
		return headAt{}, err
	}
	commit, err := r.Resolve("HEAD")
	if branch != "" && errors.Is(err, gitx.ErrNoRef) {
		err = nil // a branch with no commits yet
	}
	return headAt{commit, branch}, err
}

func (h headAt) String() string {
	on := "no branch"
	if h.branch != "" {
		on = name(strings.TrimPrefix(h.branch, "refs/heads/"))
	}
	if h.commit == "" {
		return on + " with no commits"
	}
	return on + " at " + name(h.commit)
}

// noted is where rec has the HEAD of the checkout root.
func noted(rec store.Record, root string) headAt {
	h := rec.Heads[store.PathKey(root)]
	return headAt{h.Commit, h.Branch}
}

// note changes rec.Heads. The zero value of h clears what it has for root.
func note(rec store.Record, root string, h headAt) {
	if h == (headAt{}) {
		delete(rec.Heads, store.PathKey(root))
		return
	}
	rec.Heads[store.PathKey(root)] = store.Head{Commit: h.commit, Branch: h.branch}
}

// headNote says that HEAD is not where it was, or is "" if it is or if was is not
// known. The person can have moved it, so it only tells.
func headNote(r gitx.Repo, g contract.Goal, cfg contract.Config, was headAt) string {
	if was == (headAt{}) {
		return ""
	}
	now, err := seeHead(r)
	if err != nil {
		return fmt.Sprintf("could not tell whether your HEAD moved since a run or approval began. It was on %s. %s\n", was, name(err.Error()))
	}
	if now == was {
		return ""
	}
	text := fmt.Sprintf("your HEAD moved since a run or approval began. It was on %s, and is now on %s.\n", was, now)
	if now.commit == was.commit {
		return text
	}
	text += "If you did that yourself, all is well. If not, read what changed before you approve, build on it or merge:\n"
	if was.commit == "" || now.commit == "" {
		return text
	}
	changes, err := compare(r, was.commit, now.commit)
	if err != nil {
		return text + "  the changes cannot be listed: " + name(err.Error()) + "\n"
	}
	outside, owned := split(changes, g, cfg)
	return text + strings.Join(append(outside, owned...), "") + readWith(was.commit, now.commit)
}

// compare maps each path that differs between two commits to what happened to it.
func compare(r gitx.Repo, from, to string) (map[string]string, error) {
	changed, err := r.ChangedFiles(from, to)
	if err != nil {
		return nil, err
	}
	before, err := r.Files(from)
	if err != nil {
		return nil, err
	}
	after, err := r.Files(to)
	if err != nil {
		return nil, err
	}
	slices.Sort(before)
	slices.Sort(after)
	changes := map[string]string{}
	for _, p := range changed {
		changes[p] = "changed"
		if _, was := slices.BinarySearch(before, p); !was {
			changes[p] = "added"
		} else if _, is := slices.BinarySearch(after, p); !is {
			changes[p] = "removed"
		}
	}
	return changes, nil
}

// split makes a line of each change, apart for those that the scope check would
// refuse for every task.
func split(changes map[string]string, g contract.Goal, cfg contract.Config) (outside, owned []string) {
	paths := make([]string, 0, len(changes))
	for p := range changes {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		line := "  " + changes[p] + ": " + name(p) + "\n"
		if !slices.ContainsFunc(g.Tasks, func(t contract.Task) bool { return gate.Scope([]string{p}, g, t, cfg) == nil }) {
			outside = append(outside, line)
		} else {
			owned = append(owned, line)
		}
	}
	return outside, owned
}

// readWith is the command that shows what differs, without what an agent can set
// up to have git show something else.
func readWith(from, to string) string {
	return fmt.Sprintf("  git --no-replace-objects diff --text --no-ext-diff --no-textconv %s %s\n", from, to)
}

// showBranch says what the goal branch, which is at old, holds besides the files
// shown. An agent can have moved it, and no gate looks below the approved commit.
// known is where Draoi last left it, or "".
func showBranch(out io.Writer, r gitx.Repo, g contract.Goal, cfg contract.Config, files []file, removed []string, old, known string, headMoved bool) error {
	head, err := r.Head()
	if err != nil {
		return err
	}
	left, err := r.MergeBase(head, old)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nBranch draoi/%s already exists, and approving builds on what it holds.\n", g.ID)
	switch left {
	case "":
		left = head
		fmt.Fprintln(out, "It shares no history with your HEAD, so it is compared with HEAD.")
	case head:
	default:
		fmt.Fprintf(out, "It left your HEAD at commit %s. HEAD has moved on since.\n", left)
	}

	// The merge base alone misses a branch that was moved back in, or along with,
	// the person's own history.
	from := []string{left}
	recorded := known != ""
	if recorded && known != old {
		at, err := r.Resolve(known)
		switch {
		case errors.Is(err, gitx.ErrNoRef), errors.Is(err, gitx.ErrNotHere):
			recorded = false
			fmt.Fprintf(out, "WARNING: Draoi's record has it at %s, a commit that is no longer there, so what changed since cannot be listed. It is now at %s.\n", name(known), old)
		case err != nil:
			return err
		default:
			fmt.Fprintf(out, "Draoi's record has it at %s, and it is now at %s.\n", at, old)
			if at != left {
				from = append(from, at)
			}
		}
	}
	also := "it also changes files"
	if !recorded {
		if known == "" {
			fmt.Fprintln(out, "\nWARNING: Draoi has no record of where it left this branch, so it cannot tell which commits are its own.")
		}
		// The merge base shows nothing for a branch that was moved back.
		if also = "compared with your HEAD, it has other versions of files"; left != head {
			from = append(from, head)
		}
	}
	changes := map[string]string{}
	var read string
	for _, commit := range from {
		found, err := compare(r, commit, old)
		if err != nil {
			return err
		}
		for p, what := range found {
			if !slices.Contains(removed, p) && !slices.ContainsFunc(files, func(f file) bool { return f.path == p }) {
				changes[p] = what
			}
		}
		if len(found) > 0 || !recorded && commit == head {
			read += readWith(commit, old)
		}
	}
	outside, owned := split(changes, g, cfg)
	no, the := "the task does not own", "the task owns"
	if g.Large() {
		no, the = "no task owns", "the tasks own"
	}
	if len(outside) > 0 {
		fmt.Fprintf(out, "\nWARNING: %s that %s. No scope check has covered them:\n%s", also, no, strings.Join(outside, ""))
	}
	if len(owned) > 0 {
		fmt.Fprintf(out, "\nFiles it changes that %s:\n%s", the, strings.Join(owned, ""))
	}
	if len(changes) == 0 && !recorded {
		fmt.Fprintf(out, "No other file differs from your HEAD. That says nothing if your HEAD was moved too: look at \"git log draoi/%s\".\n", g.ID)
	} else if len(changes) == 0 {
		fmt.Fprintf(out, "Compared with commit %s, it changes no files besides the ones shown above.\n", strings.Join(from, " and with "))
		return nil
	}
	fmt.Fprintf(out, "\nTo read the changes:\n%s", read)
	start := "To start over from your HEAD, answer no, drop the branch and approve again:"
	if headMoved {
		start = "Starting over builds on your HEAD, which moved too: see above, and put it right first if that was not you. Then answer no, drop the branch and approve again:"
	}
	fmt.Fprintf(out, "%s\n  git branch -D draoi/%s\n", start, g.ID)
	if len(outside) > 0 { // again, since a long list can have pushed the first one off the screen
		fmt.Fprintf(out, "\nWARNING: files outside what %s: %d. They are listed above. Read them before you say yes.\n", the, len(outside))
	}
	if !recorded {
		fmt.Fprintln(out, "\nWARNING: Draoi cannot tell which commits on this branch are its own. Read the changes before you say yes.")
	}
	return nil
}
