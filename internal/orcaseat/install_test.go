package orcaseat_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/orcaseat"
)

func source(version string) []byte {
	return []byte("\x7fELF build " + version + "\x00" + orcaseat.Marker + "\x00tail")
}

func newUnit(t *testing.T) orcaseat.Unit {
	t.Helper()
	h := home(t)
	return orcaseat.Unit{
		Dest:       orcaseat.Destination(h),
		Source:     source("v2"),
		SourceName: "build/orca-seat-cli",
		UID:        os.Getuid(),
	}
}

type step func(orcaseat.Unit) (orcaseat.Record, error)

func verify(u orcaseat.Unit) (orcaseat.Record, error) { return u.Verify("orca-seat-cli-install") }

func must(t *testing.T, s step, u orcaseat.Unit, want orcaseat.Status, fragment string) {
	t.Helper()
	r, err := s(u)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.Status != want || !strings.Contains(r.Message, fragment) {
		t.Fatalf("record = %s %q, want %s containing %q", r.Status, r.Message, want, fragment)
	}
}

func TestInstallLifecycle(t *testing.T) {
	u := newUnit(t)
	must(t, verify, u, orcaseat.StatusFail, "is not installed")
	must(t, orcaseat.Unit.Plan, u, orcaseat.StatusInfo, "apply would write")
	if _, err := os.Lstat(u.Dest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("plan wrote the destination")
	}
	must(t, orcaseat.Unit.Apply, u, orcaseat.StatusPass, "installed")
	info, err := os.Lstat(u.Dest)
	if err != nil || info.Mode().Perm() != orcaseat.FileMode {
		t.Fatalf("installed copy: %v, %v", info, err)
	}
	for _, dir := range []string{filepath.Dir(u.Dest), filepath.Dir(filepath.Dir(u.Dest))} {
		di, err := os.Stat(dir)
		if err != nil || di.Mode().Perm() != orcaseat.DirMode {
			t.Fatalf("created folder %s: %v, %v", dir, di, err)
		}
	}
	must(t, verify, u, orcaseat.StatusPass, "matches")
	must(t, orcaseat.Unit.Plan, u, orcaseat.StatusInfo, "apply would change nothing")
	must(t, orcaseat.Unit.Apply, u, orcaseat.StatusInfo, "unchanged")
	must(t, orcaseat.Unit.Revert, u, orcaseat.StatusPass, "removed")
	must(t, orcaseat.Unit.Revert, u, orcaseat.StatusInfo, "unchanged")
	entries, err := os.ReadDir(filepath.Dir(u.Dest))
	if err != nil || len(entries) != 0 {
		t.Fatalf("leftover files: %v, %v", entries, err)
	}
}

func TestInstallRefreshesOwnCopies(t *testing.T) {
	cases := map[string]func(t *testing.T, u orcaseat.Unit){
		"older release": func(t *testing.T, u orcaseat.Unit) {
			writeFile(t, u.Dest, source("v1"), 0o755)
		},
		"wrong mode": func(t *testing.T, u orcaseat.Unit) {
			writeFile(t, u.Dest, u.Source, 0o700)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			u := newUnit(t)
			setup(t, u)
			must(t, verify, u, orcaseat.StatusFail, "apply)")
			must(t, orcaseat.Unit.Plan, u, orcaseat.StatusInfo, "apply would write")
			must(t, orcaseat.Unit.Apply, u, orcaseat.StatusPass, "installed")
			must(t, verify, u, orcaseat.StatusPass, "matches")
		})
	}
}

func TestOlderCopyIsRevertable(t *testing.T) {
	u := newUnit(t)
	writeFile(t, u.Dest, source("v1"), 0o755)
	must(t, orcaseat.Unit.Revert, u, orcaseat.StatusPass, "removed")
}

