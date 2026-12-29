// Package skills holds the instructions Draoi gives its agents, adapted from
// other people's and pinned: each SKILL.md names its source and what changed.
package skills

import (
	"embed"
	"strings"
)

// The licences ask to go wherever the text goes, so the binary holds them too.
//
//go:embed */SKILL.md */LICENSE
var files embed.FS

// Text returns the named skill without the comment about its source.
func Text(name string) string {
	b, err := files.ReadFile(name + "/SKILL.md")
	if err != nil {
		panic(err)
	}
	_, body, ok := strings.Cut(string(b), "-->\n")
	if !ok {
		panic("skill " + name + " does not name its source")
	}
	return strings.TrimSpace(body) + "\n"
}
