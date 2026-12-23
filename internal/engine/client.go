package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const accountSetupLock = "account-setup.lock"

// NewClient opens an account transaction engine for a dedicated private
// journal in Options.JournalDir. It uses user containment; callers must share
// Options.JournalDir with planned account operations for recovery and
// Options.AccountRunDir for locking (account-setup.lock).
// Home is the absolute account home (relative to Options.Root on a fixture).
//
// Apply accepts a zero Plan or a unit's local preview. Client records carry
// no plan approval digest. On resume the resolver supplies the same local
// operation, or the caller can request RestoreOnly if it is unavailable.
func NewClient(home string, opts Options) (*Engine, error) {
	switch {
	case os.Geteuid() == 0:
		return nil, fmt.Errorf("%w: client transactions require a non-root account", ErrClientScope)
	case !filepath.IsAbs(home) || filepath.Clean(home) != home || home == string(filepath.Separator):
		return nil, fmt.Errorf("%w: client home must be a clean absolute account path", ErrInvalidOptions)
	case opts.AccountRunDir == "" || opts.HostLock != "" || (opts.Scope != "" && opts.Scope != contract.ScopeUser):
		return nil, fmt.Errorf("%w: client mode requires AccountRunDir and user scope", ErrInvalidOptions)
	case len(opts.Providers) != 0 || len(opts.Validators) != 0:
		return nil, fmt.Errorf("%w: client mode manages account files", ErrInvalidOptions)
	}
	opts.Scope = contract.ScopeUser
	opts.clientHome = home
	return New(opts)
}

func (e *Engine) isClient() bool { return e.opts.clientHome != "" }

func prepareAccountRunDir(opts Options) (string, error) {
	if err := checkExistingAncestors(opts.AccountRunDir); err != nil {
		return "", fmt.Errorf("account run folder: %w", err)
	}
	if err := (&Engine{opts: opts}).mkdirAllDurable(opts.AccountRunDir); err != nil {
		return "", fmt.Errorf("create account run folder: %w", err)
	}
	dir, err := canonical(opts.AccountRunDir)
	if err != nil {
		return "", err
	}
	if err := platform.CheckPrivateDir(dir); err != nil {
		return "", fmt.Errorf("account run folder: %w", err)
	}
	return dir, nil
}

func clientPrivateDirID(dir, home string) (platform.FileID, error) {
	if dir == home || within(home, dir) {
		return platform.FileID{}, fmt.Errorf("%w: %q must be a dedicated state or run directory", ErrInvalidOptions, dir)
	}
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return platform.FileID{}, fmt.Errorf("stat client directory %q: %w", dir, err)
	}
	return platform.FileIDFromStat(st), nil
}

func checkClientHome(home string) error {
	if err := platform.CheckTrustedAncestors(home); err != nil {
		return fmt.Errorf("client home: %w", err)
	}
	dir, err := openDir(home)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return checkPrivateFD(dir)
}

func within(path, dir string) bool {
	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

func (e *Engine) checkClientDescription(desc contract.Description) error {
	if !e.isClient() {
		return nil
	}
	if desc.Scope != contract.ScopeUser || len(desc.OwnedStateKeys) != 0 || len(desc.Irreversible) != 0 {
		return fmt.Errorf("%w: %s must declare user-scoped, reversible file changes", ErrClientScope, desc.Unit)
	}
	for _, path := range desc.OwnedPaths {
		if _, err := cleanPath(path); err != nil {
			return err
		}
		if err := e.checkClientPath(e.real(path)); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) checkClientPath(path string) error {
	runDir := filepath.Dir(e.executionLock)
	if !within(path, e.opts.clientHome) ||
		path == e.opts.JournalDir || within(path, e.opts.JournalDir) ||
		path == runDir || within(path, runDir) {
		return fmt.Errorf("%w: %q is outside the account's managed files", ErrClientScope, path)
	}
	return nil
}

func (e *Engine) checkClientDir(fd int, path string) error {
	if path != e.opts.clientHome && !within(path, e.opts.clientHome) {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat client directory %q: %w", path, err)
	}
	id := platform.FileIDFromStat(st)
	if int(st.Uid) != os.Geteuid() || st.Mode&0o022 != 0 || id == e.clientJournalID || id == e.clientRunDirID {
		return fmt.Errorf("%w: cannot manage files in %q", ErrClientScope, path)
	}
	return nil
}

func (e *Engine) clientPlan(unit contract.UnitID, p contract.Plan) contract.Plan {
	if e.isClient() {
		if p.Unit == "" {
			p.Unit = unit
		}
		p.ID, p.Digest = "", ""
	}
	return p
}
