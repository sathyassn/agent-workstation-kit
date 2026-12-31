package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// executeConfigApply runs the command with HOME set to home, so that the lock
// of the account lies in a test folder and never in the home of the tester.
func executeConfigApply(t *testing.T, home string, args ...string) result {
	t.Helper()
	var out, errOut strings.Builder
	err := Execute(context.Background(), args, Options{
		Stdin:       strings.NewReader(""),
		Stdout:      &out,
		Stderr:      &errOut,
		Getenv:      func(k string) string { return map[string]string{"HOME": home}[k] },
		Version:     testVersion,
		accountHome: home,
	})
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

// snapshotTree records every entry below dir with its mode and content, so a
// test can show that a command changed nothing there.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	seen := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		entry := info.Mode().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path) //nolint:gosec // test temp file
			if err != nil {
				return err
			}
			entry += " " + string(data)
		}
		seen[path] = entry
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return seen
}

func sameTree(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s: %d entries before, %d after", what, len(before), len(after))
	}
	for path, entry := range before {
		if after[path] != entry {
			t.Fatalf("%s changed %s: %q became %q", what, path, entry, after[path])
		}
	}
}

const commentedUserConfig = "# Thirty days, because the backup disk is small.\n[backup]\nretention_days = 30\n"

// TestConfigSetPreviewChangesNothingAndNamesTheLoss covers A4: the preview
// says that comments and order are lost, and changes no file, mode or folder,
// neither beside the file nor in the home folder that holds the lock.
func TestConfigSetPreviewChangesNothingAndNamesTheLoss(t *testing.T) {
	t.Parallel()
	dir, home := t.TempDir(), t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o640); err != nil { //nolint:gosec // the test checks that a group-readable mode is kept
		t.Fatal(err)
	}
	if err := os.Chmod(userFile, 0o640); err != nil { //nolint:gosec // the test checks that a group-readable mode is kept
		t.Fatal(err)
	}
	beforeDir, beforeHome := snapshotTree(t, dir), snapshotTree(t, home)

	r := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile)
	if r.err != nil {
		t.Fatalf("preview failed: err=%v stderr=%q", r.err, r.stderr)
	}
	if !strings.Contains(r.stdout, configRewriteNote) {
		t.Fatalf("preview does not name the loss of comments and order: %q", r.stdout)
	}
	sameTree(t, "preview, folder of the file", beforeDir, snapshotTree(t, dir))
	sameTree(t, "preview, home folder", beforeHome, snapshotTree(t, home))

	rj := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--json")
	var resp configSetResponse
	if err := json.Unmarshal([]byte(rj.stdout), &resp); err != nil || !resp.Rewrites || resp.KeptCopy != "" {
		t.Fatalf("preview JSON = %q (err=%v), want rewrites_file and no kept_copy", rj.stdout, err)
	}
}

// TestConfigSetKeepsTheOldFileBesideTheNewOne covers A4 and Point 8: an apply
// keeps the old file beside the new one with owner-only permissions (0600).
func TestConfigSetKeepsTheOldFileBesideTheNewOne(t *testing.T) {
	t.Parallel()
	dir, home := t.TempDir(), t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o640); err != nil { //nolint:gosec // the test checks that a group-readable mode is kept
		t.Fatal(err)
	}
	if err := os.Chmod(userFile, 0o640); err != nil { //nolint:gosec // the test checks that a group-readable mode is kept
		t.Fatal(err)
	}

	r := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply", "--json")
	if r.err != nil {
		t.Fatalf("apply failed: err=%v stderr=%q", r.err, r.stderr)
	}
	var resp configSetResponse
	if err := json.Unmarshal([]byte(r.stdout), &resp); err != nil {
		t.Fatalf("apply JSON %q: %v", r.stdout, err)
	}
	if filepath.Dir(resp.KeptCopy) != dir || !strings.HasPrefix(filepath.Base(resp.KeptCopy), "user.toml"+configKeptInfix) {
		t.Fatalf("kept copy %q is not beside %s", resp.KeptCopy, userFile)
	}
	kept, err := os.ReadFile(resp.KeptCopy)
	if err != nil || string(kept) != commentedUserConfig {
		t.Fatalf("kept copy = %q (err=%v), want the old file", kept, err)
	}
	info, err := os.Stat(resp.KeptCopy)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("kept copy mode = %v (err=%v), want 0600 (owner-only)", info.Mode().Perm(), err)
	}
	now, err := os.ReadFile(userFile) //nolint:gosec // test temp file
	if err != nil || !strings.Contains(string(now), "retention_days = 60") {
		t.Fatalf("new file = %q (err=%v)", now, err)
	}

	plain := executeConfigApply(t, home, "config", "set", "backup.retention_days", "61", "--user-config", userFile, "--apply")
	if plain.err != nil || !strings.Contains(plain.stdout, "KEPT the old file as "+filepath.Join(dir, "user.toml"+configKeptInfix)) {
		t.Fatalf("plain apply: err=%v stdout=%q", plain.err, plain.stdout)
	}
}

