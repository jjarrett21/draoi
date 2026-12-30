// Package plan reads what a planning agent wrote.
package plan

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/safefile"
)

const (
	Dir           = ".draoi-plan"
	QuestionsFile = Dir + "/questions.json"
	DraftFile     = Dir + "/draft.json"
	MissesFile    = Dir + "/misses.json"
)

const (
	maxFile      = 64 << 10
	MaxQuestions = 5
	MaxQuestion  = 1 << 10
	MaxMisses    = 10
	MaxMiss      = 1 << 10
)

// Draft is what the planner says of the goal it wrote. Split has a sentence for each task of a
// large one, which is to begin with the task's name and a colon, and is empty for a small one.
type Draft struct {
	Goal, Size, Why string
	Split           []string
}

// ReadQuestions returns what the planner needs a person to decide, from the file under
// root. Anything that is not exactly the format is an error, here and in what follows.
func ReadQuestions(root string) ([]string, error) {
	return readList(root, QuestionsFile, "questions", MaxQuestions, MaxQuestion)
}

// ReadMisses returns the bugs that a reviewer says the drafted tests would miss.
func ReadMisses(root string) ([]string, error) { return ReadMissesAt(root, MissesFile) }

// ReadMissesAt is ReadMisses for a copy at file, in a folder right under root.
func ReadMissesAt(root, file string) ([]string, error) {
	return readList(root, file, "misses", MaxMisses, MaxMiss)
}

// readList returns the at most most texts under key, each of at most size bytes.
func readList(root, file, key string, most, size int) ([]string, error) {
	var list []string
	if err := read(root, file, map[string]any{key: &list}); err != nil {
		return nil, err
	}
	if len(list) > most {
		return nil, fmt.Errorf("%s: %d %s, at most %d are allowed", file, len(list), key, most)
	}
	for i, text := range list {
		if len(text) > size {
			return nil, fmt.Errorf("%s: number %d is longer than %d bytes", file, i+1, size)
		}
	}
	return list, nil
}

// ReadDraft returns the draft in the file under root. Its Goal can be used in a path.
func ReadDraft(root string) (Draft, error) {
	var d Draft
	err := read(root, DraftFile, map[string]any{"goal": &d.Goal, "size": &d.Size, "why": &d.Why, "split": &d.Split})
	if err != nil {
		return Draft{}, err
	}
	switch {
	case !contract.ValidName(d.Goal):
		err = fmt.Errorf("goal name %.40q: use only a-z, 0-9 and -", d.Goal)
	case d.Size != "small" && d.Size != "large":
		err = fmt.Errorf(`"size" must be small or large, got %.40q`, d.Size)
	case d.Size == "small" && len(d.Split) > 0:
		err = errors.New(`"split" must be empty for a small goal`)
	case d.Size == "large" && len(d.Split) == 0:
		err = errors.New(`"split" must list the tasks of a large goal`)
	}
	if err != nil {
		return Draft{}, fmt.Errorf("%s: %w", DraftFile, err)
	}
	return d, nil
}

// read fills fields, each a *string or *[]string by its key, from file. It wants every
// one of them, no other key, and no blank text.
func read(root, file string, fields map[string]any) error {
	m, err := safefile.ReadObject(root, file, maxFile)
	if err != nil {
		return err
	}
	for key := range m {
		if fields[key] == nil {
			return fmt.Errorf("%s: unknown key %.40q", file, key)
		}
	}
	text := func(v any) (string, bool) {
		s, ok := v.(string)
		return s, ok && strings.TrimSpace(s) != ""
	}
	for key, field := range fields {
		var ok bool
		switch field := field.(type) {
		case *string:
			*field, ok = text(m[key])
		case *[]string:
			var items []any
			items, ok = m[key].([]any)
			*field = make([]string, len(items))
			for i := 0; ok && i < len(items); i++ {
				(*field)[i], ok = text(items[i])
			}
			if !ok {
				return fmt.Errorf("%s: %q must be a list of texts that are not blank", file, key)
			}
		}
		if !ok {
			return fmt.Errorf("%s: %q must be a text that is not blank", file, key)
		}
	}
	return nil
}
