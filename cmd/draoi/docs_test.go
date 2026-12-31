package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	mdLink    = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	notInSlug = regexp.MustCompile(`[^\p{L}\p{N}_ -]`)
)

// prose is the text of a page without its blocks of code.
func prose(page string) string {
	var out strings.Builder
	for i, part := range strings.Split("\n"+page, "\n```") {
		if i%2 == 0 {
			out.WriteString(part)
		}
	}
	return out.String()
}

// anchors are the names that GitHub gives to the headings of a page.
func anchors(page string) map[string]bool {
	names := map[string]bool{}
	for _, line := range strings.Split(prose(page), "\n") {
		hashes, title, ok := strings.Cut(line, " ")
		if !ok || hashes == "" || strings.Trim(hashes, "#") != "" {
			continue
		}
		slug := strings.ReplaceAll(notInSlug.ReplaceAllString(strings.ToLower(title), ""), " ", "-")
		name := slug
		for n := 1; names[name]; n++ {
			name = fmt.Sprintf("%s-%d", slug, n)
		}
		names[name] = true
	}
	return names
}

func TestDocs(t *testing.T) {
	t.Parallel()
	readme := string(readFile(t, "../../README.md"))
	if n := strings.Count(readme, "\n"); n > 200 {
		t.Errorf("README.md has %d lines, want at most 200", n)
	}

	// The owner's own text. It changes only if he changes it.
	_, why, _ := strings.Cut(readme, "\n## Why these choices\n")
	why, _, _ = strings.Cut(why, "\n## ")
	const want = "0621a5900a183a3ea70e8dfe94c9c6f49c0f4a32ab86ba02b07086ecb3d70c5e"
	if got := fmt.Sprintf("%x", sha256.Sum256([]byte("## Why these choices\n"+why+"\n"))); got != want {
		t.Errorf(`"Why these choices" has changed: its SHA-256 is %s`, got)
	}

	pages, err := filepath.Glob("../../docs/*.md")
	if err != nil || len(pages) == 0 {
		t.Errorf("no pages in docs: %v", err)
	}
	links := 0
	for _, page := range append(pages, "../../README.md") {
		for _, link := range mdLink.FindAllStringSubmatch(prose(string(readFile(t, page))), -1) {
			if strings.HasPrefix(link[1], "https://") {
				continue
			}
			links++
			path, anchor, hasAnchor := strings.Cut(link[1], "#")
			target := page
			if path != "" {
				target = filepath.Join(filepath.Dir(page), path)
			}
			if _, err := os.Stat(target); err != nil {
				t.Errorf("%s: %s leads nowhere", page, link[1])
			} else if hasAnchor && !anchors(string(readFile(t, target)))[anchor] {
				t.Errorf("%s: %s leads to no heading", page, link[1])
			}
		}
	}
	if links == 0 {
		t.Error("found no links")
	}
}

func TestDocs_FailuresAreTested(t *testing.T) {
	t.Parallel()
	var code strings.Builder
	for _, folder := range []string{"engine", "contract"} {
		files, err := filepath.Glob("../../internal/" + folder + "/*_test.go")
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			code.Write(readFile(t, file))
		}
	}
	names := regexp.MustCompile("`(Test\\w+)`").FindAllStringSubmatch(string(readFile(t, "../../docs/failures.md")), -1)
	if len(names) == 0 {
		t.Error("docs/failures.md names no test")
	}
	for _, name := range names {
		if !strings.Contains(code.String(), "\nfunc "+name[1]+"(t *testing.T) {") {
			t.Errorf("docs/failures.md names %s, which does not exist", name[1])
		}
	}
}
