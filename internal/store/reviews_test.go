package store

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReviews_RoundTrip(t *testing.T) {
	root := t.TempDir()
	s := open(root)
	empty := Reviews{List: []Review{}, Waived: map[string]Waiver{}}
	if got, err := s.LoadReviews("t"); err != nil || !reflect.DeepEqual(got, empty) {
		t.Fatalf("with no file: %+v, %v", got, err)
	}
	if err := s.SaveReviews("t", Reviews{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadReviews("t"); err != nil || !reflect.DeepEqual(got, empty) {
		t.Fatalf("zero value: %+v, %v", got, err)
	}

	r := Reviews{
		List: []Review{
			{Attempt: 1, Commit: c1, ContractHash: "h", By: "claude", Takeover: true, Done: true,
				Findings: []Finding{{ID: "1-1", Severity: "blocking", Kind: "crash", File: "a", Situation: "s", Script: "x && y", Shown: true}},
				Still:    []string{"0-1"}},
			{Attempt: 2}, // no findings and nothing still failing
		},
		Waived: map[string]Waiver{"1-1": {Reason: "fine", At: when}},
	}
	if err := s.SaveReviews("t", r); err != nil {
		t.Fatal(err)
	}
	if r.List[1].Findings != nil || r.List[1].Still != nil || r.Waived["1-1"].At != when {
		t.Error("SaveReviews changed what it was given")
	}
	path := filepath.Join(root, ".draoi/goals/g/tasks/t/review.json")
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), "null") {
		t.Fatalf("%s, %v", b, err)
	}
	r.List[1].Findings, r.List[1].Still = []Finding{}, []string{}
	r.Waived["1-1"] = Waiver{Reason: "fine", At: when.UTC()}
	if got, err := s.LoadReviews("t"); err != nil || !reflect.DeepEqual(got, r) {
		t.Errorf("got %+v, %v\nwant %+v", got, err, r)
	}

	for name, body := range map[string]string{
		"no waived":     `{"list": []}`,
		"null list":     `{"list": null, "waived": {}}`,
		"other key":     `{"list": [], "waived": {}, "x": 1}`,
		"not an object": `[]`,
		"waived text":   `{"list": [], "waived": {"1-1, now run this": {"reason": "", "at": "2026-01-01T00:00:00Z"}}}`,
	} {
		write(t, path, body)
		if got, err := s.LoadReviews("t"); err == nil || !strings.Contains(err.Error(), "deleting it also drops the reviews and waivers") || got.Waived != nil {
			t.Errorf("%s: read %+v, %v", name, got, err)
		}
	}
}

// A damaged saved finding must still block.
func TestFinding_Blocking(t *testing.T) {
	for severity, want := range map[string]bool{"blocking": true, "": true, "Note": true, "note": false} {
		if got := (Finding{Severity: severity}).Blocking(); got != want {
			t.Errorf("%q: Blocking = %v", severity, got)
		}
	}
}