// TestConfigSetNewFileKeepsNoCopy shows that a new user file needs no copy and
// gets no note about lost comments.
func TestConfigSetNewFileKeepsNoCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	r := executeConfigApply(t, t.TempDir(), "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply")
	if r.err != nil || strings.Contains(r.stdout, "KEPT") || strings.Contains(r.stdout, "NOTE") {
		t.Fatalf("new file: err=%v stdout=%q", r.err, r.stdout)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("folder holds %v (err=%v), want only user.toml", entries, err)
	}
}

// TestConfigSetRefusesLinkedFolder covers A4: config set follows no linked
// folder of the person, in the preview and in the apply, and changes nothing.
func TestConfigSetRefusesLinkedFolder(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("running as root: test-created symlink is owned by uid 0, which resolveConfigTarget permits for OS root links")
	}
	base, home := t.TempDir(), t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "user.toml"), []byte(commentedUserConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(base, "linked")); err != nil {
		t.Fatal(err)
	}
	before, beforeHome := snapshotTree(t, base), snapshotTree(t, home)
	viaLink := filepath.Join(base, "linked", "user.toml")
	for _, args := range [][]string{
		{"config", "set", "backup.retention_days", "60", "--user-config", viaLink},
		{"config", "set", "backup.retention_days", "60", "--user-config", viaLink, "--apply"},
	} {
		r := executeConfigApply(t, home, args...)
		if ExitCodeFor(r.err) != contract.ExitRefused || !errors.Is(r.err, errConfigLinkedFolder) {
			t.Fatalf("%v: err=%v, want the refusal of a linked folder", args, r.err)
		}
	}
	sameTree(t, "refused set, folders", before, snapshotTree(t, base))
	sameTree(t, "refused set, home folder", beforeHome, snapshotTree(t, home))
}

// TestConfigSetRefusesFileWithLinkOrSecondName shows that a link or a file
// with a second name is not followed or replaced.
func TestConfigSetRefusesFileWithLinkOrSecondName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	other := filepath.Join(dir, "other.toml")
	if err := os.WriteFile(other, []byte(commentedUserConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	link, second := filepath.Join(dir, "link.toml"), filepath.Join(dir, "second.toml")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, second); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, dir)
	for _, target := range []string{link, second} {
		r := executeConfigApply(t, t.TempDir(), "config", "set", "backup.retention_days", "60", "--user-config", target, "--apply")
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Fatalf("%s: err=%v, want a refusal", target, r.err)
		}
	}
	sameTree(t, "refused set", before, snapshotTree(t, dir))
}

// TestConfigSetWaitsForTheLockOfTheAccount covers B7: config set takes the
// lock of the account that the other commands take, and writes nothing while
// another command holds it.
func TestConfigSetWaitsForTheLockOfTheAccount(t *testing.T) {
	t.Parallel()
	dir, home := t.TempDir(), t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{Getenv: func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}}
	_, hostLock, _, err := ensureAgentPlacementStatePaths(opts, home)
	if err != nil {
		t.Fatal(err)
	}
	release, err := engine.HoldLock(context.Background(), hostLock, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before := snapshotTree(t, dir)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var out, errOut strings.Builder
	err = Execute(ctx, []string{"config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply"}, Options{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut, Getenv: opts.Getenv, Version: testVersion,
		accountHome: home,
	})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("config set under a held lock: err=%v, want it to wait until the deadline", err)
	}
	if !strings.Contains(errOut.String(), "config set waits for it") {
		t.Fatalf("stderr does not say why config set waits: %q", errOut.String())
	}
	sameTree(t, "set under a held lock", before, snapshotTree(t, dir))
}

