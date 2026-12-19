package doctor

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyPathTrustPolicyRealLayouts(t *testing.T) {
	t.Parallel()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	uid := os.Getuid()

	// 1. Stock OS layout: 0775 parent (like /var/log or /Library/Logs) + 0700 kit dir -> PASS!
	// Anchor walk at realTmp so Linux world-writable /tmp above t.TempDir() does not mask the layout check.
	stockParent := filepath.Join(realTmp, "var-log")
	stockKitDir := filepath.Join(stockParent, "doctor")
	if err := os.MkdirAll(stockKitDir, 0o700); err != nil {
		t.Fatalf("mkdir stockKitDir: %v", err)
	}
	if err := os.Chmod(stockParent, 0o775); err != nil { //nolint:gosec // stock OS 0775 log parent
		t.Fatalf("chmod stockParent: %v", err)
	}
	if err := verifyPathTrustPolicyFrom(filepath.Join(stockKitDir, "latest.json"), realTmp, uid); err != nil {
		t.Fatalf("stock 0775 parent + 0700 kit dir should pass, got: %v", err)
	}

	// 2. Non-root owner refused when requiredUID == 0.
	if err := verifyPathTrustPolicyFrom(filepath.Join(stockKitDir, "latest.json"), realTmp, 0); !errors.Is(err, ErrUntrustedPath) {
		t.Fatalf("non-root owner = %v, want ErrUntrustedPath", err)
	}

	// 3. Group-writable kit-owned dir (0775) MUST be refused.
	badKitDir := filepath.Join(stockParent, "doctor-gw")
	if err := os.MkdirAll(badKitDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatalf("mkdir badKitDir: %v", err)
	}
	if err := os.Chmod(badKitDir, 0o775); err != nil { //nolint:gosec // intentionally group-writable kit dir
		t.Fatalf("chmod badKitDir: %v", err)
	}
	if err := verifyPathTrustPolicyFrom(filepath.Join(badKitDir, "latest.json"), realTmp, uid); !errors.Is(err, ErrUntrustedPath) {
		t.Fatalf("group-writable kit dir = %v, want ErrUntrustedPath", err)
	}

	// 4. World-writable ancestor (0777) MUST be refused.
	worldParent := filepath.Join(realTmp, "world-parent")
	worldKit := filepath.Join(worldParent, "doctor")
	if err := os.MkdirAll(worldKit, 0o700); err != nil {
		t.Fatalf("mkdir worldKit: %v", err)
	}
	if err := os.Chmod(worldParent, 0o777); err != nil { //nolint:gosec // intentionally world-writable ancestor
		t.Fatalf("chmod worldParent: %v", err)
	}
	if err := verifyPathTrustPolicyFrom(filepath.Join(worldKit, "latest.json"), realTmp, uid); !errors.Is(err, ErrUntrustedPath) {
		t.Fatalf("world-writable ancestor = %v, want ErrUntrustedPath", err)
	}

	// 5. Symlinked ancestor MUST be refused.
	linkParent := filepath.Join(realTmp, "link-parent")
	if err := os.Symlink(stockParent, linkParent); err != nil {
		t.Fatalf("symlink linkParent: %v", err)
	}
	if err := verifyPathTrustPolicyFrom(filepath.Join(linkParent, "doctor", "latest.json"), realTmp, uid); !errors.Is(err, ErrUntrustedPath) {
		t.Fatalf("symlinked ancestor = %v, want ErrUntrustedPath", err)
	}

	// 6. RedactString word-boundary check: disk-01 and task-42 MUST NOT be redacted!
	if got := RedactString("disk-01 and task-42"); got != "disk-01 and task-42" {
		t.Fatalf("RedactString over-redacted normal words: %q", got)
	}
}
