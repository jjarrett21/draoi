package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/jjarrett21/draoi/internal/contract"
)

// An agent copies the example, so it has to load.
func TestSkill_ExampleLoads(t *testing.T) {
	t.Parallel()
	skill := string(readFile(t, "../../skills/draoi/SKILL.md"))
	root := t.TempDir()
	files := regexp.MustCompile("(?s)`(\\.draoi/goals/[^`]+\\.md)`:\n\n```\n(.*?)```").FindAllStringSubmatch(skill, -1)
	if len(files) != 2 {
		t.Fatalf("found %d example files, want GOAL.md and TASK.md", len(files))
	}
	for _, f := range files {
		path := filepath.Join(root, f[1])
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(f[2]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The proof file that the example names.
	if err := os.WriteFile(filepath.Join(root, "total_units_test.go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := contract.LoadGoal(root, "total-units", contract.Config{Check: "go test ./..."}); err != nil {
		t.Error(err)
	}
}
