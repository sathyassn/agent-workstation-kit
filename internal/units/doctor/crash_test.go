package doctor_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
)

func TestCheckCrashReportsEmptyDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	rep, err := doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{
		OS:  "linux",
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("CheckCrashReports: %v", err)
	}
	if rep.Status != doctor.CrashStatusOK {
		t.Fatalf("Status = %q, want %q", rep.Status, doctor.CrashStatusOK)
	}
	if len(rep.CrashFiles) != 0 {
		t.Fatalf("CrashFiles = %v, want empty", rep.CrashFiles)
	}
	if !rep.ApportKeptEnabled {
		t.Fatal("ApportKeptEnabled = false, want true")
	}
	cr := rep.ToCheckResult()
	if !cr.OK || cr.Name != doctor.CheckCrashReportsName {
		t.Fatalf("ToCheckResult = %+v, want OK=true and name %q", cr, doctor.CheckCrashReportsName)
	}
}

func TestCheckCrashReportsPopulatedWithCrashFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := []string{
		"_usr_bin_python3.1000.crash",
		"_usr_libexec_gsd-power.1000.crash",
	}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("ProblemType: Crash\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	rep, err := doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{
		OS:  "linux",
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("CheckCrashReports: %v", err)
	}
	if rep.Status != doctor.CrashStatusAlarm {
		t.Fatalf("Status = %q, want %q", rep.Status, doctor.CrashStatusAlarm)
	}
	want := slices.Clone(files)
	slices.Sort(want)
	if !slices.Equal(rep.CrashFiles, want) {
		t.Fatalf("CrashFiles = %v, want %v", rep.CrashFiles, want)
	}
	for _, name := range want {
		if !strings.Contains(rep.Detail, name) {
			t.Errorf("Detail %q does not name crash file %q", rep.Detail, name)
		}
	}
	if !strings.Contains(strings.ToLower(rep.Detail), "apport") {
		t.Errorf("Detail %q should remind operator to keep apport enabled", rep.Detail)
	}
	cr := rep.ToCheckResult()
	if cr.OK {
		t.Fatalf("ToCheckResult.OK = true, want false on alarm")
	}

	// Verify read-only: crash files remain untouched on disk.
	for _, name := range want {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("crash file %q missing after read-only check: %v", name, err)
		}
	}
}

func TestCheckCrashReportsIgnoresNonCrashFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	nonCrash := []string{
		"_usr_bin_python3.1000.upload",
		"_usr_bin_python3.1000.uploaded",
		".lock",
		"README.txt",
		".crash",
	}
	for _, name := range nonCrash {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("meta\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	// A subdirectory ending in .crash must also be ignored.
	if err := os.Mkdir(filepath.Join(dir, "subdir.crash"), 0o700); err != nil {
		t.Fatalf("mkdir subdir.crash: %v", err)
	}

	rep, err := doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{
		OS:  "linux",
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("CheckCrashReports: %v", err)
	}
	if rep.Status != doctor.CrashStatusOK || len(rep.CrashFiles) != 0 {
		t.Fatalf("got Status=%q CrashFiles=%v, want OK and empty", rep.Status, rep.CrashFiles)
	}

	// Adding one real .crash file alongside non-.crash files must report only the .crash file.
	const realCrash = "_usr_bin_tool.1000.crash"
	if err := os.WriteFile(filepath.Join(dir, realCrash), []byte("ProblemType: Crash\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", realCrash, err)
	}
	rep, err = doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{
		OS:  "linux",
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("CheckCrashReports mixed: %v", err)
	}
	if rep.Status != doctor.CrashStatusAlarm || !slices.Equal(rep.CrashFiles, []string{realCrash}) {
		t.Fatalf("mixed dir got Status=%q CrashFiles=%v, want Alarm [%s]", rep.Status, rep.CrashFiles, realCrash)
	}
}

func TestCheckCrashReportsMissingDirSkips(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "does-not-exist")
	rep, err := doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{
		OS:  "linux",
		Dir: missing,
	})
	if err != nil {
		t.Fatalf("CheckCrashReports missing dir: %v", err)
	}
	if rep.Status != doctor.CrashStatusSkipped {
		t.Fatalf("Status = %q, want %q", rep.Status, doctor.CrashStatusSkipped)
	}
	if !rep.ToCheckResult().OK {
		t.Fatal("skipped check should report OK=true")
	}
}

