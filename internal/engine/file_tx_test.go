package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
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

func TestWriteFileCreatesMissingParentsWithDerivedTraversalMode(t *testing.T) {
	const (
		worldExec = "/usr/local/libexec/agent-workstation-kit/agent-work-shell"
		groupFile = "/etc/agent-group/cfg.conf"
		privFile  = "/var/lib/agent-private/secret.conf"
		presetDir = "/opt/existing/custom.conf"
		linkPath  = "/linked-parent/sub/file.sh"
	)
	desc := contract.Description{
		Unit:       contract.UnitShell,
		Scope:      contract.ScopeUser,
		OwnedPaths: []string{worldExec, groupFile, privFile, presetDir, linkPath},
	}

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // private test temp directory
		t.Fatal(err)
	}
	root := filepath.Join(dir, "root")
	journal := filepath.Join(dir, "journal")
	hostLock := filepath.Join(dir, "host.lock")
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	table := platformtest.NewProcessTable("boot-writefile-parents")
	cont := platformtest.NewContainment(table)
	e, err := New(Options{
		Root:        root,
		JournalDir:  journal,
		HostLock:    hostLock,
		Containment: cont,
		Inspector:   table.Inspector(table.Spawn()),
		Scope:       contract.ScopeUser,
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}

	// Seed an existing parent with a distinct mode to verify WriteFile does not
	// alter pre-existing directory permissions.
	existingParent := filepath.Dir(e.real(presetDir))
	if err := os.MkdirAll(existingParent, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existingParent, 0o750); err != nil { //nolint:gosec // distinct directory mode for preservation test
		t.Fatal(err)
	}

	if err := e.prepareJournal(); err != nil {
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
	tx := newTx(e, &locks{e: e}, &Record{RunID: id}, desc, m)

	for _, tc := range []struct {
		name        string
		path        string
		perm        fs.FileMode
		wantDirPerm fs.FileMode
		checkDirs   []string
	}{
		{
			name:        "world-executable wrapper creates traversable 0755 parents",
			path:        worldExec,
			perm:        0o755,
			wantDirPerm: 0o755,
			checkDirs: []string{
				"/usr",
				"/usr/local",
				"/usr/local/libexec",
				"/usr/local/libexec/agent-workstation-kit",
			},
		},
		{
			name:        "group-readable file creates 0750 parents",
			path:        groupFile,
			perm:        0o640,
			wantDirPerm: 0o750,
			checkDirs:   []string{"/etc/agent-group"},
		},
		{
			name:        "private file creates 0700 parents",
			path:        privFile,
			perm:        0o600,
			wantDirPerm: 0o700,
			checkDirs:   []string{"/var", "/var/lib", "/var/lib/agent-private"},
		},
		{
			name:        "existing parent preserves original mode",
			path:        presetDir,
			perm:        0o755,
			wantDirPerm: 0o750,
			checkDirs:   []string{"/opt/existing"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tx.WriteFile(t.Context(), tc.path, []byte("payload\n"), tc.perm, owner); err != nil {
				t.Fatalf("WriteFile(%s): %v", tc.path, err)
			}
			for _, d := range tc.checkDirs {
				info, err := os.Stat(e.real(d))
				if err != nil {
					t.Fatalf("stat %s: %v", d, err)
				}
				if !info.IsDir() || info.Mode().Perm() != tc.wantDirPerm {
					t.Errorf("%s mode = %04o, want %04o", d, info.Mode().Perm(), tc.wantDirPerm)
				}
			}
			finfo, err := os.Stat(e.real(tc.path))
			if err != nil {
				t.Fatalf("stat %s: %v", tc.path, err)
			}
			if finfo.Mode().Perm() != tc.perm {
				t.Errorf("%s file mode = %04o, want %04o", tc.path, finfo.Mode().Perm(), tc.perm)
			}
		})
	}

	// Symlink ancestor must still be refused without creating anything.
	realDir := filepath.Join(e.opts.Root, "symlink-target")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatal(err)
	}
	linkParent := filepath.Join(e.opts.Root, "linked-parent")
	if err := os.Symlink(realDir, linkParent); err != nil {
		t.Fatal(err)
	}
	if err := tx.WriteFile(t.Context(), linkPath, []byte("x\n"), 0o755, owner); !errors.Is(err, ErrPathLink) {
		t.Fatalf("WriteFile through symlink ancestor = %v, want ErrPathLink", err)
	}
	if _, err := os.Lstat(filepath.Join(realDir, "sub")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("symlink target should stay untouched, got %v", err)
	}
}