// TestConfigTargetRefusesAChangeMeanwhile covers B7 and KTR112 point 7: an
// editor saving between readSnapshot and writeConfigSet's pre-backup check
// goes through the production `config set --apply` path, is refused before any
// backup copy is written, and keeps the editor's save.
func TestConfigTargetRefusesAChangeMeanwhile(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	editedBeforeBackup := commentedUserConfig + "# saved by an editor before backup\n"

	origLock := acquireConfigSetLock
	acquireConfigSetLock = func(ctx context.Context, opts Options, stderr io.Writer) (func(), error) {
		release, err := origLock(ctx, opts, stderr)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(userFile, []byte(editedBeforeBackup), 0o600); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
	t.Cleanup(func() { acquireConfigSetLock = origLock })

	r := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply")
	if ExitCodeFor(r.err) != contract.ExitRefused || !errors.Is(r.err, errConfigChanged) {
		t.Fatalf("changed file through production path: err=%v, want refusal with errConfigChanged", r.err)
	}
	got, err := os.ReadFile(userFile) //nolint:gosec // test temp file
	if err != nil || string(got) != editedBeforeBackup {
		t.Fatalf("user.toml = %q (err=%v), want editor save preserved", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "user.toml"+configKeptInfix) {
			t.Fatalf("pre-backup check did not stop before keepCopy: unexpected backup %s", entry.Name())
		}
	}
}

// TestConfigTargetKeepsEveryCopy shows that a second copy in the same second
// gets its own name and the first stays.
func TestConfigTargetKeepsEveryCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(path, []byte("a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target, err := resolveConfigTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 26, 13, 5, 1, 0, time.UTC)
	first, err := target.keepCopy([]byte("first\n"), at)
	if err != nil {
		t.Fatal(err)
	}
	second, err := target.keepCopy([]byte("second\n"), at)
	if err != nil {
		t.Fatal(err)
	}
	if second != first+"-2" {
		t.Fatalf("second copy %q, want %q", second, first+"-2")
	}
	for name, want := range map[string]string{first: "first\n", second: "second\n"} {
		got, err := os.ReadFile(name) //nolint:gosec // test temp file
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q (err=%v), want %q", name, got, err, want)
		}
	}
	if want := fmt.Sprintf("user.toml%s20261226T130501Z", configKeptInfix); filepath.Base(first) != want {
		t.Fatalf("copy name %q, want %q", filepath.Base(first), want)
	}
}

// TestConfigSetRefusesPathThatNamesAFolder shows that a path written as a
// folder never leads to the file of the same name.
func TestConfigSetRefusesPathThatNamesAFolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, dir)
	for _, end := range []string{"/", "//", "/."} {
		r := executeConfigApply(t, t.TempDir(), "config", "set", "backup.retention_days", "60", "--user-config", userFile+end, "--apply")
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Errorf("user.toml%s: err=%v, want a refusal", end, r.err)
		}
	}
	sameTree(t, "refused set", before, snapshotTree(t, dir))
}

