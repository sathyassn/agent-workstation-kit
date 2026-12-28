package browsertunnel

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	handleSchemaVersion = 1
	handleBytes         = 16 // 128 bits -> 26 unpadded base32 chars
	runDirPerm          = 0o700
	secretFilePerm      = 0o600
	claimedSuffix       = ".claimed"
	usedSuffix          = ".used"
	staleArtifactAge    = 5 * time.Minute
)

type usedTombstone struct {
	SchemaVersion int       `json:"schema_version"`
	ExpiresAt     time.Time `json:"expires_at"`
}

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

type storedHandle struct {
	SchemaVersion int       `json:"schema_version"`
	Handle        string    `json:"handle"`
	URL           string    `json:"url"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// HookOutput holds the exact two lines printed by `wskit tunnel hook` (SPC-002).
// Neither line ever contains the sign-in URL (EPC-006 AC-5).
type HookOutput struct {
	Handle       string
	Port         int
	HandoverLine string
	SignalLine   string
}

// HandleStore manages single-use 0600 handle files in the account's 0700
// tunnel run directory.
type HandleStore struct {
	dir string
}

// NewHandleStore constructs a HandleStore rooted at dir.
func NewHandleStore(dir string) *HandleStore {
	return &HandleStore{dir: dir}
}

// Dir returns the store directory path.
func (s *HandleStore) Dir() string { return s.dir }

func (s *HandleStore) ensureDir() error {
	if s.dir == "" {
		return fmt.Errorf("%w: tunnel run directory is empty", ErrInvalidConfig)
	}
	if err := os.MkdirAll(s.dir, runDirPerm); err != nil {
		return fmt.Errorf("create tunnel run dir: %w", err)
	}
	fi, err := os.Lstat(s.dir)
	if err != nil {
		return fmt.Errorf("lstat tunnel run dir: %w", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: tunnel run dir %s must be a real directory", ErrInvalidConfig, s.dir)
	}
	if fi.Mode().Perm() != runDirPerm {
		if err := os.Chmod(s.dir, runDirPerm); err != nil {
			return fmt.Errorf("chmod tunnel run dir: %w", err)
		}
	}
	return nil
}

// oldFile reports whether a file is older than any address may be kept. A damaged
// file names no time of its own, and it can still hold an address.
func oldFile(path string, now time.Time) bool {
	info, err := os.Lstat(path)
	return err == nil && now.Sub(info.ModTime()) > MaxTimeoutSeconds*time.Second
}

// SweepExpired removes expired handle files, expired .used tombstones, damaged
// files of both kinds, and orphaned .claimed / .tmp artefacts in the run directory.
func (s *HandleStore) SweepExpired(now time.Time) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read tunnel run dir: %w", err)
	}
	for _, ent := range entries {
		name := ent.Name()
		p := filepath.Join(s.dir, name)
		switch {
		case strings.HasSuffix(name, ".handle"):
			raw, rErr := os.ReadFile(p) //nolint:gosec // controlled 0700 handle store dir
			if rErr != nil {
				continue
			}
			var rec storedHandle
			if expired := json.Unmarshal(raw, &rec) == nil && !rec.ExpiresAt.After(now); expired || oldFile(p, now) {
				_ = os.Remove(p)
			}
		case strings.HasSuffix(name, usedSuffix):
			raw, rErr := os.ReadFile(p) //nolint:gosec // controlled 0700 handle store dir
			if rErr != nil {
				continue
			}
			var tomb usedTombstone
			if expired := json.Unmarshal(raw, &tomb) == nil && !tomb.ExpiresAt.After(now); expired || oldFile(p, now) {
				_ = os.Remove(p)
			}
		case strings.HasSuffix(name, claimedSuffix) || strings.HasSuffix(name, ".tmp"):
			if fi, sErr := os.Lstat(p); sErr == nil && now.Sub(fi.ModTime()) >= staleArtifactAge {
				_ = os.Remove(p)
			}
		}
	}
	return nil
}

// Hook sweeps expired handles, stores authURL under a random 128-bit base32
// handle (mode 0600) with ttl, and returns the exact two output lines without
// ever including authURL (EPC-006 AC-5, SPC-002).
func (s *HandleStore) Hook(alias, authURL string, ttl time.Duration, now time.Time) (HookOutput, error) {
	if err := ValidateAlias(alias); err != nil {
		return HookOutput{}, err
	}
	redir, err := ParseRedirectURI(authURL)
	if err != nil {
		return HookOutput{}, err
	}
	if ttl <= 0 {
		ttl = time.Duration(DefaultTimeoutSeconds) * time.Second
	}
	if err := s.ensureDir(); err != nil {
		return HookOutput{}, err
	}
	if err := s.SweepExpired(now); err != nil {
		return HookOutput{}, err
	}

	handle, err := generateHandle()
	if err != nil {
		return HookOutput{}, err
	}
	rec := storedHandle{
		SchemaVersion: handleSchemaVersion,
		Handle:        handle,
		URL:           strings.TrimSpace(authURL),
		ExpiresAt:     now.UTC().Add(ttl),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return HookOutput{}, fmt.Errorf("marshal handle record: %w", err)
	}

	tmpPath := filepath.Join(s.dir, "."+handle+".tmp")
	finalPath := s.handlePath(handle)
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, secretFilePerm) //nolint:gosec // controlled 0700 handle store dir
	if err != nil {
		return HookOutput{}, fmt.Errorf("create temp handle file: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return HookOutput{}, fmt.Errorf("write handle file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return HookOutput{}, fmt.Errorf("sync handle file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return HookOutput{}, fmt.Errorf("close handle file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return HookOutput{}, fmt.Errorf("commit handle file: %w", err)
	}

	port := 0
	if redir.NeedsForward {
		port = redir.Port
	}
	return HookOutput{
		Handle:       handle,
		Port:         port,
		HandoverLine: fmt.Sprintf("wskit tunnel auth --host %s --handle %s", alias, handle),
		SignalLine:   fmt.Sprintf("WSKIT-TUNNEL v1 host=%s handle=%s port=%d", alias, handle, port),
	}, nil
}

// Fetch sweeps expired handles, claims handle atomically via os.Rename to
// HANDLE.claimed (guaranteeing only one concurrent caller can win), reads the
// stored URL, deletes the claimed file, and returns the URL.
func (s *HandleStore) Fetch(handle string, now time.Time) (string, error) {
	if err := ValidateHandle(handle); err != nil {
		return "", err
	}
	if err := s.SweepExpired(now); err != nil {
		return "", err
	}

	src := s.handlePath(handle)
	claimed := src + claimedSuffix
	used := s.usedPath(handle)
	if err := os.Rename(src, claimed); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(claimed); statErr == nil {
				return "", ErrHandleAlreadyUsed
			}
			if _, statErr := os.Stat(used); statErr == nil {
				return "", ErrHandleAlreadyUsed
			}
			return "", ErrHandleNotFound
		}
		return "", fmt.Errorf("claim handle: %w", err)
	}
	defer func() { _ = os.Remove(claimed) }()

	raw, err := os.ReadFile(claimed) //nolint:gosec // controlled 0700 handle store dir
	if err != nil {
		return "", fmt.Errorf("read claimed handle: %w", err)
	}
	var rec storedHandle
	if err := json.Unmarshal(raw, &rec); err != nil {
		return "", fmt.Errorf("parse handle record: %w", err)
	}
	if !rec.ExpiresAt.After(now) {
		return "", ErrHandleExpired
	}
	// Write a secret-free .used tombstone so a second Fetch returns ErrHandleAlreadyUsed.
	if tombBytes, mErr := json.Marshal(usedTombstone{SchemaVersion: handleSchemaVersion, ExpiresAt: rec.ExpiresAt}); mErr == nil {
		_ = os.WriteFile(used, tombBytes, secretFilePerm)
	}
	return rec.URL, nil
}

func (s *HandleStore) handlePath(handle string) string {
	return filepath.Join(s.dir, handle+".handle")
}

func (s *HandleStore) usedPath(handle string) string {
	return filepath.Join(s.dir, handle+usedSuffix)
}

func generateHandle() (string, error) {
	buf := make([]byte, handleBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random handle: %w", err)
	}
	return base32NoPad.EncodeToString(buf), nil
}
