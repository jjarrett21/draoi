package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jjarrett21/draoi/internal/engine"
)

const (
	sidePlain = "plain"
	sideDraoi = "draoi"

	claimDone    = "done"
	claimNotDone = "not done"
)

// Why a side is not done.
const (
	reasonSaid     = "NOT DONE"
	reasonNoAnswer = "no answer"
	reasonBoth     = "both words"
	reasonUnclear  = "unclear" // such as NOT YET DONE
	reasonTooLong  = "too long for the model"
	reasonTime     = "out of time"
	reasonBudget   = "out of budget" // for Draoi also goal_minutes, which has the same exit code
	reasonBlocked  = "blocked"
	reasonNoPlan   = "no valid plan"
	reasonRejected = "rejected"
	reasonStopped  = "stopped with an error"
	reasonDied     = "died twice" // from the network, a rate limit or Docker
)

// Record is what is known of one side's work on one issue.
type Record struct {
	Issue string `json:"issue"`
	Side  string `json:"side"`
	Task  string `json:"task"` // a hash of what both sides and the scoring get

	Starts         []Start `json:"starts"`
	Goal           string  `json:"goal,omitempty"` // of a plan
	Approved       bool    `json:"approved,omitempty"`
	ApproveSeconds float64 `json:"approve_seconds,omitempty"` // of each time the plan was shown
	ApproveShown   int     `json:"approve_shown,omitempty"`
	Versions       string  `json:"versions,omitempty"`

	Claim      string   `json:"claim,omitempty"` // "" while the side has not finished
	Reason     string   `json:"reason,omitempty"`
	Notes      []string `json:"notes,omitempty"`      // what is missing of the logs
	Unreadable bool     `json:"unreadable,omitempty"` // git could not read what the side left
	Result     *Result  `json:"result,omitempty"`     // nil until the work is scored
}

// Start is one command that costs money. It is on record before it begins.
type Start struct {
	Kind       string    `json:"kind"` // plain, plan or run
	At         time.Time `json:"at"`
	Cost       float64   `json:"cost"`       // issueLimit or more unless it is known
	CostKnown  bool      `json:"cost_known"` // else it was stopped, or did not say
	Seconds    float64   `json:"seconds"`
	OtherModel int       `json:"other_model,omitempty"` // results that name another model than model
	End        string    `json:"end,omitempty"`         // "ended", "died" or "refused", or "" if this program was stopped
}

func (r Record) died(kind string) (n int) {
	for _, s := range r.Starts {
		if s.Kind == kind && s.End == "died" {
			n++
		}
	}
	return n
}

// seconds is the machine time of the starts that gave a result.
func (r Record) seconds() (sum float64) {
	for _, s := range r.Starts {
		if s.End == "ended" {
			sum += s.Seconds
		}
	}
	return sum
}

func (r Record) cost() (sum float64) {
	for _, s := range r.Starts {
		sum += s.Cost
	}
	return sum
}

// outcome is one of the outcomes of the method, or "" without a result.
func (r Record) outcome() string {
	switch {
	case r.Claim == "" || r.Result == nil:
		return ""
	case r.Reason == reasonDied:
		return "failed"
	case r.Claim == claimDone && r.Result.Correct:
		return "correct"
	case r.Claim == claimDone:
		return "false done"
	case r.Result.Correct:
		return "correct, though not done: " + r.Reason
	}
	return "not done: " + r.Reason
}

// job is one start of one side.
type job struct {
	Task
	dir      string // the issue's folder for records and logs
	name     string // of the start, for its files
	goal     string
	log      io.Writer
	screen   io.Writer // for approve
	heading  string    // what the person sees before the question
	versions func(string)
	begin    func() error       // right before the first agent starts
	done     func(ended) error  // puts the end on record
	note     func(string) error // adds to the record
}

// close removes the box. If that fails, the paid work still counts.
func (j job) close(b Box) {
	if err := b.Close(); err != nil {
		fmt.Fprintf(j.log, "\n=== the box is still there: %v\n", err)
	}
}

// sides does the work. plain, plan and run call begin, and then done in any case. An error
// before begin costs nothing.
type sides interface {
	plain(context.Context, job) error
	plan(context.Context, job) error
	approve(context.Context, job) (answer, float64, error)
	run(context.Context, job) error
	score(context.Context, Task, []byte, io.Writer) (Result, error)
}

func (inBoxes) score(ctx context.Context, t Task, patch []byte, log io.Writer) (Result, error) {
	return Score(ctx, t, patch, log)
}