func TestCheckCrashReportsNonLinuxSkips(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.crash"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write sample.crash: %v", err)
	}

	rep, err := doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{
		OS:  "darwin",
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("CheckCrashReports darwin: %v", err)
	}
	if rep.Status != doctor.CrashStatusSkipped {
		t.Fatalf("Status = %q, want %q", rep.Status, doctor.CrashStatusSkipped)
	}
	if len(rep.CrashFiles) != 0 {
		t.Fatalf("CrashFiles = %v, want empty on non-Linux", rep.CrashFiles)
	}
	if !rep.ToCheckResult().OK {
		t.Fatal("non-Linux skipped check should report OK=true")
	}

	// Default Dir resolves to /var/crash and still skips cleanly on non-Linux.
	repDefault, err := doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{OS: "darwin"})
	if err != nil {
		t.Fatalf("CheckCrashReports darwin default dir: %v", err)
	}
	if repDefault.Status != doctor.CrashStatusSkipped || repDefault.Dir != doctor.DefaultCrashDir {
		t.Fatalf("default darwin report = %+v, want Skipped on %s", repDefault, doctor.DefaultCrashDir)
	}
}

func TestCheckCrashReportsCancelledContextAndNonDirFailClosed(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := doctor.CheckCrashReports(ctx, doctor.CrashCheckOptions{OS: "linux", Dir: t.TempDir()}); err == nil {
		t.Fatal("cancelled context returned nil error, want context error")
	}

	filePath := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{OS: "linux", Dir: filePath}); err == nil {
		t.Fatal("non-directory crash path returned nil error, want error")
	}
}

func TestCheckCrashReportsFiltersSpecialFilesAndQuotesNames(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// Create a FIFO and a symlink ending in .crash; both must be ignored.
	fifoPath := filepath.Join(dir, "fifo.crash")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifoPath, err)
	}
	targetFile := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(targetFile, []byte("not a crash\n"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(targetFile, filepath.Join(dir, "symlink.crash")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// Create regular .crash files containing a comma and a newline.
	commaName := "a, b.crash"
	newlineName := "line1\nline2.crash"
	for _, name := range []string{commaName, newlineName} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("ProblemType: Crash\n"), 0o600); err != nil {
			t.Fatalf("write %q: %v", name, err)
		}
	}

	rep, err := doctor.CheckCrashReports(context.Background(), doctor.CrashCheckOptions{
		OS:  "linux",
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("CheckCrashReports: %v", err)
	}
	if rep.Status != doctor.CrashStatusAlarm {
		t.Fatalf("Status = %q, want %q", rep.Status, doctor.CrashStatusAlarm)
	}

	want := []string{commaName, newlineName}
	slices.Sort(want)
	if !slices.Equal(rep.CrashFiles, want) {
		t.Fatalf("CrashFiles = %q, want %q", rep.CrashFiles, want)
	}
	if strings.ContainsAny(rep.Detail, "\r\n") {
		t.Fatalf("Detail must stay on one line, got %q", rep.Detail)
	}
	for _, name := range want {
		quoted := strconv.Quote(name)
		if strings.Count(rep.Detail, quoted) != 1 {
			t.Errorf("Detail %q should list quoted report %s once", rep.Detail, quoted)
		}
	}
	if strings.Contains(rep.Detail, "fifo.crash") || strings.Contains(rep.Detail, "symlink.crash") {
		t.Errorf("Detail %q must not list non-regular entries", rep.Detail)
	}
}