// TestConfigTargetMakesNoFolderThroughALink shows that a link put in the place
// of a missing folder before publication gets no folder made behind it.
func TestConfigTargetMakesNoFolderThroughALink(t *testing.T) {
	t.Parallel()
	base, outside := t.TempDir(), t.TempDir()
	target, err := resolveConfigTarget(filepath.Join(base, "a", "b", "user.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "a")); err != nil {
		t.Fatal(err)
	}
	if err := target.publishSnapshot(configSnapshot{}, []byte("a = 1\n"), 0o600); ExitCodeFor(err) != contract.ExitRefused {
		t.Errorf("err=%v, want a refusal", err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("folder behind the link holds %v (err=%v), want nothing", entries, err)
	}
	if err := os.Remove(filepath.Join(base, "a")); err != nil {
		t.Fatal(err)
	}
	if err := target.publishSnapshot(configSnapshot{}, []byte("a = 1\n"), 0o600); err != nil {
		t.Fatalf("missing folders without a link: %v", err)
	}
}

// TestConfigTargetCopyInheritsNoAccessList shows that the copy stays
// owner-only in a folder on a Mac that gives each new file an access list.
func TestConfigTargetCopyInheritsNoAccessList(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("chmod +a is a command of macOS")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(path, []byte("a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow read,file_inherit", dir).CombinedOutput(); err != nil { //nolint:gosec // fixed /bin/chmod on a test temp folder
		t.Fatalf("chmod +a: %v: %s", err, out)
	}
	target, err := resolveConfigTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := target.keepCopy([]byte("a = 1\n"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(kept) //nolint:gosec // test temp file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	meta, err := engine.ReadFileMetadata(f)
	if err != nil || meta.ACL != nil {
		t.Fatalf("copy has the access list %+v (err=%v), want none", meta.ACL, err)
	}
}

// TestConfigTargetNamesOnlyACompleteCopy shows that a stop before the copy is
// complete leaves no file with the name of a copy, and that an error there
// leaves nothing at all.
func TestConfigTargetNamesOnlyACompleteCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(path, []byte("a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target, err := resolveConfigTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	errStop := errors.New("stopped before the name")
	stopped := map[string]string{}
	target.beforeKeptName = func() error {
		stopped = snapshotTree(t, dir)
		return errStop
	}
	if _, err := target.keepCopy([]byte("a = 1\n"), time.Now()); !errors.Is(err, errStop) {
		t.Errorf("err=%v, want the stop", err)
	}
	complete := 0
	for name, entry := range stopped {
		if strings.HasPrefix(filepath.Base(name), "user.toml"+configKeptInfix) {
			t.Errorf("at the stop, %s is there with %q", filepath.Base(name), entry)
		}
		if name != path && strings.HasSuffix(entry, " a = 1\n") {
			complete++
		}
	}
	if complete != 1 {
		t.Errorf("at the stop, the folder holds %v, want one complete copy without its name", stopped)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("after the error the folder holds %v (err=%v), want only user.toml", entries, err)
	}
}

// TestConfigSetUpdatesAFileWithALongName shows that the unfinished copy needs
// no longer name than the copy itself, up to the longest name whose copy fits
// into 255 bytes.
func TestConfigSetUpdatesAFileWithALongName(t *testing.T) {
	t.Parallel()
	for _, size := range []int{210, 227} {
		dir := t.TempDir()
		userFile := filepath.Join(dir, strings.Repeat("a", size-len(".toml"))+".toml")
		if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		r := executeConfigApply(t, t.TempDir(), "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply")
		if r.err != nil {
			t.Errorf("name of %d bytes: %v", size, r.err)
			continue
		}
		copies, err := filepath.Glob(userFile + configKeptInfix + "*")
		if err != nil || len(copies) != 1 {
			t.Errorf("name of %d bytes: copies %v (err=%v), want one", size, copies, err)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
			t.Errorf("name of %d bytes: folder holds %v (err=%v), want the file and its copy", size, entries, err)
		}
	}
}

// TestConfigSetReportsKeptCopyWhenReplaceFails covers Point 9: once the backup
// copy is durable, a replacement error still names the exact path of the copy.
func TestConfigSetReportsKeptCopyWhenReplaceFails(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	// The real publisher runs and renames the new file into place; only then
	// does the step fail, as a sync after the rename can.
	origPublisher := publishConfigSetFile
	publishConfigSetFile = func(target configTarget, snap configSnapshot, rendered []byte, perm fs.FileMode) error {
		if err := origPublisher(target, snap, rendered, perm); err != nil {
			return err
		}
		return errors.New("simulated sync failure after rename")
	}
	t.Cleanup(func() { publishConfigSetFile = origPublisher })

	r := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply")
	if r.err == nil {
		t.Fatalf("expected error when replacement fails, got nil (stdout=%q)", r.stdout)
	}
	if !strings.Contains(r.err.Error(), "simulated sync failure after rename") {
		t.Fatalf("error %q is not the failure after the rename", r.err.Error())
	}
	published, err := os.ReadFile(userFile) //nolint:gosec // test temp file
	if err != nil || !strings.Contains(string(published), "retention_days = 60") {
		t.Fatalf("user.toml = %q (err=%v), want the rename to have published the new value", published, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var keptPath string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "user.toml"+configKeptInfix) {
			keptPath = filepath.Join(dir, entry.Name())
			break
		}
	}
	if keptPath == "" {
		t.Fatalf("expected backup copy beside %s, found %v", userFile, entries)
	}
	if !strings.Contains(r.err.Error(), keptPath) {
		t.Fatalf("error %q does not name kept copy %q", r.err.Error(), keptPath)
	}
	if !strings.Contains(r.stderr, keptPath) {
		t.Fatalf("stderr %q does not name kept copy %q", r.stderr, keptPath)
	}
}

// TestConfigSetRefusesEditSavedDuringBackup covers Point 7b: an edit saved
// while keepCopy is writing the backup is caught at publication and never
// overwritten.
func TestConfigSetRefusesEditSavedDuringBackup(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	editedDuringBackup := commentedUserConfig + "# saved while backup ran\n"

	origKeep := keepConfigSetCopy
	keepConfigSetCopy = func(target configTarget, old []byte, now time.Time) (string, error) {
		kept, err := origKeep(target, old, now)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(userFile, []byte(editedDuringBackup), 0o600); err != nil {
			return kept, err
		}
		return kept, nil
	}
	t.Cleanup(func() { keepConfigSetCopy = origKeep })

	r := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply")
	if ExitCodeFor(r.err) != contract.ExitRefused || !errors.Is(r.err, errConfigChanged) {
		t.Fatalf("save during backup: err=%v, want refusal with errConfigChanged", r.err)
	}
	got, err := os.ReadFile(userFile) //nolint:gosec // test temp file
	if err != nil || string(got) != editedDuringBackup {
		t.Fatalf("user.toml = %q (err=%v), want edit saved during backup preserved", got, err)
	}
}

// TestConfigSetNewFileUsesNoClobber covers Point 7b: if an absent settings
// file appears after the last check, right before the rename, only the
// no-clobber rename keeps it; config set refuses without overwriting it.
func TestConfigSetNewFileUsesNoClobber(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	appeared := "# created concurrently\n[backup]\nretention_days = 15\n"

	origPublisher := publishConfigSetFile
	publishConfigSetFile = func(target configTarget, snap configSnapshot, rendered []byte, perm fs.FileMode) error {
		target.afterLastCheck = func() {
			if err := os.WriteFile(userFile, []byte(appeared), 0o600); err != nil {
				t.Error(err)
			}
		}
		return origPublisher(target, snap, rendered, perm)
	}
	t.Cleanup(func() { publishConfigSetFile = origPublisher })

	r := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply")
	if ExitCodeFor(r.err) != contract.ExitRefused || !errors.Is(r.err, errConfigChanged) {
		t.Fatalf("appeared new file: err=%v, want refusal with errConfigChanged", r.err)
	}
	got, err := os.ReadFile(userFile) //nolint:gosec // test temp file
	if err != nil || string(got) != appeared {
		t.Fatalf("user.toml = %q (err=%v), want concurrently created file preserved", got, err)
	}
}

// TestConfigSetPreservesModeAndXattr covers final point 4: replacing an
// existing settings file preserves its mode and extended attributes (while
// keeping the backup copy owner-only 0600).
func TestConfigSetPreservesModeAndXattr(t *testing.T) {
	t.Parallel()
	dir, home := t.TempDir(), t.TempDir()
	userFile := filepath.Join(dir, "user.toml")
	if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o640); err != nil { //nolint:gosec // the test checks that a group-readable mode is kept
		t.Fatal(err)
	}
	if err := os.Chmod(userFile, 0o640); err != nil { //nolint:gosec // the test checks that a group-readable mode is kept
		t.Fatal(err)
	}
	const attrName = "user.wskit_config_set_keep"
	wantAttr := []byte("keep-attr-value")
	xattrErr := unix.Setxattr(userFile, attrName, wantAttr, 0)
	xattrSupported := xattrErr == nil
	if xattrErr != nil && !errors.Is(xattrErr, unix.ENOTSUP) && !errors.Is(xattrErr, unix.EOPNOTSUPP) && !errors.Is(xattrErr, unix.ENOSYS) {
		t.Fatalf("setxattr: %v", xattrErr)
	}

	r := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply", "--json")
	if r.err != nil {
		t.Fatalf("apply failed: err=%v stderr=%q", r.err, r.stderr)
	}
	info, err := os.Stat(userFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("replaced file mode = %04o, want 0640 preserved", info.Mode().Perm())
	}
	if xattrSupported {
		buf := make([]byte, 64)
		n, err := unix.Getxattr(userFile, attrName, buf)
		if err != nil {
			t.Fatalf("xattr %s lost after config set: %v", attrName, err)
		}
		if string(buf[:n]) != string(wantAttr) {
			t.Fatalf("xattr %s = %q, want %q", attrName, buf[:n], wantAttr)
		}
	}
}

// TestConfigSetRefusesMetadataAndCtimeChangeBeforeRename covers KTR112 point 5:
// a change to ctime, extended attributes, or ACLs between read and rename is
// refused through the production path, and a system that reports no ctime
// falls back to comparing the attributes themselves.
func TestConfigSetRefusesMetadataAndCtimeChangeBeforeRename(t *testing.T) {
	t.Run("xattr change during backup stops production config set", func(t *testing.T) {
		dir, home := t.TempDir(), t.TempDir()
		userFile := filepath.Join(dir, "user.toml")
		if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		const attrName = "user.wskit_config_race"
		if err := unix.Setxattr(userFile, attrName, []byte("before"), 0); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) {
				t.Skipf("xattrs unsupported on %s: %v", dir, err)
			}
			t.Fatalf("setxattr initial: %v", err)
		}

		origKeep := keepConfigSetCopy
		keepConfigSetCopy = func(target configTarget, old []byte, now time.Time) (string, error) {
			kept, err := origKeep(target, old, now)
			if err != nil {
				return "", err
			}
			if xerr := unix.Setxattr(userFile, attrName, []byte("after"), 0); xerr != nil {
				return kept, xerr
			}
			return kept, nil
		}
		t.Cleanup(func() { keepConfigSetCopy = origKeep })

		r := executeConfigApply(t, home, "config", "set", "backup.retention_days", "60", "--user-config", userFile, "--apply")
		if ExitCodeFor(r.err) != contract.ExitRefused || !errors.Is(r.err, errConfigChanged) {
			t.Fatalf("xattr change during backup: err=%v, want refusal with errConfigChanged", r.err)
		}
		got, err := os.ReadFile(userFile) //nolint:gosec // test temp file
		if err != nil || string(got) != commentedUserConfig {
			t.Fatalf("user.toml = %q (err=%v), want original content preserved", got, err)
		}
		buf := make([]byte, 64)
		n, err := unix.Getxattr(userFile, attrName, buf)
		if err != nil || string(buf[:n]) != "after" {
			t.Fatalf("xattr %s = (%q, %v), want %q preserved", attrName, string(buf[:n]), err, "after")
		}
	})

	t.Run("ctime change alone and no-ctime attribute fallback", func(t *testing.T) {
		dir := t.TempDir()
		userFile := filepath.Join(dir, "user.toml")
		if err := os.WriteFile(userFile, []byte(commentedUserConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		target, err := resolveConfigTarget(userFile)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		target.statCtime = func(_ unix.Stat_t) (int64, int64, bool) {
			calls++
			return 1700000000, int64(calls), true
		}
		snap, err := target.readSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		if err := target.checkUnchangedSnapshot(snap); !errors.Is(err, errConfigChanged) {
			t.Fatalf("ctime-only change: err=%v, want errConfigChanged", err)
		}

		// When the system gives no ctime (ok=false), comparing attributes
		// catches an extended-attribute change without relying on ctime.
		const attrName = "user.wskit_no_ctime"
		if err := unix.Setxattr(userFile, attrName, []byte("v1"), 0); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) {
				t.Skipf("xattrs unsupported on %s: %v", dir, err)
			}
			t.Fatalf("setxattr initial: %v", err)
		}
		target.statCtime = func(_ unix.Stat_t) (int64, int64, bool) {
			return 0, 0, false
		}
		noCtimeSnap, err := target.readSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		if noCtimeSnap.hasCtime {
			t.Fatalf("expected hasCtime=false when system reports no ctime")
		}
		if err := unix.Setxattr(userFile, attrName, []byte("v2"), 0); err != nil {
			t.Fatalf("setxattr update: %v", err)
		}
		if err := target.checkUnchangedSnapshot(noCtimeSnap); !errors.Is(err, errConfigChanged) {
			t.Fatalf("xattr change without ctime: err=%v, want errConfigChanged", err)
		}
	})
}