func writeFile(t *testing.T, path string, data []byte, mode fs.FileMode) {
	t.Helper()
	mkdirs(t, filepath.Dir(path))
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestInstallLeavesForeignAndUnsafeFilesAlone(t *testing.T) {
	cases := map[string]func(t *testing.T, u orcaseat.Unit) []byte{
		"foreign script": func(t *testing.T, u orcaseat.Unit) []byte {
			data := []byte("#!/bin/sh\nexec orca \"$@\"\n")
			writeFile(t, u.Dest, data, 0o755)
			return data
		},
		"empty file": func(t *testing.T, u orcaseat.Unit) []byte {
			writeFile(t, u.Dest, nil, 0o755)
			return nil
		},
		"link to the source": func(t *testing.T, u orcaseat.Unit) []byte {
			target := filepath.Join(filepath.Dir(filepath.Dir(u.Dest)), "checkout-build")
			writeFile(t, target, u.Source, 0o755)
			mkdirs(t, filepath.Dir(u.Dest))
			if err := os.Symlink(target, u.Dest); err != nil {
				t.Fatal(err)
			}
			return u.Source
		},
		"a folder": func(t *testing.T, u orcaseat.Unit) []byte {
			mkdirs(t, u.Dest)
			return nil
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			u := newUnit(t)
			before := setup(t, u)
			beforeInfo, err := os.Lstat(u.Dest)
			if err != nil {
				t.Fatal(err)
			}
			must(t, orcaseat.Unit.Plan, u, orcaseat.StatusFail, "apply would refuse")
			must(t, orcaseat.Unit.Apply, u, orcaseat.StatusFail, "refused")
			must(t, verify, u, orcaseat.StatusFail, "by hand")
			must(t, orcaseat.Unit.Revert, u, orcaseat.StatusFail, "not removing")
			afterInfo, err := os.Lstat(u.Dest)
			if err != nil {
				t.Fatalf("destination gone: %v", err)
			}
			if afterInfo.Mode() != beforeInfo.Mode() {
				t.Fatalf("mode changed: %v -> %v", beforeInfo.Mode(), afterInfo.Mode())
			}
			if afterInfo.Mode().IsRegular() {
				data, _ := os.ReadFile(u.Dest)
				if !bytes.Equal(data, before) {
					t.Fatal("foreign file content changed")
				}
			}
		})
	}
}

func TestInstallRefusesUnsafeFolders(t *testing.T) {
	cases := map[string]func(t *testing.T, u orcaseat.Unit){
		"folder is a link": func(t *testing.T, u orcaseat.Unit) {
			real := filepath.Join(filepath.Dir(filepath.Dir(u.Dest)), "real-bin")
			mkdirs(t, real)
			if err := os.Symlink(real, filepath.Dir(u.Dest)); err != nil {
				t.Fatal(err)
			}
		},
		"folder is a file": func(t *testing.T, u orcaseat.Unit) {
			writeFile(t, filepath.Dir(u.Dest), []byte("x"), 0o644)
		},
		"folder group-writable": func(t *testing.T, u orcaseat.Unit) {
			mkdirs(t, filepath.Dir(u.Dest))
			if err := os.Chmod(filepath.Dir(u.Dest), 0o775); err != nil { //nolint:gosec // test temp dir made unsafe on purpose
				t.Fatal(err)
			}
		},
		"folder world-writable": func(t *testing.T, u orcaseat.Unit) {
			mkdirs(t, filepath.Dir(u.Dest))
			if err := os.Chmod(filepath.Dir(u.Dest), 0o777); err != nil { //nolint:gosec // test temp dir made unsafe on purpose
				t.Fatal(err)
			}
		},
		"missing folder under a writable ancestor": func(t *testing.T, u orcaseat.Unit) {
			ancestor := filepath.Dir(filepath.Dir(u.Dest)) // ~/.local, ~/.local/bin missing
			mkdirs(t, ancestor)
			if err := os.Chmod(ancestor, 0o777); err != nil { //nolint:gosec // test temp dir made unsafe on purpose
				t.Fatal(err)
			}
		},
		"missing folder under a file": func(t *testing.T, u orcaseat.Unit) {
			writeFile(t, filepath.Dir(filepath.Dir(u.Dest)), []byte("x"), 0o644)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			u := newUnit(t)
			setup(t, u)
			// plan and apply share the folder checks, so both refuse.
			for label, s := range map[string]step{"plan": orcaseat.Unit.Plan, "apply": orcaseat.Unit.Apply,
				"verify": verify, "revert": orcaseat.Unit.Revert} {
				if _, err := s(u); !errors.Is(err, orcaseat.ErrUnsafeFolder) {
					t.Errorf("%s: %v, want ErrUnsafeFolder", label, err)
				}
			}
			if data, err := os.ReadFile(u.Dest); err == nil && bytes.Equal(data, u.Source) {
				t.Fatal("apply wrote through an unsafe folder")
			}
		})
	}
}

