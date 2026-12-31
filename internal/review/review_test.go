package review

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/store"
)

// finding is one valid finding with key set to value, or left out if value is nil.
func finding(key string, value any) map[string]any {
	f := map[string]any{"severity": "blocking", "kind": "wrong-result", "file": "add.sh", "situation": "2+2 is 5", "script": "false"}
	if value == nil {
		delete(f, key)
	} else {
		f[key] = value
	}
	return f
}

func doc(findings ...map[string]any) string {
	b, err := json.Marshal(map[string]any{"findings": append([]map[string]any{}, findings...)})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func written(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, File), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRead_Valid(t *testing.T) {
	note := finding("severity", "note")
	delete(note, "script")
	note["situation"], note["file"] = "<b>\x1b[2J</b>", "not/there.go"
	got, err := Read(written(t, doc(finding("", nil), note)+"\n"), 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.Finding{
		{ID: "3-1", Severity: "blocking", Kind: "wrong-result", File: "add.sh", Situation: "2+2 is 5", Script: "false"},
		{ID: "3-2", Severity: "note", Kind: "wrong-result", File: "not/there.go", Situation: "<b>\x1b[2J</b>"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if !got[0].Blocking() || got[1].Blocking() {
		t.Errorf("Blocking = %v, %v", got[0].Blocking(), got[1].Blocking())
	}

	if got, err := Read(written(t, `{"findings": []}`), 1, 0); err != nil || len(got) != 0 {
		t.Errorf("empty list: %+v, %v", got, err)
	}
	// Listed here, so that a kind dropped from Kinds fails.
	for _, kind := range []string{"wrong-result", "crash", "data-loss", "security", "missing-requirement", "broken-caller", "test-gap", "standards"} {
		if _, err := Read(written(t, doc(finding("kind", kind))), 1, 0); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

// An attempt reviewed again must not use an id twice.
func TestRead_IDsGoOnFromUsed(t *testing.T) {
	got, err := Read(written(t, doc(finding("", nil), finding("", nil))), 3, 2)
	if err != nil || len(got) != 2 || got[0].ID != "3-3" || got[1].ID != "3-4" {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestRead_AtTheLimits(t *testing.T) {
	full := make([]map[string]any, MaxFindings)
	for i := range full {
		full[i] = finding("", nil)
	}
	body := doc(full...)
	for name, body := range map[string]string{
		"findings":  body,
		"file":      body + strings.Repeat(" ", maxFile-len(body)),
		"situation": doc(finding("situation", strings.Repeat("a", MaxSituation))),
		"script":    doc(finding("script", strings.Repeat("a", MaxScript))),
	} {
		if _, err := Read(written(t, body), 1, 0); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRead_Refused(t *testing.T) {
	many := make([]map[string]any, MaxFindings+1)
	for i := range many {
		many[i] = finding("", nil)
	}
	note := finding("severity", "note")
	note["script"] = strings.Repeat("a", MaxScript+1)
	bodies := map[string]string{
		"empty":                  "",
		"not json":               "no findings",
		"a list":                 `[]`,
		"null":                   `null`,
		"no findings":            `{}`,
		"findings null":          `{"findings": null}`,
		"findings not a list":    `{"findings": {}}`,
		"other top key":          `{"findings": [], "summary": "ok"}`,
		"top key case":           `{"Findings": []}`,
		"findings twice":         `{"findings": [], "findings": []}`,
		"key twice":              strings.Replace(doc(finding("", nil)), `"file":`, `"severity":"note","file":`, 1),
		"finding cut off":        `{"findings": [{"severity": "note"`,
		"cut off":                `{"findings": []`,
		"trailing data":          `{"findings": []} x`,
		"second object":          `{"findings": []}{"findings": []}`,
		"finding null":           `{"findings": [null]}`,
		"finding not an object":  `{"findings": ["x"]}`,
		"unknown key":            doc(finding("line", "3")),
		"key case":               strings.Replace(doc(finding("", nil)), `"kind"`, `"Kind"`, 1),
		"no severity":            doc(finding("severity", nil)),
		"no kind":                doc(finding("kind", nil)),
		"no file":                doc(finding("file", nil)),
		"no situation":           doc(finding("situation", nil)),
		"value null":             strings.Replace(doc(finding("", nil)), `"false"`, `null`, 1),
		"value not a string":     doc(finding("situation", 1)),
		"unknown severity":       doc(finding("severity", "major")),
		"unknown kind":           doc(finding("kind", "style")),
		"file empty":             doc(finding("file", "")),
		"file dot":               doc(finding("file", ".")),
		"file parent":            doc(finding("file", "../x")),
		"file climbs out":        doc(finding("file", "a/../../x")),
		"file absolute":          doc(finding("file", "/etc/passwd")),
		"file not clean":         doc(finding("file", "./add.sh")),
		"file is a folder":       doc(finding("file", "src/")),
		"file with NUL":          doc(finding("file", "a\x00b")),
		"script with NUL":        doc(finding("script", "a\x00b")),
		"situation with NUL":     doc(finding("situation", "a\x00b")),
		"invalid UTF-8":          strings.Replace(doc(finding("", nil)), "2+2", "\xff", 1),
		"too large":              `{"findings": []}` + strings.Repeat(" ", maxFile-len(`{"findings": []}`)+1),
		"too many":               doc(many...),
		"situation too long":     doc(finding("situation", strings.Repeat("a", MaxSituation+1))),
		"script too long":        doc(finding("script", strings.Repeat("a", MaxScript+1))),
		"script on a note, long": doc(note),
	}
	roots := map[string]string{}
	for name, body := range bodies {
		roots[name] = written(t, body)
	}

	roots["missing file"] = t.TempDir()

	good := written(t, `{"findings": []}`)
	linked := written(t, "")
	roots["symlinked file"] = linked
	must(t, os.Remove(filepath.Join(linked, File)))
	must(t, os.Symlink(filepath.Join(good, File), filepath.Join(linked, File)))

	roots["symlinked folder"] = t.TempDir()
	must(t, os.Symlink(filepath.Join(good, Dir), filepath.Join(roots["symlinked folder"], Dir)))

	for name, put := range map[string]func(string) error{
		"named pipe": func(p string) error { return syscall.Mkfifo(p, 0o644) },
		"folder":     func(p string) error { return os.Mkdir(p, 0o755) },
	} {
		root := written(t, "")
		must(t, os.Remove(filepath.Join(root, File)))
		must(t, put(filepath.Join(root, File)))
		roots[name] = root
	}

	for name, root := range roots {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				_, err := Read(root, 1, 0)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Error("read")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Read hangs")
			}
		})
	}
}

func TestRead_BlankSituationIsANote(t *testing.T) {
	got, err := Read(written(t, doc(finding("situation", " \n\t"))), 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Severity != "note" || got[0].Script != "" || got[0].Situation != " \n\t" {
		t.Errorf("got %+v", got)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDocs_FindingsExample(t *testing.T) {
	page, err := os.ReadFile("../../docs/how-it-works.md")
	if err != nil {
		t.Fatal(err)
	}
	_, example, _ := strings.Cut(string(page), "\n```\n{\n  \"findings\"")
	example, _, _ = strings.Cut(example, "\n```\n")
	if list, err := Read(written(t, "{\"findings\""+example), 1, 0); err != nil || len(list) != 1 || !list[0].Blocking() || list[0].Script == "" {
		t.Errorf("%+v, %v", list, err)
	}
}
