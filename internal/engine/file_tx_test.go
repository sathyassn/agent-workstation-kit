package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func TestFileTxReadBackup(t *testing.T) {
	const (
		file   = "/etc/file"
		absent = "/etc/absent"
		saved  = "original bytes\n"
	)
	desc := contract.Description{
		Unit: contract.UnitShell, Scope: contract.ScopeUser, OwnedPaths: []string{file, absent},
	}
	tx := newContractTestEngineTx(t, desc).tx
	e := tx.e
	// #nosec G703 -- this path is under the test's temporary root.
	if err := os.WriteFile(e.real(file), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.backup(t.Context(), id, desc)
	if err != nil {
		t.Fatal(err)
	}
	r := contract.Receipt{RunID: id, Unit: desc.Unit, Outcome: contract.OutcomeVerified}
	for _, tc := range []struct {
		name string
		path string
		unit contract.UnitID
		out  contract.Outcome
		want error
	}{
		{"file", file, desc.Unit, contract.OutcomeVerified, nil},
		{"absent", absent, desc.Unit, contract.OutcomeVerified, nil},
		{"other unit", file, contract.UnitBrowserTunnel, contract.OutcomeVerified, ErrCorruptRecord},
		{"failed run", file, desc.Unit, contract.OutcomeFailed, ErrCorruptRecord},
		{"undeclared", "/etc/other", desc.Unit, contract.OutcomeVerified, contract.ErrUndeclaredTarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.Unit, r.Outcome = tc.unit, tc.out
			if err := e.writeReceipt(r); err != nil {
				t.Fatal(err)
			}
			got, err := tx.ReadBackup(t.Context(), id, tc.path)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ReadBackup error = %v, want %v", err, tc.want)
			}
			if tc.path == file && tc.want == nil {
				if string(got) != saved {
					t.Errorf("backup bytes = %q, want %q", got, saved)
				}
			} else if got != nil {
				t.Errorf("backup bytes = %q, want nil", got)
			}
		})
	}
	en, ok := m.entry(file)
	if !ok {
		t.Fatal("manifest omitted the backed-up file")
	}
	// #nosec G703 -- this path is under the test's temporary journal.
	if err := os.WriteFile(filepath.Join(e.backupDir(id), en.Data), []byte("different bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := tx.ReadBackup(t.Context(), id, file); !errors.Is(err, ErrBackupMismatch) || got != nil {
		t.Fatalf("tampered backup = %q, %v, want nil and ErrBackupMismatch", got, err)
	}
}

func TestCreateTargetParents(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{}
	dir := filepath.Join(root, "new", "nested")
	for range 2 {
		if err := e.createTargetParents(dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Dir(dir), dir} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %v, want private directory", path, info.Mode())
		}
	}

	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	e.pkgDBIDs = make(map[platform.FileID]string)
	recordDirLstatID(dir, e.pkgDBIDs)
	for _, tc := range []struct {
		name string
		base string
		want error
	}{
		{"symlink", link, ErrPathLink},
		{"package database", dir, ErrPackageDBPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := e.createTargetParents(filepath.Join(tc.base, "refused", "nested")); !errors.Is(err, tc.want) {
				t.Fatalf("createTargetParents error = %v, want %v", err, tc.want)
			}
			if _, err := os.Lstat(filepath.Join(dir, "refused")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("refused directory should be absent, got %v", err)
			}
		})
	}
}
