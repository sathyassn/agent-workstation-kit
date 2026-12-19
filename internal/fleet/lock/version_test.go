package lock

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// AC-1: Read returns the pinned version and refuses an empty file, more than
// one line, a link, or a value that is not a version.
func TestReadKitLock(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
		wantErr error
	}{
		{name: "final with newline", content: "1.0.0\n", want: "1.0.0"},
		{name: "prerelease with newline", content: "1.0.0-alpha.1\n", want: "1.0.0-alpha.1"},
		{name: "template python pin", content: "0.2.0-rc.7\n", want: "0.2.0-rc.7"},
		{name: "no trailing newline", content: "1.0.0-beta.2", want: "1.0.0-beta.2"},
		{name: "empty file", content: "", wantErr: ErrLockInvalid},
		{name: "only a newline", content: "\n", wantErr: ErrLockInvalid},
		{name: "two lines", content: "1.0.0\n1.0.1\n", wantErr: ErrLockInvalid},
		{name: "trailing blank line", content: "1.0.0\n\n", wantErr: ErrLockInvalid},
		{name: "leading blank line", content: "\n1.0.0\n", wantErr: ErrLockInvalid},
		{name: "not a version", content: "latest\n", wantErr: ErrInvalidVersion},
		{name: "v prefix", content: "v1.0.0\n", wantErr: ErrInvalidVersion},
		{name: "short form", content: "1.0\n", wantErr: ErrInvalidVersion},
		{name: "build metadata", content: "1.0.0+build.1\n", wantErr: ErrInvalidVersion},
		{name: "surrounding space", content: " 1.0.0\n", wantErr: ErrInvalidVersion},
		{name: "carriage return", content: "1.0.0\r\n", wantErr: ErrInvalidVersion},
		{name: "leading zero", content: "1.0.0-alpha.01\n", wantErr: ErrInvalidVersion},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, LockFileName), tc.content)
			got, err := Read(dir)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Read(%q) error = %v, want %v", tc.content, err, tc.wantErr)
				}
				if !errors.Is(err, ErrLockInvalid) {
					t.Fatalf("Read(%q) error = %v, want it to wrap %v", tc.content, err, ErrLockInvalid)
				}
				return
			}
			if err != nil {
				t.Fatalf("Read(%q) error = %v", tc.content, err)
			}
			if got != tc.want {
				t.Fatalf("Read(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}

func TestReadKitLockRefusesLinkAndMissing(t *testing.T) {
	t.Run("link", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(t.TempDir(), "elsewhere.lock")
		writeFile(t, target, "1.0.0\n")
		if err := os.Symlink(target, filepath.Join(dir, LockFileName)); err != nil {
			t.Fatal(err)
		}
		_, err := Read(dir)
		if !errors.Is(err, ErrNotRegular) || !errors.Is(err, ErrLockInvalid) {
			t.Fatalf("Read(link) error = %v, want %v and %v", err, ErrNotRegular, ErrLockInvalid)
		}
	})
	t.Run("directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, LockFileName), 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(dir); !errors.Is(err, ErrNotRegular) {
			t.Fatalf("Read(directory) error = %v, want %v", err, ErrNotRegular)
		}
	})
	t.Run("missing", func(t *testing.T) {
		if _, err := Read(t.TempDir()); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Read(missing) error = %v, want %v", err, fs.ErrNotExist)
		}
	})
	t.Run("oversized", func(t *testing.T) {
		dir := t.TempDir()
		big := make([]byte, maxLockBytes+1)
		for i := range big {
			big[i] = '1'
		}
		writeFile(t, filepath.Join(dir, LockFileName), string(big))
		if _, err := Read(dir); !errors.Is(err, ErrLockInvalid) {
			t.Fatalf("Read(oversized) error = %v, want %v", err, ErrLockInvalid)
		}
	})
}