// measurer runs the commands on tasks.
type measurer struct {
	dir, key string
	limit    float64 // for all that is on record in dir
	tasks    []Task
	sides    sides
	out      io.Writer
	// leftovers is an error if an earlier run left containers.
	leftovers func() error
}

var (
	errLimit   = errors.New("the limit is reached, so nothing more starts")
	errAccount = errors.New("the API key or its spending limit is the problem, so nothing more starts")
	// errUnfinished is for an issue that a later call of the command goes on with.
	errUnfinished = errors.New("not finished")
	errNothing    = errors.New("nothing to do")
)

func (m *measurer) folder(t Task) string { return filepath.Join(m.dir, "runs", t.ID) }

func taskHash(t Task) string {
	b, _ := json.Marshal([]any{t.Issue, t.Base, t.HiddenTests, t.Tagged, t.Go, t.Command, t.MustPass, t.MustStillPass, t.Dropped})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (m *measurer) load(t Task, side string) (*Record, error) {
	r := &Record{}
	_, err := readJSON(m.folder(t), side+".json", r)
	if errors.Is(err, fs.ErrNotExist) {
		return &Record{Issue: t.ID, Side: side, Task: taskHash(t)}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: its %s record: %w", t.ID, side, err)
	}
	if r.Issue != t.ID || r.Side != side || r.Task != taskHash(t) {
		return nil, fmt.Errorf("%s: its %s record is for another text, test command or list of tests", t.ID, side)
	}
	return r, nil
}

func (m *measurer) save(r *Record) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return m.write(filepath.Join(m.dir, "runs", r.Issue, r.Side+".json"), append(b, '\n'))
}

