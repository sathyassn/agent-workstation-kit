package registry_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

type fakeLookup struct {
	cand registry.Candidate
	err  error
}

func (f fakeLookup) Lookup(context.Context, registry.Entry) (registry.Candidate, error) {
	return f.cand, f.err
}

type fakeVerifier struct{ err error }

func (f fakeVerifier) VerifyChecksum(context.Context, registry.Candidate) error { return f.err }

type fakeSmoke struct{ err error }

func (f fakeSmoke) RunSmoke(context.Context, registry.Candidate) error { return f.err }

type fakeVetter struct {
	rep registry.VettingReport
	err error
}

func (f fakeVetter) Vet(context.Context, registry.Candidate) (registry.VettingReport, error) {
	return f.rep, f.err
}

const (
	validH1Sum     = "h1:dRaEfpa2VI55EwlIW72hMRHdWouJeRF7TPYhI+AUQjk="
	validNewH1Sum  = "h1:IY0Iv76ThSvocWinl2rphYmGLhMufS3ZD1giKqkI6ps="
	validSHA256Sum = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func TestValidateExactPinAndSum(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{"v1.6.0", "1.6.0", "v2.0.1-rc.1", "3.8.5"} {
		if err := registry.ValidateExactPin(ok); err != nil {
			t.Errorf("ValidateExactPin(%q) unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "latest", "stable", "^1.6.0", "~1.6.0", ">=1.6.0", "1.6.*", "1.6.x", "v1.6"} {
		if err := registry.ValidateExactPin(bad); !errors.Is(err, registry.ErrFloatingVersion) {
			t.Errorf("ValidateExactPin(%q) = %v, want ErrFloatingVersion", bad, err)
		}
	}
	for _, ok := range []string{validH1Sum, validSHA256Sum} {
		if err := registry.ValidatePinSum(ok); err != nil {
			t.Errorf("ValidatePinSum(%q) unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "md5:1234", "sha256:short"} {
		if err := registry.ValidatePinSum(bad); !errors.Is(err, registry.ErrInvalidChecksum) {
			t.Errorf("ValidatePinSum(%q) = %v, want ErrInvalidChecksum", bad, err)
		}
	}
}

func TestEvaluateBumpFlowAndFailureGates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	entry := registry.Entry{
		ID:      "toml",
		Kind:    registry.KindGoLibrary,
		Module:  "github.com/BurntSushi/toml",
		Version: "v1.6.0",
		Sum:     validH1Sum,
	}
	goodCand := registry.Candidate{
		ToolID:         "toml",
		Version:        "v1.6.1",
		Sum:            validNewH1Sum,
		Platforms:      []string{"linux/amd64", "darwin/arm64"},
		ConstraintsMet: true,
		IsLowRiskPatch: true,
	}

	// 1. Floating version is refused at Lookup; current pin stays.
	floating := goodCand
	floating.Version = "latest"
	res, err := registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: floating},
		Verifier:          fakeVerifier{},
		Smoke:             fakeSmoke{},
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if !errors.Is(err, registry.ErrFloatingVersion) || !res.KeptCurrentPin {
		t.Fatalf("floating bump: err=%v kept=%t, want ErrFloatingVersion + kept=true", err, res.KeptCurrentPin)
	}

	// 2. Missing platform or failed smoke keeps current pin at StageCompatibility.
	badPlat := goodCand
	badPlat.Platforms = []string{"linux/amd64"}
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: badPlat},
		Verifier:          fakeVerifier{},
		Smoke:             fakeSmoke{err: errors.New("smoke exit 1")},
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if !errors.Is(err, registry.ErrCompatibilityFailed) || !res.KeptCurrentPin || res.StageReached != registry.StageCompatibility {
		t.Fatalf("compat fail: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}

	// 3. Known vulnerability keeps current pin at StageVetting.
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: goodCand},
		Verifier:          fakeVerifier{},
		Smoke:             fakeSmoke{},
		Vetter: fakeVetter{rep: registry.VettingReport{
			KnownVulnerabilities: []string{"CVE-2026-9999"},
			MaintainerActive:     true,
		}},
	})
	if !errors.Is(err, registry.ErrVettingFailed) || !res.KeptCurrentPin || res.StageReached != registry.StageVetting {
		t.Fatalf("vetting fail: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}

	// 4. Clean sensitive tool reaches StagePermission with AutoMergeAllowed=false
	// and RequiresExplicitOperatorApproval=true.
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Boundary:          registry.SensitiveBoundary{RunsAsRoot: true, TouchesSecurityBoundary: true},
		Lookup:            fakeLookup{cand: goodCand},
		Verifier:          fakeVerifier{},
		Smoke:             fakeSmoke{},
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if err != nil || res.KeptCurrentPin || res.StageReached != registry.StagePermission {
		t.Fatalf("clean bump: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}
	if res.Permission.AutoMergeAllowed || !res.Permission.RequiresPR || !res.Permission.RequiresExplicitOperatorApproval || res.Permission.UpdateWatchMayOpenPR {
		t.Fatalf("unexpected sensitive permission policy: %+v", res.Permission)
	}

	// PR approval without explicit operator approval is refused; with it, passes.
	if err := registry.ValidatePRApproval(res.Permission, registry.PRApproval{
		PRNumber:       99,
		HumanReviewer:  "reviewer",
		HumanMergedBy:  "owner",
		ChangelogEntry: "Bump toml to v1.6.1",
	}); !errors.Is(err, registry.ErrPermissionRequired) {
		t.Fatalf("expected ErrPermissionRequired without explicit operator approval, got %v", err)
	}
	if err := registry.ValidatePRApproval(res.Permission, registry.PRApproval{
		PRNumber:                 99,
		HumanReviewer:            "reviewer",
		HumanMergedBy:            "owner",
		ExplicitOperatorApproved: true,
		ChangelogEntry:           "Bump toml to v1.6.1",
	}); err != nil {
		t.Fatalf("expected valid PR approval, got %v", err)
	}
}

func TestUpdateToolPinPreservesCommentsAndOtherTools(t *testing.T) {
	t.Parallel()

	sample := []byte(`# Registry header comment
schema_version = 1

[[tool]]
id = "toml"
kind = "go-library"
module = "github.com/BurntSushi/toml"
version = "v1.6.0"
sum = "` + validH1Sum + `"
source = "https://github.com/BurntSushi/toml"
licence = "MIT"
last_review = "2026-11-22"
next_review = "2027-05-22"
purpose = "TOML parser"

[[tool]]
id = "jcs"
kind = "go-library"
module = "github.com/gowebpki/jcs"
version = "v1.0.2"
sum = "` + validH1Sum + `"
source = "https://github.com/gowebpki/jcs"
licence = "Apache-2.0"
last_review = "2026-11-22"
next_review = "2027-05-22"
purpose = "Canonical JSON"
`)

	updated, err := registry.UpdateToolPin(sample, "toml", "v1.6.1", validNewH1Sum, "2026-12-10", "2027-06-10")
	if err != nil {
		t.Fatalf("UpdateToolPin: %v", err)
	}
	if !bytes.Contains(updated, []byte("# Registry header comment")) {
		t.Fatalf("header comment lost:\n%s", updated)
	}
	if !bytes.Contains(updated, []byte(`version = "v1.6.1"`)) || !bytes.Contains(updated, []byte(`sum = "`+validNewH1Sum+`"`)) {
		t.Fatalf("updated toml entry missing new version/sum:\n%s", updated)
	}
	// Other entry jcs must stay untouched.
	if !strings.Contains(string(updated), "id = \"jcs\"\nkind = \"go-library\"\nmodule = \"github.com/gowebpki/jcs\"\nversion = \"v1.0.2\"") {
		t.Fatalf("unrelated tool jcs was modified:\n%s", updated)
	}
	// Unknown tool ID returns ErrUnknownTool.
	if _, err := registry.UpdateToolPin(sample, "missing-tool", "v1.0.0", validNewH1Sum, "2026-12-10", "2027-06-10"); !errors.Is(err, registry.ErrUnknownTool) {
		t.Fatalf("unknown tool err = %v, want ErrUnknownTool", err)
	}
}