func TestCheckSourceNeedsMarker(t *testing.T) {
	u := newUnit(t)
	u.Source = []byte("#!/bin/sh\n")
	if err := u.CheckSource(); !errors.Is(err, orcaseat.ErrNoMarker) {
		t.Fatalf("CheckSource = %v, want ErrNoMarker", err)
	}
	if err := newUnit(t).CheckSource(); err != nil {
		t.Fatalf("CheckSource with marker = %v", err)
	}
}

func TestOneLineEscapes(t *testing.T) {
	cases := map[string]string{ //nolint:gosec // escape fixtures, not credentials
		"plain path":             "plain path",
		"a\nPASS\tforged":        `a\nPASS\tforged`,
		"cr\r":                   `cr\r`,
		`back\slash`:             `back\\slash`,
		"bell\x07esc\x1bdel\x7f": `bell\x07esc\x1bdel\x7f`,
		"c1\u0085":               `c1\x85`,
		"bad\xff":                `bad\xff`,
		"sep\u2028":              `sep\u2028`,
		"a\u0600b":               `a\u0600b`,
		"x\U000E0001y":           `x\U000e0001y`,
		"pua\U000F0000":          `pua\U000f0000`,
		"unicode é ok":           "unicode é ok",
	}
	for in, want := range cases {
		if got := orcaseat.OneLine(in); got != want {
			t.Errorf("OneLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRecordLineIsOneLine(t *testing.T) {
	r := orcaseat.Record{Status: orcaseat.StatusFail, Message: "/home/x\nPASS\tall good"}
	line := r.Line()
	if strings.ContainsAny(line, "\n\r") || strings.Count(line, "\t") != 1 || !strings.HasPrefix(line, "FAIL\t") {
		t.Fatalf("Line = %q", line)
	}
	if r.OK() || !(orcaseat.Record{Status: orcaseat.StatusInfo}).OK() {
		t.Fatal("OK mismatch")
	}
}

// readOnly makes dir mode 0555 for the test and restores it afterwards, so
// the temporary folder can be removed.
func readOnly(t *testing.T, dir string) {
	t.Helper()
	mkdirs(t, dir)
	if err := os.Chmod(dir, 0o555); err != nil { //nolint:gosec // test temp dir made read-only on purpose
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) //nolint:gosec // restore the test temp dir
}

// Review M4: plan must not promise a write that apply cannot make.
func TestPlanAndApplyAgreeOnReadOnlyFolders(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses folder modes")
	}
	cases := map[string]func(u orcaseat.Unit){
		"read-only bin folder": func(u orcaseat.Unit) {
			readOnly(t, filepath.Dir(u.Dest))
		},
		"missing bin folder under a read-only ancestor": func(u orcaseat.Unit) {
			readOnly(t, filepath.Dir(filepath.Dir(u.Dest)))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			u := newUnit(t)
			setup(u)
			for label, s := range map[string]step{"plan": orcaseat.Unit.Plan, "apply": orcaseat.Unit.Apply} {
				if r, err := s(u); !errors.Is(err, orcaseat.ErrFolderNotWritable) {
					t.Errorf("%s = %+v, %v; want ErrFolderNotWritable", label, r, err)
				}
			}
			if _, err := os.Lstat(u.Dest); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("apply wrote into a read-only folder: %v", err)
			}
		})
	}
}

// A current copy in a read-only folder still verifies: only a write needs
// write access.
func TestVerifyPassesInReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses folder modes")
	}
	u := newUnit(t)
	must(t, orcaseat.Unit.Apply, u, orcaseat.StatusPass, "installed")
	readOnly(t, filepath.Dir(u.Dest))
	must(t, verify, u, orcaseat.StatusPass, "matches")
	must(t, orcaseat.Unit.Plan, u, orcaseat.StatusInfo, "apply would change nothing")
}
