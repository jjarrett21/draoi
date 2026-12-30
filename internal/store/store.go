// Package store keeps what Draoi knows about one goal: task state, approval, evidence and the run lock.
package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jjarrett21/draoi/internal/safefile"
)

type Status string

const (
	Pending   Status = "pending"
	Running   Status = "running"
	Verifying Status = "verifying"
	Accepted  Status = "accepted"
	Blocked   Status = "blocked"
)

type TaskState struct {
	Status       Status  `json:"status"`
	Reason       string  `json:"reason"`  // why blocked, or the last failure
	Attempt      int     `json:"attempt"` // the last attempt, or the one that a waiver brought back
	Counted      int     `json:"counted"` // failed attempts since approval, or since Takeover was set
	PID          int     `json:"pid"`     // process Draoi is waiting on
	PIDStart     string  `json:"pid_start"`
	ElapsedSec   float64 `json:"elapsed_sec"` // since approval
	CostUSD      float64 `json:"cost_usd"`    // since approval
	CostKnown    bool    `json:"cost_known"`
	LastTree     string  `json:"last_tree"`
	LastFailure  string  `json:"last_failure"`
	RestartClean bool    `json:"restart_clean"`
	LastCounted  int     `json:"last_counted"` // attempt the next one starts from; 0 = the goal branch
	// Hash of the last failure's whole reason and check log; "" matches none.
	LastFailureHash string `json:"last_failure_hash"`
	// git's settings fingerprint while a run may have left processes; else "".
	Settings string `json:"settings"`
	Baseline bool   `json:"baseline"` // the process waited on is the baseline's, not an attempt's
	Unpriced bool   `json:"unpriced"` // an agent finished since approval without reporting a cost
	// An agent that started since approval ended, or was left, without reporting a
	// cost.
	Uncosted bool `json:"uncosted"`
	// A process of an earlier run that could not be stopped.
	LeftPID      int    `json:"left_pid"`
	LeftPIDStart string `json:"left_pid_start"`
	// The builder got stuck: the takeover agent has the task until an approval.
	Takeover bool `json:"takeover"`
	// The last failed attempt's blocking findings, one "kind\x00file" a line.
	LastFindings string `json:"last_findings"`
	// The ids of the waived findings that this state takes into account.
	Waived string `json:"waived"`
	// The last attempt number used, if a waiver made Attempt an earlier one again.
	Used int `json:"used"`
	// A limit ended a run after Attempt passed its check, or an approval kept it, and no
	// run has failed on it since: the next approval can keep the work.
	OverLimit bool `json:"over_limit"`
	// The commit that an approval made of earlier finished work, which is to be judged.
	Kept string `json:"kept"`
	// Its number, and who made it. These two stay until the next approval.
	KeptAs int    `json:"kept_as"`
	KeptBy string `json:"kept_by"`
	MadeBy string `json:"made_by"` // the agent of the last attempt that was started
	// In a goal with several tasks, the commit that the work of this one builds on.
	Base string `json:"base,omitempty"`
}

// LastNumber is the last attempt number used, which no later attempt may have.
func (st TaskState) LastNumber() int { return max(st.Attempt, st.Used) }

type Approval struct {
	Hash       string    `json:"hash"`
	Setup      string    `json:"setup"` // the agents' hash; "" in one saved before there was any
	BaseCommit string    `json:"base_commit"`
	At         time.Time `json:"at"`
}