// AC-4: the version rules. A downgrade, the same version, a release candidate
// to an older final, and an invalid version are each refused with a reason.
func TestCheckMove(t *testing.T) {
	tests := []struct {
		name    string
		from    string
		to      string
		wantErr error
	}{
		{name: "python line to first alpha", from: "0.2.0-rc.7", to: "1.0.0-alpha.1"},
		{name: "alpha to next alpha", from: "1.0.0-alpha.1", to: "1.0.0-alpha.2"},
		{name: "alpha to beta", from: "1.0.0-alpha.9", to: "1.0.0-beta.1"},
		{name: "rc to its final", from: "1.0.0-rc.2", to: "1.0.0"},
		{name: "final to patch", from: "1.0.0", to: "1.0.1"},
		{name: "final to next prerelease", from: "1.0.0", to: "1.1.0-alpha.1"},
		{name: "numeric prerelease order", from: "1.0.0-alpha.9", to: "1.0.0-alpha.10"},
		{name: "same version", from: "1.0.0-alpha.2", to: "1.0.0-alpha.2", wantErr: ErrSameVersion},
		{name: "same final", from: "1.0.0", to: "1.0.0", wantErr: ErrSameVersion},
		{name: "downgrade prerelease", from: "1.0.0-alpha.2", to: "1.0.0-alpha.1", wantErr: ErrDowngrade},
		{name: "downgrade final", from: "1.0.1", to: "1.0.0", wantErr: ErrDowngrade},
		{name: "final to its own prerelease", from: "1.0.0", to: "1.0.0-rc.9", wantErr: ErrDowngrade},
		{name: "rc to older final", from: "1.1.0-rc.1", to: "1.0.0", wantErr: ErrPrereleaseToOlderFinal},
		{name: "alpha to older final", from: "1.0.0-alpha.1", to: "0.9.0", wantErr: ErrPrereleaseToOlderFinal},
		{name: "target not semver", from: "1.0.0", to: "next", wantErr: ErrInvalidVersion},
		{name: "target with v prefix", from: "1.0.0", to: "v1.0.1", wantErr: ErrInvalidVersion},
		{name: "target short form", from: "1.0.0", to: "1.1", wantErr: ErrInvalidVersion},
		{name: "target empty", from: "1.0.0", to: "", wantErr: ErrInvalidVersion},
		{name: "current not semver", from: "old", to: "1.0.0", wantErr: ErrInvalidVersion},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckMove(tc.from, tc.to)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("CheckMove(%q, %q) = %v, want nil", tc.from, tc.to, err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CheckMove(%q, %q) = %v, want %v", tc.from, tc.to, err, tc.wantErr)
			}
			if err.Error() == tc.wantErr.Error() {
				t.Fatalf("CheckMove(%q, %q) = %q, want the versions named in the reason", tc.from, tc.to, err)
			}
		})
	}
}

// AC-4: each version refusal comes out of Plan too, before the verifier runs.
func TestPlanRefusesVersionMoves(t *testing.T) {
	tests := []struct {
		name    string
		from    string
		to      string
		wantErr error
	}{
		{name: "downgrade", from: "1.0.0-alpha.2", to: "1.0.0-alpha.1", wantErr: ErrDowngrade},
		{name: "same", from: "1.0.0-alpha.2", to: "1.0.0-alpha.2", wantErr: ErrSameVersion},
		{name: "rc to older final", from: "1.1.0-rc.1", to: "1.0.0", wantErr: ErrPrereleaseToOlderFinal},
		{name: "invalid", from: "1.0.0", to: "1.x", wantErr: ErrInvalidVersion},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.from, tc.to)
			p, _, calls := newTracedPlanner(nil)
			plan, err := p.Plan(context.Background(), f.request())
			if !errors.Is(err, tc.wantErr) || plan != nil {
				t.Fatalf("Plan() = %v, %v, want nil, %v", plan, err, tc.wantErr)
			}
			if calls.has(stepFakeVerify) {
				t.Fatalf("verifier ran after a version refusal: %v", calls.all())
			}
		})
	}
}

// AC-4: the injected platform-support check defaults to allowing everything
// and its refusal is honoured.
func TestPlanPlatformSupport(t *testing.T) {
	t.Run("default allows", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		p, _, _ := newTracedPlanner(nil)
		if _, err := p.Plan(context.Background(), f.request()); err != nil {
			t.Fatalf("Plan() with no support check = %v, want nil", err)
		}
	})
	t.Run("refusal honoured", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		p, _, calls := newTracedPlanner(nil)
		var asked string
		reason := errors.New("darwin-arm64 is not supported by this release")
		p.Supported = func(version string) error {
			asked = version
			return reason
		}
		plan, err := p.Plan(context.Background(), f.request())
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, reason) || plan != nil {
			t.Fatalf("Plan() = %v, %v, want nil and %v wrapping the reason", plan, err, ErrUnsupported)
		}
		if asked != "1.0.0-alpha.2" {
			t.Fatalf("support check asked about %q, want %q", asked, "1.0.0-alpha.2")
		}
		if calls.has(stepFakeVerify) {
			t.Fatalf("verifier ran after a platform refusal: %v", calls.all())
		}
		if got := f.lockContent(t); got != "1.0.0-alpha.1\n" {
			t.Fatalf("kit.lock = %q after a refusal", got)
		}
	})
}
