package skills

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	const pocock = "558baad362af1352fb24c7998d758ba15ed8d581"
	commits := map[string]string{
		"ponytail":                       "c01848810e995f356b91dfcf5d1d24fa8c5dda67",
		"diagnosing-bugs":                pocock,
		"verification-before-completion": "522986dabe61efd8bee711a6ffe30df679cf6195",
		"code-review":                    pocock,
		"grilling":                       pocock,
		"to-spec":                        pocock,
		"tdd":                            pocock,
	}
	for name, commit := range commits {
		text := Text(name)
		// Lower headings than the prompt's own, so that no part of a skill passes for one.
		if !strings.HasPrefix(text, "### ") || strings.Contains(text, "\n## ") || strings.Contains(text, "\n# ") {
			t.Errorf("%s: headings:\n%s", name, text)
		}
		for _, s := range []string{"<!--", "-->", "\n---\n", "description:"} {
			if strings.Contains(text, s) {
				t.Errorf("%s holds %q", name, s)
			}
		}
		// It runs with nobody there, under any agent.
		for _, s := range []string{"the user", "sub-agent", "subagent", "issue tracker", "git bisect", " `/", "hitl"} {
			if strings.Contains(strings.ToLower(text), s) {
				t.Errorf("%s mentions %q", name, s)
			}
		}
		file, err := files.ReadFile(name + "/SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		header, _, _ := strings.Cut(string(file), "-->")
		for _, s := range []string{"<!--", commit, "Adapted for Draoi:"} {
			if !strings.Contains(header, s) {
				t.Errorf("%s: header lacks %q", name, s)
			}
		}
		if licence, err := files.ReadFile(name + "/LICENSE"); err != nil || !strings.Contains(string(licence), "Copyright (c)") {
			t.Errorf("%s: licence %q, %v", name, licence, err)
		}
	}
}

func TestText_Unknown(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic")
		}
	}()
	Text("nope")
}
