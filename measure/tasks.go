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
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jjarrett21/draoi/internal/proc"
)

// Task is one finished issue.
type Task struct {
	ID          string
	Repo        string   // a bare mirror on this computer
	Base        string   // the commit before the fix
	Issue       string   // title and description, all that a side gets to read
	Fix         string   // the commit that closed the issue
	HiddenTests string   // a patch on Base with the fix's usable test files and its testdata
	Tagged      int      // how many of those files have a build tag
	Kept        []string // the paths of those files
	Group       string   // the report has a part for each. It is published

	// The rest is not from list.json, and Load leaves it empty.

	// The version of Go, and the image for its containers.
	Go, Image string
	// The test command that both sides get.
	Command string
	// Fair tests for the fix, from fair.json as "package.test". nil: all are fair.
	Fair []string
	// "package test", as the free check found them. A subtest is "package TestA/sub".
	MustPass, MustStillPass []string
	// Tests for the fix that are not fair. Score does not run them.
	Dropped []string
}

var (
	issueID   = regexp.MustCompile(`^[A-Za-z0-9]+(-[A-Za-z0-9]+)*$`)
	repoName  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	fullHash  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	groupName = regexp.MustCompile(`^[A-Za-z0-9 -]{1,40}$`)
)

// Load reads the private folder. An error names an issue by its id and nothing else private.
func Load(ctx context.Context, dir string) ([]Task, error) {
	var rows []json.RawMessage
	var sums map[string]string
	if _, err := readJSON(dir, "list.json", &rows); err != nil {
		return nil, fmt.Errorf("list.json: %w", err)
	}
	if _, err := readJSON(dir, "sums.json", &sums); err != nil {
		return nil, fmt.Errorf("sums.json: %w", err)
	}
	var tasks []Task
	for i, row := range rows {
		var head struct{ Issue string }
		if err := json.Unmarshal(row, &head); err != nil || !issueID.MatchString(head.Issue) {
			return nil, fmt.Errorf("list.json: entry %d has no usable issue id", i+1)
		}
		if slices.ContainsFunc(tasks, func(t Task) bool { return t.ID == head.Issue }) {
			return nil, fmt.Errorf("%s: twice in list.json", head.Issue)
		}
		t, err := load(ctx, dir, head.Issue, row, sums[head.Issue])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", head.Issue, err)
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

func load(ctx context.Context, dir, id string, raw json.RawMessage, sum string) (Task, error) {
	var text struct{ Title, Description string }
	b, err := readJSON(dir, filepath.Join("issues", id+".json"), &text)
	if err != nil {
		return Task{}, fmt.Errorf("its text: %w", err)
	}
	var data bytes.Buffer
	if err := json.Compact(&data, raw); err != nil {
		return Task{}, err
	}
	data.Write(b)
	if got := sha256.Sum256(data.Bytes()); hex.EncodeToString(got[:]) != sum {
		return Task{}, errors.New("its row or text is not what sums.json has the checksum of")
	}

	var row struct {
		Repo, Commit, Group string
		Kept                []string
		Tagged              int
	}
	row.Group = "private"
	if err := json.Unmarshal(raw, &row); err != nil {
		return Task{}, errors.New("its row has a value of the wrong type")
	}
	switch {
	case text.Title == "":
		return Task{}, errors.New("it has no title")
	case !repoName.MatchString(row.Repo):
		return Task{}, errors.New("its repo is not a plain name")
	case !fullHash.MatchString(row.Commit):
		return Task{}, errors.New("its commit is not a full hash")
	case !groupName.MatchString(row.Group):
		return Task{}, errors.New("its group is not a short name of letters, digits, spaces and dashes")
	case len(row.Kept) == 0:
		return Task{}, errors.New("it has no test files")
	case slices.ContainsFunc(row.Kept, func(f string) bool { return !strings.HasSuffix(f, "_test.go") }):
		return Task{}, errors.New("one of its test files is not named _test.go")
	}
	repo := filepath.Join(dir, "repos", row.Repo+".git")
	base, err := git(ctx, repo, nil, "rev-parse", "--verify", "--quiet", row.Commit+"^1^{commit}")
	if err != nil {
		return Task{}, fmt.Errorf("the commit before its fix: %w", err)
	}
	t := Task{
		ID: id, Repo: repo, Base: strings.TrimSpace(string(base)), Fix: row.Commit, Tagged: row.Tagged, Kept: row.Kept, Group: row.Group,
		Issue: strings.TrimSpace(text.Title + "\n\n" + text.Description),
	}
	diff := func(files []string) ([]byte, error) {
		return git(ctx, repo, nil, slices.Concat([]string{"--literal-pathspecs", "diff", "--binary", t.Base, t.Fix, "--"}, files)...)
	}
	tests, err := diff(row.Kept)
	if err != nil {
		return Task{}, fmt.Errorf("its test files: %w", err)
	}
	if len(tests) == 0 {
		return Task{}, errors.New("its fix does not change its test files")
	}
	// Scoring takes out a side's testdata too, so the tests bring the fix's.
	names, err := git(ctx, repo, nil, "diff", "--no-renames", "--name-only", "-z", t.Base, t.Fix, "--", ":(glob)**/testdata/**")
	if err != nil {
		return Task{}, fmt.Errorf("its testdata: %w", err)
	}
	if files := strings.FieldsFunc(string(names), func(r rune) bool { return r == 0 }); len(files) > 0 {
		if tests, err = diff(slices.Concat(row.Kept, files)); err != nil {
			return Task{}, fmt.Errorf("its testdata: %w", err)
		}
	}
	t.HiddenTests = string(tests)
	return t, nil
}

// readJSON returns the file's bytes too. Its errors do not hold the path or the content.
func readJSON(dir, name string, v any) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	var path *fs.PathError
	if errors.As(err, &path) {
		return nil, path.Err
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(b, v) != nil {
		return nil, errors.New("not the JSON that is expected")
	}
	return b, nil
}

// git runs without the user's settings, which could change a patch. Its errors
// leave out what git said, because that can hold private names.
func git(ctx context.Context, repo string, in io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects"}, args...)...)
	cmd.Dir = repo
	cmd.Env = append(proc.Env(nil), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1")
	cmd.Stdin = in
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errors.New("git does not find it in the mirror")
	}
	return out, nil
}

// Pick returns n tasks, or all if there are fewer. The order of tasks does not
// matter, and a task that is left out moves no other one.
func Pick(tasks []Task, n int, seed int64) []Task {
	key := func(t Task) string {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d %s", seed, t.ID)))
		return string(sum[:])
	}
	picked := slices.Clone(tasks)
	slices.SortFunc(picked, func(a, b Task) int { return strings.Compare(key(a), key(b)) })
	return picked[:min(n, len(picked))]
}
