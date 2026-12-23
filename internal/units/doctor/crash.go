package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Constants for the read-only Linux /var/crash doctor health check.
//
// Crash collection through Ubuntu apport must stay enabled so genuine OS,
// desktop, and runtime crashes are captured for diagnosis rather than silently
// lost. This check keeps apport enabled and instead alerts whenever any
// *.crash report accumulates in /var/crash.
const (
	// DefaultCrashDir is the Ubuntu apport crash report directory.
	DefaultCrashDir = "/var/crash"
	// CheckCrashReportsName is the contract.CheckName reported by this check.
	CheckCrashReportsName contract.CheckName = "doctor.var_crash"
	// ApportPolicyNote documents why crash collection stays enabled.
	ApportPolicyNote = "keep apport enabled so genuine OS and runtime crashes stay captured for diagnosis"

	crashFileSuffix = ".crash"
	crashLinuxOS    = "linux"
)

// CrashCheckStatus classifies the outcome of CheckCrashReports.
type CrashCheckStatus string

// Outcomes for CheckCrashReports.
const (
	// CrashStatusOK means /var/crash was scanned on Linux and contained no *.crash files.
	CrashStatusOK CrashCheckStatus = "ok"
	// CrashStatusAlarm means one or more *.crash files were found in /var/crash.
	CrashStatusAlarm CrashCheckStatus = "alarm"
	// CrashStatusSkipped means the check is not applicable (non-Linux or missing directory).
	CrashStatusSkipped CrashCheckStatus = "skipped"
)

// CrashCheckOptions configures CheckCrashReports. Zero values inspect
// DefaultCrashDir on runtime.GOOS.
type CrashCheckOptions struct {
	// OS overrides runtime.GOOS for cross-OS testing; empty uses runtime.GOOS.
	OS string
	// Dir overrides DefaultCrashDir for testing; empty uses DefaultCrashDir.
	Dir string
}

// CrashCheckReport holds the read-only result of scanning /var/crash for
// *.crash files.
type CrashCheckReport struct {
	Dir               string
	Status            CrashCheckStatus
	CrashFiles        []string
	ApportKeptEnabled bool
	Detail            string
}

// ToCheckResult converts r into a contract.CheckResult suitable for doctor
// unit verification output.
func (r CrashCheckReport) ToCheckResult() contract.CheckResult {
	return contract.CheckResult{
		Name:   CheckCrashReportsName,
		OK:     r.Status != CrashStatusAlarm,
		Detail: r.Detail,
	}
}

// CheckCrashReports performs a strictly read-only scan of the Linux crash
// report directory (DefaultCrashDir by default) for any *.crash files.
//
// It never disables apport, never opens crash file contents (avoiding core
// dump or secret exposure), and never removes or modifies files. Non-Linux
// hosts and hosts without /var/crash return CrashStatusSkipped.
func CheckCrashReports(ctx context.Context, opts CrashCheckOptions) (CrashCheckReport, error) {
	if err := ctx.Err(); err != nil {
		return CrashCheckReport{}, fmt.Errorf("check crash reports: %w", err)
	}
	osName := opts.OS
	if osName == "" {
		osName = runtime.GOOS
	}
	dir := opts.Dir
	if dir == "" {
		dir = DefaultCrashDir
	}
	if osName != crashLinuxOS {
		return CrashCheckReport{
			Dir:               dir,
			Status:            CrashStatusSkipped,
			ApportKeptEnabled: true,
			Detail:            fmt.Sprintf("skipped on %s: %s check applies only on Linux", osName, dir),
		}, nil
	}

	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return CrashCheckReport{
			Dir:               dir,
			Status:            CrashStatusSkipped,
			ApportKeptEnabled: true,
			Detail:            fmt.Sprintf("skipped: %s does not exist (%s)", dir, ApportPolicyNote),
		}, nil
	}
	if err != nil {
		return CrashCheckReport{}, fmt.Errorf("lstat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return CrashCheckReport{}, fmt.Errorf("crash directory %s is not a directory", dir)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return CrashCheckReport{}, fmt.Errorf("read %s: %w", dir, err)
	}

	var crashFiles []string
	for _, entry := range entries {
		name := entry.Name()
		if len(name) <= len(crashFileSuffix) || !strings.HasSuffix(name, crashFileSuffix) {
			continue
		}
		entryPath := filepath.Join(dir, name)
		entryInfo, lerr := os.Lstat(entryPath)
		if errors.Is(lerr, fs.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return CrashCheckReport{}, fmt.Errorf("lstat %s: %w", entryPath, lerr)
		}
		if !entryInfo.Mode().IsRegular() {
			continue
		}
		crashFiles = append(crashFiles, name)
	}
	slices.Sort(crashFiles)

	if len(crashFiles) == 0 {
		return CrashCheckReport{
			Dir:               dir,
			Status:            CrashStatusOK,
			ApportKeptEnabled: true,
			Detail:            fmt.Sprintf("no *.crash files in %s (%s)", dir, ApportPolicyNote),
		}, nil
	}

	quoted := make([]string, len(crashFiles))
	for i, name := range crashFiles {
		quoted[i] = strconv.Quote(name)
	}

	return CrashCheckReport{
		Dir:               dir,
		Status:            CrashStatusAlarm,
		CrashFiles:        crashFiles,
		ApportKeptEnabled: true,
		Detail: fmt.Sprintf(
			"ALARM: found %d crash report(s) in %s: %s; triage and clear the backlog (%s)",
			len(crashFiles), dir, strings.Join(quoted, ", "), ApportPolicyNote,
		),
	}, nil
}
