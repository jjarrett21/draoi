package safefile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"unicode/utf8"
)

// ReadObject returns the one JSON object that the file rel, in a folder right under
// root, holds in at most limit bytes. Values are as json.Unmarshal makes them. An agent
// wrote the file: neither it nor its folder may be a link, and no key may be repeated.
func ReadObject(root, rel string, limit int) (map[string]any, error) {
	// O_NOFOLLOW below covers only the last part of the path.
	dir := filepath.Dir(rel)
	info, err := os.Lstat(filepath.Join(root, dir))
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", dir)
	}
	f, err := Open(filepath.Join(root, rel), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", rel, limit)
	}
	m, err := object(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	return m, nil
}

// object goes token by token: a struct or map would take a key in another case or
// repeated.
func object(b []byte) (map[string]any, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	v, err := value(dec)
	if again := (repeated{}); errors.As(err, &again) {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if _, end := dec.Token(); err != nil || !ok || end != io.EOF {
		return nil, errors.New("want one JSON object and nothing else")
	}
	return m, nil
}

type repeated struct{ key string }

func (r repeated) Error() string { return fmt.Sprintf("the key %.40q is repeated", r.key) }

func value(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t {
	case json.Delim('['):
		list := []any{}
		for dec.More() {
			v, err := value(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err := dec.Token()
		return list, err
	case json.Delim('{'):
		m := map[string]any{}
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key := t.(string) // the decoder takes no other key
			if _, ok := m[key]; ok {
				return nil, repeated{key}
			}
			if m[key], err = value(dec); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token()
		return m, err
	}
	return t, nil
}
