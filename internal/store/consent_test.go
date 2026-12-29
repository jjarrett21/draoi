package store

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const hash1, hash2 = "aa11", "bb22"

func TestConsent(t *testing.T) {
	common := t.TempDir()
	want := func(what, common, hash string, want bool) {
		t.Helper()
		if got, err := Consented(common, hash); err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", what, got, err, want)
		}
	}
	save := func() {
		t.Helper()
		if err := Consent(common, hash1); err != nil {
			t.Fatal(err)
		}
	}
	want("none", common, hash1, false)
	save()
	want("saved", common, hash1, true)
	want("another hash", common, hash2, false)
	want("another repo", t.TempDir(), hash1, false)
	if err := Consent(common, hash2); err != nil {
		t.Fatal(err)
	}
	want("the first of two", common, hash1, true)
	if got := files(t, common); len(got) != 0 {
		t.Errorf("the repo holds %v", got)
	}

	path := opened(t, "", common).consentFile(hash1)
	if perm(t, path) != 0o600 {
		t.Errorf("mode %v", perm(t, path))
	}
	good := read(t, path)
	aside := filepath.Join(t.TempDir(), "aside")
	write(t, aside, good)
	for what, spoil := range map[string]func() error{
		"empty":      func() error { return os.WriteFile(path, nil, 0o600) },
		"cut short":  func() error { return os.WriteFile(path, []byte(good[:len(good)/2]), 0o600) },
		"added to":   func() error { return os.WriteFile(path, []byte(good+"x"), 0o600) },
		"other hash": func() error { return os.WriteFile(path, []byte(strings.Replace(good, hash1, hash2, 1)), 0o600) },
		"a link":     func() error { os.Remove(path); return os.Symlink(aside, path) },
		"a pipe":     func() error { os.Remove(path); return syscall.Mkfifo(path, 0o600) },
	} {
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		want(what, common, hash1, false)
		save()
		want(what+", saved again", common, hash1, true)
	}
	if got := read(t, aside); got != good {
		t.Errorf("written through the link: %q", got)
	}
	if os.Getuid() != 0 {
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		want("unreadable", common, hash1, false)
	}
}

func TestConsent_StateUnusable(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "")
	for name, home := range map[string]string{"no home": "", "a home that cannot be entered": file} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", "")
			t.Setenv("HOME", home)
			common := t.TempDir()
			_, load := Consented(common, hash1)
			for what, err := range map[string]error{"load": load, "save": Consent(common, hash1)} {
				if err == nil || !strings.Contains(err.Error(), "XDG_STATE_HOME") {
					t.Errorf("%s: %v", what, err)
				}
			}
		})
	}
}