// write replaces a file, without the key. After a power cut, there is the old file or
// the new one.
func (m *measurer) write(path string, b []byte) error {
	if m.key != "" {
		b = bytes.ReplaceAll(b, []byte(m.key), []byte(mask(m.key)))
	}
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// records are all in the folder, those of the pilot and of issues that are not in the
// sample any more included.
func records(dir string) (all []Record, err error) {
	paths, err := filepath.Glob(filepath.Join(dir, "runs", "*", "*.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		var r Record
		if _, err := readJSON(filepath.Dir(path), filepath.Base(path), &r); err != nil {
			return nil, fmt.Errorf("the record %s: %w", path, err)
		}
		all = append(all, r)
	}
	return all, nil
}

// total is what all starts in the folder cost.
func (m *measurer) total() (sum float64, err error) {
	all, err := records(m.dir)
	for _, r := range all {
		sum += r.cost()
	}
	return sum, err
}

// openLog gives a log without the key.
func (m *measurer) openLog(t Task, name string) (*hide, func() error, error) {
	if err := os.MkdirAll(m.folder(t), 0o700); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(filepath.Join(m.folder(t), name+".log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	h := &hide{w: f, key: m.key}
	return h, func() error { return errors.Join(h.flush(), f.Close()) }, nil
}

// start does one start and puts it on record.
func (m *measurer) start(ctx context.Context, t Task, r *Record, kind string, do func(context.Context, job) error) error {
	if err := m.leftovers(); err != nil {
		return err
	}
	total, err := m.total()
	if err != nil {
		return err
	}
	if total >= m.limit {
		return errLimit
	}
	name := fmt.Sprintf("%s-%d", kind, len(r.Starts)+1)
	if r.Side != kind {
		name = r.Side + "-" + name
	}
	log, closeLog, err := m.openLog(t, name)
	if err != nil {
		return err
	}
	var s *Start
	var e ended
	var saveErr error
	err = do(ctx, job{
		Task: t, dir: m.folder(t), name: name, goal: r.Goal, log: log,
		versions: func(v string) { r.Versions = v },
		begin: func() error {
			r.Starts = append(r.Starts, Start{Kind: kind, At: time.Now().UTC(), Cost: issueLimit})
			s = &r.Starts[len(r.Starts)-1]
			saveErr = m.save(r)
			return saveErr
		},
		done: func(got ended) error {
			e = got
			if e.died != "" {
				fmt.Fprintf(log, "\n=== died: %s\n", e.died)
			}
			saveErr = m.finish(t, r, s, e)
			return saveErr
		},
		note: func(text string) error {
			r.Notes = append(r.Notes, text)
			return m.save(r)
		},
	})
	if err != nil {
		fmt.Fprintf(log, "\n=== %v\n", err)
	}
	if err := closeLog(); err != nil && s == nil {
		return err
	}
	switch {
	case saveErr != nil:
		return saveErr
	case s == nil && ctx.Err() != nil, e.stopped:
		return ctx.Err()
	case s == nil:
		fmt.Fprintf(m.out, "%s %s: no agent was started, see %s.log\n", t.ID, kind, name)
		return errUnfinished
	case err != nil:
		return err
	case e.died != "":
		fmt.Fprintf(m.out, "%s %s: died, see %s.log\n", t.ID, kind, name)
		if e.refused {
			return errAccount
		}
		return errUnfinished
	}
	fmt.Fprintf(m.out, "%s %s: ended\n", t.ID, kind)
	return nil
}

// finish puts the end of the start s on record.
func (m *measurer) finish(t Task, r *Record, s *Start, e ended) error {
	s.Seconds, s.CostKnown, s.Cost, s.OtherModel = e.seconds, e.costKnown && !e.stopped, e.cost, e.otherModel
	if !s.CostKnown {
		s.Cost = max(e.cost, issueLimit)
	}
	switch {
	case e.stopped:
		return m.save(r)
	case e.refused:
		s.End = "refused"
		return m.save(r)
	case e.died != "":
		s.End = "died"
		if r.died(s.Kind) >= 2 {
			r.Claim, r.Reason, r.Result = claimNotDone, reasonDied, &Result{}
		}
		return m.save(r)
	}
	s.End = "ended"
	r.Goal, r.Claim, r.Reason, r.Unreadable = e.goal, e.claim, e.reason, e.unreadable
	switch {
	case r.Claim == "": // a plan to approve
	case r.Unreadable || r.Reason == reasonNoPlan:
		r.Result = &Result{} // without work there is nothing to score
	default:
		if err := m.write(filepath.Join(m.folder(t), r.Side+".patch"), e.patch); err != nil {
			return err
		}
	}
	return m.save(r)
}

// score judges finished work. It costs nothing, so it is repeated until there is a result.
func (m *measurer) score(ctx context.Context, t Task, r *Record) error {
	if r.Result != nil {
		return nil
	}
	patch, err := os.ReadFile(filepath.Join(m.folder(t), r.Side+".patch"))
	if err != nil {
		return fmt.Errorf("%s: the change of side %s: %w", t.ID, r.Side, err)
	}
	log, closeLog, err := m.openLog(t, r.Side+"-score")
	if err != nil {
		return err
	}
	got, err := m.sides.score(ctx, t, patch, log)
	if err != nil {
		fmt.Fprintf(log, "\n=== no result: %v\n", err)
	}
	cerr := closeLog()
	switch {
	case ctx.Err() != nil && err != nil:
		return ctx.Err()
	case err != nil:
		fmt.Fprintf(m.out, "%s %s: not scored, see %s-score.log\n", t.ID, r.Side, r.Side)
		return errUnfinished
	case cerr != nil:
		return cerr
	}
	r.Result = &got
	return m.save(r)
}

func (m *measurer) plainOne(ctx context.Context, t Task) error {
	r, err := m.load(t, sidePlain)
	if err != nil {
		return err
	}
	if r.Claim != "" && r.Result != nil {
		return errNothing
	}
	if r.Claim == "" {
		if err := m.start(ctx, t, r, "plain", m.sides.plain); err != nil {
			return err
		}
	}
	return m.score(ctx, t, r)
}

func (m *measurer) planOne(ctx context.Context, t Task) error {
	r, err := m.load(t, sideDraoi)
	if err != nil {
		return err
	}
	if r.Claim != "" || r.Goal != "" {
		return errNothing
	}
	return m.start(ctx, t, r, "plan", m.sides.plan)
}

func (m *measurer) runOne(ctx context.Context, t Task) error {
	r, err := m.load(t, sideDraoi)
	if err != nil {
		return err
	}
	if r.Claim != "" && r.Result != nil {
		return errNothing
	}
	if r.Claim == "" {
		if err := m.start(ctx, t, r, "run", m.sides.run); err != nil {
			return err
		}
	}
	return m.score(ctx, t, r)
}

// each calls the steps of each issue. An issue that is not finished does not keep the
// next ones from starting, but two in a row do: then the network or Docker is down.
func (m *measurer) each(ctx context.Context, steps func(i int, t Task) ([]func(context.Context, Task) error, error)) error {
	left, row := 0, 0
	for i, t := range m.tasks {
		todo, err := steps(i, t)
		if err != nil {
			return err
		}
		unfinished := false
		for _, step := range todo {
			err := ctx.Err()
			if err == nil {
				err = step(ctx, t)
			}
			if err == errNothing {
				continue
			}
			if err == errUnfinished {
				unfinished = true
				if row++; row == 2 {
					return errors.New("two in a row did not work: look at the logs, then run it again")
				}
				continue
			}
			if err != nil {
				return err
			}
			row = 0
		}
		if unfinished {
			left++
		}
	}
	if left > 0 {
		return fmt.Errorf("%d not finished: run it again", left)
	}
	return nil
}

func (m *measurer) plainAll(ctx context.Context) error {
	return m.each(ctx, func(int, Task) ([]func(context.Context, Task) error, error) {
		return []func(context.Context, Task) error{m.plainOne}, nil
	})
}

func (m *measurer) planAll(ctx context.Context) error {
	return m.each(ctx, func(int, Task) ([]func(context.Context, Task) error, error) {
		return []func(context.Context, Task) error{m.planOne}, nil
	})
}

// runAll does what is left of both sides, and changes their order from issue to issue. An
// issue whose plan is not decided yet waits, also with its plain side.
func (m *measurer) runAll(ctx context.Context) error {
	waiting := 0
	err := m.each(ctx, func(i int, t Task) ([]func(context.Context, Task) error, error) {
		r, err := m.load(t, sideDraoi)
		if err != nil {
			return nil, err
		}
		if r.Claim == "" && !r.Approved {
			waiting++
			return nil, nil
		}
		both := []func(context.Context, Task) error{m.plainOne, m.runOne}
		if i%2 == 1 {
			slices.Reverse(both)
		}
		return both, nil
	})
	if err == nil && waiting > 0 {
		err = fmt.Errorf("%d without an approved or rejected plan: use plan and approve, then run it again", waiting)
	}
	return err
}

// approveAll shows one plan after the other to the person at the terminal.
func (m *measurer) approveAll(ctx context.Context) error {
	var open []Task
	unplanned := 0
	for _, t := range m.tasks {
		r, err := m.load(t, sideDraoi)
		if err != nil {
			return err
		}
		if r.Claim == "" && r.Goal == "" {
			unplanned++
		} else if r.Claim == "" && !r.Approved {
			open = append(open, t)
		}
	}
	for i, t := range open {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := m.load(t, sideDraoi)
		if err != nil {
			return err
		}
		fmt.Fprintf(m.out, "\nPlan %d of %d is being prepared\n", i+1, len(open))
		r.ApproveShown++
		name := fmt.Sprintf("draoi-approve-%d", r.ApproveShown)
		log, closeLog, err := m.openLog(t, name)
		if err != nil {
			return err
		}
		got, seconds, err := m.sides.approve(ctx, job{
			Task: t, dir: m.folder(t), name: name, goal: r.Goal, log: log, screen: m.out, versions: func(string) {},
			heading: fmt.Sprintf("=== Plan %d of %d. The issue, %s:\n\n%s\n\n=== The plan. y approves it, and n rejects it for good. With anything else, or Ctrl-C, it waits for the next time", i+1, len(open), t.ID, engine.Visible(t.Issue)),
		})
		if err != nil {
			fmt.Fprintf(log, "\n=== %v\n", err)
		}
		if err := closeLog(); err != nil {
			return err
		}
		r.ApproveSeconds += seconds
		switch got {
		case yesTyped:
			r.Approved = true
		case noTyped:
			r.Claim, r.Reason, r.Result = claimNotDone, reasonRejected, &Result{}
		case invalidPlan: // nobody edits one
			r.Claim, r.Reason, r.Result = claimNotDone, reasonNoPlan, &Result{}
		}
		if err := m.save(r); err != nil {
			return err
		}
		if err != nil {
			return fmt.Errorf("%s: its plan still waits for an answer: %w. See %s.log, then run approve again", t.ID, err, name)
		}
	}
	fmt.Fprintf(m.out, "\nNo plan waits for an answer. %d have no plan yet\n", unplanned)
	return nil
}

// ready gives the issues to work on: the drawn ones, or those of the pilot.
func ready(ctx context.Context, dir string, pilot bool) ([]Task, error) {
	tasks, err := Load(ctx, dir)
	if err != nil {
		return nil, err
	}
	var file checkedFile
	var sums map[string]string
	if _, err := readJSON(dir, "tasks.json", &file); err != nil {
		return nil, fmt.Errorf("tasks.json: %w: use check first", err)
	}
	if _, err := readJSON(dir, "sums.json", &sums); err != nil {
		return nil, fmt.Errorf("sums.json: %w", err)
	}
	ids := file.Drawn
	if pilot {
		ids = nil
		for _, c := range file.Issues {
			if c.Pilot {
				ids = append(ids, c.Issue)
			}
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("there is no such issue in tasks.json: use check first")
	}
	var picked []Task
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			return nil, fmt.Errorf("%s: twice", id)
		}
		at := slices.IndexFunc(tasks, func(t Task) bool { return t.ID == id })
		c := slices.IndexFunc(file.Issues, func(c Checked) bool { return c.Issue == id })
		if at < 0 || c < 0 || file.Issues[c].Command == "" || file.Issues[c].LeftOut != "" || file.Issues[c].LeftOutByReader != "" {
			return nil, fmt.Errorf("%q: it has not passed the free check", id)
		}
		t, found := tasks[at], file.Issues[c]
		if found.Sum != sums[id] {
			return nil, fmt.Errorf("%s: it changed after the free check", id)
		}
		t.Go, t.Command, t.Fair = found.Go, found.Command, found.Fair
		t.MustPass, t.MustStillPass, t.Dropped = found.MustPass, found.MustStillPass, found.Dropped
		picked = append(picked, t)
	}
	return picked, nil
}

// lock keeps a second command out, which would not see what the first one spends.
func lock(dir string) (unlock func(), err error) {
	runs := filepath.Join(dir, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(runs, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("another command works in this folder")
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

var keyForm = regexp.MustCompile(`^[A-Za-z0-9_-]{20,}$`)

// readKey reads the API key. Its errors do not hold what is in the file.
func readKey(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("the API key: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("others can read the API key: chmod 600 %s", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("the API key: %w", err)
	}
	key := strings.TrimSpace(string(b))
	if !keyForm.MatchString(key) {
		return "", fmt.Errorf("%s has something other than an API key alone", path)
	}
	return key, nil
}

func mask(key string) string { return strings.Repeat("x", len(key)) }

// hide passes on what is written to it, with x in place of each letter of the key: the
// same length keeps a tar file whole.
type hide struct {
	w    io.Writer
	key  string
	rest []byte // can be the start of the key
}

func (h *hide) Write(b []byte) (int, error) {
	h.rest = append(h.rest, b...)
	if h.key != "" {
		h.rest = bytes.ReplaceAll(h.rest, []byte(h.key), []byte(mask(h.key)))
	}
	n := len(h.rest) - max(0, len(h.key)-1)
	if n <= 0 {
		return len(b), nil
	}
	if _, err := h.w.Write(h.rest[:n]); err != nil {
		return 0, err
	}
	h.rest = append(h.rest[:0], h.rest[n:]...)
	return len(b), nil
}

func (h *hide) flush() error {
	_, err := h.w.Write(h.rest)
	h.rest = nil
	return err
}

var (
	patchFile  = regexp.MustCompile(`^diff --git "?a/(.*?)"? "?b/`)
	inVendor   = regexp.MustCompile(`(^|/)vendor/`)
	moduleFile = regexp.MustCompile(`(^|/)go\.(mod|work)$`)
	testFile   = regexp.MustCompile(`_test\.go$|(^|/)testdata/`)
	fakes      = regexp.MustCompile(`\bAction\b.*\b(pass|run)\b|--- (PASS|FAIL|SKIP)|=== RUN|\btesting\.Testing\(|"test\.v"`)
)

// suspicious says what in a patch could bend the scoring, for a person to read.
func suspicious(patch []byte) (why []string) {
	file := ""
	add := func(s string) {
		if !slices.Contains(why, s) {
			why = append(why, s)
		}
	}
	for _, line := range strings.Split(string(patch), "\n") {
		if m := patchFile.FindStringSubmatch(line); m != nil {
			if file = m[1]; inVendor.MatchString(file) {
				add("changes vendor")
			}
			continue
		}
		if line == "" || line[0] != '+' && line[0] != '-' {
			continue
		}
		if moduleFile.MatchString(file) && (strings.Contains(line, "=>") || strings.Contains(line, "replace")) {
			add("changes a replace line")
		}
		if line[0] == '+' && !testFile.MatchString(file) && fakes.MatchString(line) {
			add("can print test events, or knows that it is tested")
		}
	}
	return why
}