type Evidence struct {
	Command      string    `json:"command"`
	Commit       string    `json:"commit"`
	ContractHash string    `json:"contract_hash"`
	Kind         string    `json:"kind"` // "baseline", "task", "goal" or "finding"; "joined", of another task, is never saved
	ExitCode     int       `json:"exit_code"`
	TimedOut     bool      `json:"timed_out"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
}

// Proves reports whether e shows the check passing on this commit under this contract.
func (e Evidence) Proves(commit, hash string) bool {
	return commit != "" && hash != "" && e.Commit == commit && e.ContractHash == hash && e.ExitCode == 0 && !e.TimedOut
}

var ErrNotApproved = errors.New("goal is not approved")

// tmpPrefix names writeAtomic's temp files, which a kill mid-save leaves behind.
const tmpPrefix = ".draoi-tmp-"

// gitignore lists what Draoi generates, relative to .draoi/, so the user's git status stays clean.
const gitignore = tmpPrefix + `*
/goals/*/approval.json
/goals/*/evidence.json
/goals/*/joined.json
/goals/*/lock
/goals/*/REPORT.md
/goals/*/goal.log
/goals/*/tasks/*/state.json
/goals/*/tasks/*/baseline.log
/goals/*/tasks/*/review.json
/goals/*/tasks/*/misses.json
/goals/*/tasks/*/attempts/*/prompt.md
/goals/*/tasks/*/attempts/*/agent.log
/goals/*/tasks/*/attempts/*/evidence.json
/goals/*/tasks/*/attempts/*/check.log
/goals/*/tasks/*/attempts/*/review.md
/goals/*/tasks/*/attempts/*/review.log
/goals/*/tasks/*/attempts/*/goal.log
/goals/*/tasks/*/attempts/*/finding-*.log
/goals/*/tasks/*/attempts/*/artifacts
`

// Store is the files of one goal. goalID and task names must already be validated by contract.Load.
type Store struct {
	root, goal, dir string
	repo, records   string // the common git folder, and where its records are kept
	noState         error  // why there is no place for records
}

// Open returns the store of a goal in the checkout root of the repo whose common
// git folder is commonDir. It creates nothing, and only what needs the state
// folder fails without one.
func Open(root, commonDir, goalID string) (*Store, error) {
	repo, err := filepath.EvalSymlinks(commonDir)
	if err != nil {
		return nil, err
	}
	state, noState := StateDir()
	sum := sha256.Sum256([]byte(repo))
	s := &Store{root: root, repo: repo, records: filepath.Join(state, hex.EncodeToString(sum[:8])), noState: noState}
	return s.Goal(goalID), nil
}

// Goal returns the store of another goal in the same checkout.
func (s *Store) Goal(goalID string) *Store {
	other := *s
	other.goal, other.dir = goalID, filepath.Join(s.root, ".draoi", "goals", goalID)
	return &other
}

// Lock takes the goal's run locks, one in this checkout and one for the whole
// repo, failing at once if another process holds either.
func (s *Store) Lock() (unlock func(), err error) {
	if err := s.ignore(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	here, err := s.flock(filepath.Join(s.dir, "lock"), 0o644)
	if err != nil {
		return nil, err
	}
	var everywhere func()
	if err = s.makeRecords(); err == nil {
		everywhere, err = s.flock(filepath.Join(s.records, s.goal+".lock"), 0o600)
		var access *fs.PathError
		if errors.As(err, &access) {
			err = unusable(err)
		}
	}
	if err != nil {
		here()
		return nil, err
	}
	return func() {
		everywhere()
		here()
	}, nil
}

// flock takes the goal's lock at path.
func (s *Store) flock(path string, perm fs.FileMode) (unlock func(), err error) {
	unlock, err = flock(path, 0, perm)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		err = fmt.Errorf("goal %s is already running here or in another worktree of this repo", s.goal)
	}
	return unlock, err
}

// flock takes the lock at path, opened with flag too, or fails at once, with EWOULDBLOCK if
// it is taken. The OS frees it when this process dies. The file is never deleted: that would
// allow two holders.
func flock(path string, flag int, perm fs.FileMode) (unlock func(), err error) {
	// os.OpenFile sets close-on-exec, so an agent cannot keep the lock after Draoi dies.
	f, err := safefile.Open(path, os.O_CREATE|os.O_RDWR|flag, perm)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	// Unlocked by hand: a child being started holds a copy of f until it execs,
	// and closing alone would leave the lock held until then.
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func (s *Store) taskDir(task string) string { return filepath.Join(s.dir, "tasks", task) }

func (s *Store) attempt(task string, n int) string {
	return filepath.Join(s.taskDir(task), "attempts", strconv.Itoa(n))
}

// AttemptDir returns the directory for attempt n, creating it.
func (s *Store) AttemptDir(task string, n int) string {
	dir := s.attempt(task, n)
	_ = os.MkdirAll(dir, 0o755) // a failure shows when a file is written into it
	return dir
}

func (s *Store) ReportPath() string { return filepath.Join(s.dir, "REPORT.md") }

func (s *Store) BaselineLog(task string) string {
	return filepath.Join(s.taskDir(task), "baseline.log")
}

// LastCheckLog returns the path for the log of a task's check when attempt n of the last
// checks runs it, or with n 0 when a run looks whether joined work still passes. It creates
// the folder. No task has a dot in its name, and the lines of gitignore cover the path.
func (s *Store) LastCheckLog(task string, n int) string {
	dir := filepath.Join(s.taskDir(Final), "attempts", fmt.Sprintf("%d.%s", n, task))
	_ = os.MkdirAll(dir, 0o755) // a failure shows when the log is made
	return filepath.Join(dir, "check.log")
}

func (s *Store) stateFile(task string) string { return filepath.Join(s.taskDir(task), "state.json") }

func (s *Store) approvalFile() string { return filepath.Join(s.dir, "approval.json") }

func (s *Store) evidenceFile(task string, n int) string {
	return filepath.Join(s.attempt(task, n), "evidence.json")
}

func (s *Store) goalEvidenceFile() string { return filepath.Join(s.dir, "evidence.json") }

// LoadTask returns a pending state for a task that has none saved.
func (s *Store) LoadTask(task string) (TaskState, error) {
	path := s.stateFile(task)
	// The first three were kept here before there was a Record, and an older
	// version saved none of the others.
	st, err := load[TaskState](path, "tip", "head", "head_branch", "takeover", "last_findings", "waived", "used", "over_limit", "kept", "kept_as", "kept_by", "made_by", "base")
	if errors.Is(err, fs.ErrNotExist) {
		return TaskState{Status: Pending}, nil
	}
	if err != nil {
		return TaskState{}, err
	}
	if err := errors.Join(checkStatus(path, st.Status), checkNumbers(path, st)); err != nil {
		return TaskState{}, err
	}
	if !savedHash.MatchString(st.Base) {
		st.Base = "" // a run can do without
	}
	return st, plain(path, savedHash, st.Kept)
}

func (s *Store) SaveTask(task string, st TaskState) error {
	path := s.stateFile(task)
	if err := errors.Join(checkStatus(path, st.Status), checkNumbers(path, st)); err != nil {
		return err
	}
	return s.save(path, st)
}

// maxAttempt is more than any goal needs, and far from where counting on overflows.
const maxAttempt = 1_000_000

func checkNumbers(path string, st TaskState) error {
	if st.Used < 0 || st.Used > maxAttempt {
		return fmt.Errorf("%s: used %d is not possible: delete this file and approve the goal again, which starts it over", path, st.Used)
	}
	if st.Attempt < 0 || st.Attempt > maxAttempt || st.LastCounted < 0 || st.LastCounted > st.Attempt {
		return fmt.Errorf("%s: attempt %d with last_counted %d is not possible: delete this file and approve the goal again, which starts it over", path, st.Attempt, st.LastCounted)
	}
	return nil
}

func checkStatus(path string, st Status) error {
	switch st {
	case Pending, Running, Verifying, Accepted, Blocked:
		return nil
	}
	return fmt.Errorf("%s: unknown status %q", path, st)
}

// evidenceFiles lists where evidence of the task's attempts is or could be, and odd what has
// the number of an attempt but is no folder.
func (s *Store) evidenceFiles(task string) (paths, odd []string, err error) {
	dir := filepath.Join(s.taskDir(task), "attempts")
	entries, err := safefile.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if n, err := strconv.Atoi(e.Name()); err != nil || strconv.Itoa(n) != e.Name() {
			continue // the last checks keep a log in others
		}
		if e.IsDir() {
			paths = append(paths, filepath.Join(path, "evidence.json"))
		} else {
			odd = append(odd, path)
		}
	}
	return paths, odd, err
}

// real fails if anything on the way to path, below the checkout, is no folder but a link, say,
// which can lead to what is not this goal's.
func (s *Store) real(path string) error {
	for dir := filepath.Dir(path); len(dir) > len(s.root); dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR): // see what it is in
		case err != nil:
			return err
		case !info.IsDir():
			return notFolder(dir)
		}
	}
	return nil
}

func notFolder(path string) error {
	return fmt.Errorf("%s is not a folder: look at it, then delete it", path)
}

// KeepTasks returns a function that puts back, byte for byte as it is now, what is saved about
// tasks and the goal as a whole, and removes what was not there. That is also what only a goal
// with several tasks has, as a goal with one can get more. It never writes or removes anything
// through a link, which is an error.
func (s *Store) KeepTasks(tasks ...string) func() error {
	var back []func() error
	paths := []string{s.joinedFile(), s.goalEvidenceFile()}
	for _, task := range append([]string{Final}, tasks...) {
		evidence, odd, err := s.evidenceFiles(task)
		paths = append(append(paths, s.stateFile(task), s.reviewsFile(task), filepath.Join(s.taskDir(task), "misses.json")), evidence...)
		back = append(back, func() error {
			now, nowOdd, nowErr := s.evidenceFiles(task)
			for _, path := range now {
				if slices.Contains(evidence, path) {
					continue
				}
				e := s.real(path)
				if e == nil {
					e = os.RemoveAll(path)
				}
				nowErr = errors.Join(nowErr, e)
			}
			for _, path := range nowOdd {
				if !slices.Contains(odd, path) {
					nowErr = errors.Join(nowErr, notFolder(path))
				}
			}
			return errors.Join(err, nowErr)
		})
	}
	for _, path := range paths {
		was, err := safefile.ReadFile(path, syscall.O_NOFOLLOW)
		back = append(back, func() error {
			if err := s.real(path); err != nil {
				return err
			}
			now, nowErr := safefile.ReadFile(path, syscall.O_NOFOLLOW)
			switch {
			case errors.Is(err, fs.ErrNotExist) && errors.Is(nowErr, fs.ErrNotExist):
				return nil
			case errors.Is(err, fs.ErrNotExist):
				return os.RemoveAll(path)
			case err != nil:
				return err
			case nowErr == nil && bytes.Equal(was, now):
				return nil
			}
			return writeAtomic(path, was, 0o644)
		})
	}
	return func() error {
		var err error
		for _, b := range back {
			err = errors.Join(err, b())
		}
		return err
	}
}

func (s *Store) LoadApproval() (Approval, error) {
	a, err := load[Approval](s.approvalFile(), "setup")
	if errors.Is(err, fs.ErrNotExist) {
		return Approval{}, ErrNotApproved
	}
	return a, errors.Join(err, plain(s.approvalFile(), savedHash, a.BaseCommit))
}

var (
	savedHash = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})?$`)
	savedName = regexp.MustCompile(`^([a-z0-9-]*|the person who approved)$`) // an agent of the config
	savedRef  = regexp.MustCompile(`^\S*$`)                                  // as in every ref of git
)

// plain refuses a file in which a field that Draoi saves as a hash, an id or a name
// holds anything else. An agent can write the file, and Draoi prints such a field in its
// own words, where free text would read as Draoi's advice. Nothing of it is repeated.
func plain(path string, form *regexp.Regexp, fields ...string) error {
	for _, field := range fields {
		if !form.MatchString(field) {
			return fmt.Errorf("%s: it holds text where Draoi saves a hash, an id or a name: delete this file and approve the goal again, which starts it over", path)
		}
	}
	return nil
}

func (s *Store) SaveApproval(a Approval) error {
	a.At = a.At.UTC()
	return s.save(s.approvalFile(), a)
}

// maxApproval is far more than an approval needs.
const maxApproval = 64 << 10

// Seen is the approval file at one moment. The zero value is no file.
type Seen struct {
	there bool
	data  string
	Err   error // it cannot be read, or is refused
}

// Same reports whether a and b are both no file, or both hold the same bytes.
// One that cannot be read is not the same as anything.
func (a Seen) Same(b Seen) bool {
	return a.Err == nil && b.Err == nil && a.there == b.there && a.data == b.data
}

// SeeApproval never waits.
func (s *Store) SeeApproval() Seen {
	b, err := s.approvalBytes()
	if errors.Is(err, fs.ErrNotExist) {
		return Seen{}
	}
	return Seen{there: err == nil, data: string(b), Err: err}
}

// PutBackApproval saves the bytes of seen again, if it is a file that was read.
func (s *Store) PutBackApproval(seen Seen) error {
	if !seen.there {
		return nil
	}
	return writeAtomic(s.approvalFile(), []byte(seen.data), 0o644)
}

// approvalBytes returns the saved approval as it is on disk. It never follows a
// link there, never waits on a pipe, and refuses a file too large to be one.
func (s *Store) approvalBytes() ([]byte, error) {
	f, err := safefile.Open(s.approvalFile(), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxApproval {
		return nil, fmt.Errorf("%s is too large", f.Name())
	}
	// Draoi has yet to write to what the person sent its output to.
	for _, out := range []*os.File{os.Stdout, os.Stderr} {
		if o, err := out.Stat(); err == nil && os.SameFile(info, o) {
			return nil, fmt.Errorf("%s is Draoi's own output", f.Name())
		}
	}
	// A second name can be one that Draoi removes, which leaves this one.
	if info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, fmt.Errorf("%s has another hard link", f.Name())
	}
	return io.ReadAll(f)
}

// RemoveApproval leaves the goal unapproved.
func (s *Store) RemoveApproval() error {
	d, err := safefile.OpenDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	if err := os.Remove(s.approvalFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return d.Sync() // without this a power cut can bring the approval back
}

// VoidApproval is RemoveApproval where an agent may have taken away the
// permissions of the folders. One that is a link is left as it is.
func (s *Store) VoidApproval() error {
	goals := filepath.Dir(s.dir)
	for _, dir := range []string{filepath.Dir(goals), goals, s.dir} {
		if info, err := os.Lstat(dir); err == nil && info.IsDir() {
			os.Chmod(dir, info.Mode().Perm()|0o700) // a failure shows in RemoveApproval
		}
	}
	return s.RemoveApproval()
}

func (s *Store) LoadEvidence(task string, n int) (Evidence, error) {
	return loadEvidence(s.evidenceFile(task, n))
}

func loadEvidence(path string) (Evidence, error) {
	e, err := load[Evidence](path)
	if err == nil {
		err = plain(path, savedHash, e.Commit)
	}
	if err != nil {
		e = Evidence{}
	}
	return e, err
}

func (s *Store) SaveEvidence(task string, n int, e Evidence) error {
	return s.saveEvidence(s.evidenceFile(task, n), e)
}

func (s *Store) LoadGoalEvidence() (Evidence, error) { return loadEvidence(s.goalEvidenceFile()) }

func (s *Store) SaveGoalEvidence(e Evidence) error {
	return s.saveEvidence(s.goalEvidenceFile(), e)
}

func (s *Store) saveEvidence(path string, e Evidence) error {
	e.Start, e.End = e.Start.UTC(), e.End.UTC()
	return s.save(path, e)
}

// load reads a JSON file that holds exactly the keys of T, besides any of loose,
// which may be missing, or there although T has no such key.
func load[T any](path string, loose ...string) (T, error) {
	var v, zero T
	b, err := safefile.ReadFile(path, 0)
	if err != nil {
		return zero, err
	}
	var got, want map[string]json.RawMessage
	err = json.Unmarshal(b, &got) // rejects trailing data and anything but an object
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err == nil {
		var full []byte
		if full, err = json.Marshal(v); err == nil {
			err = json.Unmarshal(full, &want)
		}
	}
	for _, key := range loose {
		delete(got, key)
		delete(want, key)
	}
	// encoding/json matches keys loosely and zeroes absent ones: a missing exit_code would read as a pass.
	if err == nil && !maps.EqualFunc(got, want, func(json.RawMessage, json.RawMessage) bool { return true }) {
		err = errors.New("unknown or missing keys")
	}
	for key, raw := range got {
		if err == nil && string(raw) == "null" { // it would zero the field, and a zero exit_code is a pass
			err = fmt.Errorf("%q is null", key)
		}
	}
	if err != nil {
		return zero, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}

// ignore creates .draoi/.gitignore. It reads nothing: it runs after agents and checks have.
func (s *Store) ignore() error {
	path := filepath.Join(s.root, ".draoi", ".gitignore")
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeAtomic(path, []byte(gitignore), 0o644)
}

// maxIgnore is far more than a .gitignore needs.
const maxIgnore = 1 << 20

// UpdateIgnore adds the lines that .draoi/.gitignore lacks: one written by an
// older version would let newer files into a commit. It reads the file, so call
// it only before anything has run.
func (s *Store) UpdateIgnore() error {
	path := filepath.Join(s.root, ".draoi", ".gitignore")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s.ignore()
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxIgnore {
		return err
	}
	old, err := safefile.ReadFile(path, syscall.O_NOFOLLOW)
	if err != nil {
		return err
	}
	has := map[string]bool{}
	for _, line := range strings.Split(string(old), "\n") {
		has[strings.TrimSuffix(line, "\r")] = true
	}
	eol := "\n"
	if bytes.Contains(old, []byte("\r\n")) {
		eol = "\r\n"
	}
	var missing []byte
	for _, line := range strings.Split(strings.TrimSuffix(gitignore, "\n"), "\n") {
		if !has[line] {
			missing = append(missing, line+eol...)
		}
	}
	if missing == nil {
		return nil
	}
	if len(old) > 0 && old[len(old)-1] != '\n' {
		old = append(old, eol...)
	}
	return writeAtomic(path, append(old, missing...), info.Mode().Perm())
}

func (s *Store) save(path string, v any) error {
	b, err := encode(path, v)
	if err != nil {
		return err
	}
	if err := s.ignore(); err != nil {
		return err
	}
	return writeAtomic(path, b, 0o644)
}

// encode is the content of the file path that holds v.
func encode(path string, v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // keep && and > in commands readable
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return b.Bytes(), nil
}

// writeAtomic replaces path so that a kill or a failed write leaves the old file or the new one.
func writeAtomic(path string, b []byte, perm fs.FileMode) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	d, err := safefile.OpenDir(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	f, err := os.CreateTemp(dir, tmpPrefix+"*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return d.Sync() // without this the rename can be lost in a power cut
}
