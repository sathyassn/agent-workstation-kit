package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	// accountBaselineCoverage is the one state domain an account-local
	// baseline covers: the user files the unit declares (SPC-001
	// "Baselines").
	accountBaselineCoverage = "declared /etc paths and user files"
	// accountBaselineAsFoundReason explains an as-found account baseline.
	accountBaselineAsFoundReason = "the account journal already held kit receipts when the baseline was recorded"
)

// RecordAccountBaseline records the account-local baseline that a standalone
// user-scope unit needs before its first change (SPC-001 "Baselines"). It
// does nothing when the unit needs no account baseline, when the account
// already has one, when a verified root baseline receipt already admits the
// unit, or while an earlier run is unfinished (Apply then reports the
// recovery block).
//
// The record captures each file the unit declares in OwnedPaths without
// following links. It is labelled pre-kit when the account journal holds no
// receipt yet and as-found otherwise. An existing or corrupt record is never
// replaced.
func (e *Engine) RecordAccountBaseline(ctx context.Context, u contract.Unit) (err error) {
	defer redactReturnedError(&err)
	desc, err := u.Describe(ctx)
	if err != nil {
		return fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	if desc.Unit != u.ID() {
		return fmt.Errorf("%w: unit %q, description %q", ErrUnitMismatch, u.ID(), desc.Unit)
	}
	// The same admission checks as Apply, in the same order, so nothing is
	// recorded for a run that Apply would refuse (a client outside its
	// files, or a user unit under root or a root-scoped engine).
	if err := e.checkClientDescription(desc); err != nil {
		return err
	}
	if err := e.rootAdmissionError(desc.Scope); err != nil {
		return err
	}
	if !RequiresAccountBaseline(desc.Unit, desc.Scope) {
		return nil
	}
	if e.opts.JournalDir == "" {
		return fmt.Errorf("%w: an account baseline needs JournalDir", ErrInvalidOptions)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return err
	}
	defer l.releaseHost()
	return l.withJournal(ctx, func() error {
		rec, err := e.readRecord()
		if err != nil {
			return err
		}
		if rec.unfinished() {
			return nil
		}
		existing, err := e.ReadAccountBaselineRecord()
		if err != nil {
			return fmt.Errorf("%w: %s account-local baseline invalid: %w", ErrBaselineRequired, desc.Unit, err)
		}
		if existing != nil || e.CheckBaselineGate(desc.Unit, desc.Scope) == nil {
			return nil
		}
		if err := e.prepareJournal(); err != nil {
			return err
		}
		files, err := e.captureAccountFiles(desc.OwnedPaths)
		if err != nil {
			return fmt.Errorf("%w: %s account-local baseline: %w", ErrBaselineRequired, desc.Unit, err)
		}
		view, err := NormaliseStateView(contract.StateView{Files: files})
		if err != nil {
			return err
		}
		digest, err := StateDigest(view)
		if err != nil {
			return err
		}
		label := contract.BaselineLabelPreKit
		var reasons []string
		held, err := e.journalHoldsReceipts()
		if err != nil {
			return err
		}
		if held {
			label = contract.BaselineLabelAsFound
			reasons = []string{accountBaselineAsFoundReason}
		}
		return e.writeJSON(e.AccountBaselinePath(), contract.BaselineRecord{
			Version:        BaselineRecordVersion,
			Label:          label,
			AsFoundReasons: reasons,
			Scope:          contract.ScopeUser,
			Platform:       contract.PlatformFacts{OS: runtime.GOOS, Arch: runtime.GOARCH},
			CapturedAt:     e.opts.Now().UTC(),
			Coverage:       []string{accountBaselineCoverage},
			StateDigest:    digest,
			State:          view,
		})
	})
}

// journalHoldsReceipts reports whether the journal holds any receipt file.
func (e *Engine) journalHoldsReceipts() (bool, error) {
	dirPath := filepath.Join(e.opts.JournalDir, receiptsDir)
	dir, err := openDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open receipts dir: %w", err)
	}
	names, listErr := listDir(dir)
	_ = dir.Close()
	if listErr != nil {
		return false, fmt.Errorf("list receipts: %w", listErr)
	}
	for _, n := range names {
		if strings.HasSuffix(n, jsonExt) && !strings.Contains(n, tempMarker) {
			return true, nil
		}
	}
	return false, nil
}

// captureAccountFiles records each declared path as a file, link or absence,
// read under the engine's test root when one is set. It reads each file the
// way baseline matching does (statFileEntryForMatch), so a regular file's
// mode, owner UID and GID and digest are the values a later match compares.
func (e *Engine) captureAccountFiles(paths []string) ([]contract.FileEntry, error) {
	out := make([]contract.FileEntry, 0, len(paths))
	for _, p := range paths {
		if err := validateStatePath(p); err != nil {
			return nil, fmt.Errorf("owned path: %w", err)
		}
		entry, found, err := e.statFileEntryForMatch(p)
		if err != nil {
			return nil, err
		}
		if !found {
			entry = contract.FileEntry{Path: p, Kind: contract.StateFileAbsent}
		}
		out = append(out, entry)
	}
	return out, nil
}
