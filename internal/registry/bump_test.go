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

type countingSmoke struct {
	calls int
	err   error
}

func (f *countingSmoke) RunSmoke(context.Context, registry.Candidate) error {
	f.calls++
	return f.err
}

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
	validPRHeadSHA = "0123456789abcdef0123456789abcdef01234567"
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

func TestEvaluateBumpFailClosedBeforeSmokeAndToolIDMatch(t *testing.T) {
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

	// 1. Mismatched Candidate.ToolID is rejected at Lookup.
	wrongTool := goodCand
	wrongTool.ToolID = "other-tool"
	smoke := &countingSmoke{}
	res, err := registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: wrongTool},
		Verifier:          fakeVerifier{},
		Smoke:             smoke,
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if !errors.Is(err, registry.ErrUnknownTool) || !res.KeptCurrentPin || smoke.calls != 0 {
		t.Fatalf("wrong ToolID: err=%v kept=%t smokeCalls=%d", err, res.KeptCurrentPin, smoke.calls)
	}

	// 2. Checksum failure MUST fail closed BEFORE calling RunSmoke (never execute unverified artefact).
	smoke2 := &countingSmoke{}
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: goodCand},
		Verifier:          fakeVerifier{err: errors.New("signature mismatch")},
		Smoke:             smoke2,
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if !errors.Is(err, registry.ErrCompatibilityFailed) || !res.KeptCurrentPin {
		t.Fatalf("checksum fail: err=%v kept=%t", err, res.KeptCurrentPin)
	}
	if smoke2.calls != 0 {
		t.Fatalf("RunSmoke was called %d time(s) after checksum failure; must be 0", smoke2.calls)
	}

	// 3. Missing required platform MUST fail closed BEFORE calling RunSmoke.
	missingPlat := goodCand
	missingPlat.Platforms = []string{"linux/amd64"}
	smokePlat := &countingSmoke{}
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: missingPlat},
		Verifier:          fakeVerifier{},
		Smoke:             smokePlat,
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if !errors.Is(err, registry.ErrCompatibilityFailed) || !res.KeptCurrentPin || res.StageReached != registry.StageCompatibility {
		t.Fatalf("platform fail: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}
	if smokePlat.calls != 0 {
		t.Fatalf("RunSmoke was called %d time(s) after platform failure; must be 0", smokePlat.calls)
	}

	// 4. Unmet entry constraints MUST fail closed BEFORE calling RunSmoke.
	unmetConstraint := goodCand
	unmetConstraint.ConstraintsMet = false
	unmetConstraint.ConstraintNote = "requires Go 1.26"
	smokeConstraint := &countingSmoke{}
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: unmetConstraint},
		Verifier:          fakeVerifier{},
		Smoke:             smokeConstraint,
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if !errors.Is(err, registry.ErrCompatibilityFailed) || !res.KeptCurrentPin || res.StageReached != registry.StageCompatibility {
		t.Fatalf("constraint fail: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}
	if smokeConstraint.calls != 0 {
		t.Fatalf("RunSmoke was called %d time(s) after constraint failure; must be 0", smokeConstraint.calls)
	}
	if len(res.Reasons) != 1 || res.Reasons[0] != "requires Go 1.26" {
		t.Fatalf("constraint fail reasons = %v, want [requires Go 1.26]", res.Reasons)
	}

	// 5. Combined platform and constraint preflight failures record all reasons and skip RunSmoke.
	bothBad := missingPlat
	bothBad.ConstraintsMet = false
	bothBad.ConstraintNote = "requires Go 1.26"
	smokeBoth := &countingSmoke{}
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: bothBad},
		Verifier:          fakeVerifier{},
		Smoke:             smokeBoth,
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if !errors.Is(err, registry.ErrCompatibilityFailed) || !res.KeptCurrentPin || res.StageReached != registry.StageCompatibility {
		t.Fatalf("combined preflight fail: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}
	if smokeBoth.calls != 0 {
		t.Fatalf("RunSmoke was called %d time(s) after combined preflight failure; must be 0", smokeBoth.calls)
	}
	if len(res.Reasons) != 2 {
		t.Fatalf("combined preflight reasons = %v, want 2 reasons", res.Reasons)
	}

	// 6. Smoke failure after preflight checks pass keeps current pin at StageCompatibility.
	smokeFail := &countingSmoke{err: errors.New("fixture exited 1")}
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: goodCand},
		Verifier:          fakeVerifier{},
		Smoke:             smokeFail,
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if !errors.Is(err, registry.ErrCompatibilityFailed) || !res.KeptCurrentPin || res.StageReached != registry.StageCompatibility {
		t.Fatalf("smoke fail: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}
	if smokeFail.calls != 1 {
		t.Fatalf("expected RunSmoke called once when preflight passed, got %d", smokeFail.calls)
	}

	// 7. Known vulnerability keeps current pin at StageVetting.
	smoke3 := &countingSmoke{}
	res, err = registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Lookup:            fakeLookup{cand: goodCand},
		Verifier:          fakeVerifier{},
		Smoke:             smoke3,
		Vetter: fakeVetter{rep: registry.VettingReport{
			KnownVulnerabilities: []string{"CVE-2026-9999"},
			MaintainerActive:     true,
		}},
	})
	if !errors.Is(err, registry.ErrVettingFailed) || !res.KeptCurrentPin || res.StageReached != registry.StageVetting {
		t.Fatalf("vetting fail: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}
	if smoke3.calls != 1 {
		t.Fatalf("expected RunSmoke called once after checksum verified, got %d", smoke3.calls)
	}
}

func TestApplyApprovedBumpBindsApprovalHandlesFieldOrderAndPreservesComments(t *testing.T) {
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

	res, err := registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		EvaluatedHeadSHA:  validPRHeadSHA,
		RequiredPlatforms: []string{"linux/amd64", "darwin/arm64"},
		Boundary:          registry.SensitiveBoundary{RunsAsRoot: true},
		Lookup:            fakeLookup{cand: goodCand},
		Verifier:          fakeVerifier{},
		Smoke:             &countingSmoke{},
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if err != nil || res.KeptCurrentPin || res.StageReached != registry.StagePermission {
		t.Fatalf("EvaluateBump: err=%v stage=%s kept=%t", err, res.StageReached, res.KeptCurrentPin)
	}

	// Note: [[tool]] carries a trailing inline comment AND version appears BEFORE id!
	sample := []byte(`# Registry header comment
schema_version = 1

[[tool]] # primary TOML parser
version = "v1.6.0" # pinned for stability
sum = "` + validH1Sum + `" # go.sum h1
id = "toml"
kind = "go-library"
module = "github.com/BurntSushi/toml"
source = "https://github.com/BurntSushi/toml"
licence = "MIT"
last_review = "2026-11-22"
next_review = "2027-05-22"
purpose = "TOML parser"

[[tool]] # canonical JSON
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

	// Approval bound to wrong version OR wrong PRHeadSHA is refused.
	badApproval := registry.PRApproval{
		ToolID:                   "toml",
		Version:                  "v1.6.2",
		Sum:                      validNewH1Sum,
		PRNumber:                 99,
		PRHeadSHA:                validPRHeadSHA,
		HumanReviewer:            "reviewer",
		HumanMergedBy:            "owner",
		ExplicitOperatorApproved: true,
		ChangelogEntry:           "Bump toml",
	}
	if _, err := registry.ApplyApprovedBump(sample, res, badApproval, "2026-12-10", "2027-06-10"); !errors.Is(err, registry.ErrPermissionRequired) {
		t.Fatalf("mismatched approval version = %v, want ErrPermissionRequired", err)
	}
	badSHA := badApproval
	badSHA.Version = "v1.6.1"
	badSHA.PRHeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := registry.ApplyApprovedBump(sample, res, badSHA, "2026-12-10", "2027-06-10"); !errors.Is(err, registry.ErrPermissionRequired) {
		t.Fatalf("mismatched approval PRHeadSHA = %v, want ErrPermissionRequired", err)
	}

	// Valid approval updates all 4 fields even with version before id, preserving inline comments.
	goodApproval := badApproval
	goodApproval.Version = "v1.6.1"
	updated, err := registry.ApplyApprovedBump(sample, res, goodApproval, "2026-12-10", "2027-06-10")
	if err != nil {
		t.Fatalf("ApplyApprovedBump: %v", err)
	}
	if !bytes.Contains(updated, []byte(`version = "v1.6.1" # pinned for stability`)) {
		t.Fatalf("version before id or inline comment not preserved:\n%s", updated)
	}
	if !bytes.Contains(updated, []byte(`sum = "`+validNewH1Sum+`" # go.sum h1`)) {
		t.Fatalf("sum or inline comment not preserved:\n%s", updated)
	}
	if !bytes.Contains(updated, []byte(`last_review = "2026-12-10"`)) || !bytes.Contains(updated, []byte(`next_review = "2027-06-10"`)) {
		t.Fatalf("review dates not updated:\n%s", updated)
	}
	if !strings.Contains(string(updated), "id = \"jcs\"\nkind = \"go-library\"\nmodule = \"github.com/gowebpki/jcs\"\nversion = \"v1.0.2\"") {
		t.Fatalf("unrelated tool jcs was modified:\n%s", updated)
	}
}
