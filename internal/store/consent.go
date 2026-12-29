package store

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/jjarrett21/draoi/internal/safefile"
)

// consentFile has a "_", which no goal's record can have in its name.
func (s *Store) consentFile(hash string) string {
	return filepath.Join(s.records, "consent_"+hash+".json")
}

// consented is the store of the repo whose common git folder is commonDir, and the
// one content that a consent for hash has.
func consented(commonDir, hash string) (s *Store, want []byte, err error) {
	if s, err = Open("", commonDir, ""); err != nil {
		return nil, nil, err
	}
	want, err = encode(s.consentFile(hash), struct {
		Repo string `json:"repo"`
		Hash string `json:"hash"`
	}{PathKey(s.repo), hash})
	return s, want, err
}

// Consented reports whether Consent saved hash for the repo whose common git folder is
// commonDir. A file there that is anything else than what Consent wrote is no consent.
func Consented(commonDir, hash string) (bool, error) {
	s, want, err := consented(commonDir, hash)
	if err != nil {
		return false, err
	}
	if s.noState != nil {
		return false, unusable(s.noState)
	}
	path := s.consentFile(hash)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, unusable(err)
	}
	got, err := safefile.ReadFile(path, syscall.O_NOFOLLOW)
	return err == nil && bytes.Equal(got, want), nil
}

// Consent saves that the person said yes to what has this hash, for all checkouts of
// the repo whose common git folder is commonDir.
func Consent(commonDir, hash string) error {
	s, want, err := consented(commonDir, hash)
	if err != nil {
		return err
	}
	if err := s.makeRecords(); err != nil {
		return err
	}
	if err := writeAtomic(s.consentFile(hash), want, 0o600); err != nil {
		return unusable(err)
	}
	return nil
}
