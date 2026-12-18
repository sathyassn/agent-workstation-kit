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

	// 3. Known vulnerability keeps current pin at StageVetting.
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

func TestEvaluateBumpGoModulePinRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name      string
		kind      registry.Kind
		curVer    string
		candVer   string
		candSum   string
		wantErr   error
		wantStage registry.BumpStage
	}{
		{
			name:      "go-library rejects unprefixed semver",
			kind:      registry.KindGoLibrary,
			curVer:    "v1.6.0",
			candVer:   "1.6.1",
			candSum:   validNewH1Sum,
			wantErr:   registry.ErrFloatingVersion,
			wantStage: registry.StageLookup,
		},
		{
			name:      "go-tool rejects unprefixed semver",
			kind:      registry.KindGoTool,
			curVer:    "v2.15.0",
			candVer:   "2.15.1",
			candSum:   validNewH1Sum,
			wantErr:   registry.ErrFloatingVersion,
			wantStage: registry.StageLookup,
		},
		{
			name:      "go-library rejects sha256 sum before smoke",
			kind:      registry.KindGoLibrary,
			curVer:    "v1.6.0",
			candVer:   "v1.6.1",
			candSum:   validSHA256Sum,
			wantErr:   registry.ErrInvalidChecksum,
			wantStage: registry.StageCompatibility,
		},
		{
			name:      "go-tool rejects sha256 sum before smoke",
			kind:      registry.KindGoTool,
			curVer:    "v2.15.0",
			candVer:   "v2.15.1",
			candSum:   validSHA256Sum,
			wantErr:   registry.ErrInvalidChecksum,
			wantStage: registry.StageCompatibility,
		},
		{
			name:      "non-go-module kind permits plain semver and sha256",
			kind:      registry.Kind("cli"),
			curVer:    "1.6.0",
			candVer:   "1.6.1",
			candSum:   validSHA256Sum,
			wantErr:   nil,
			wantStage: registry.StagePermission,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			smoke := &countingSmoke{}
			entry := registry.Entry{
				ID:      "sample-tool",
				Kind:    tc.kind,
				Version: tc.curVer,
				Sum:     validH1Sum,
			}
			cand := registry.Candidate{
				ToolID:         "sample-tool",
				Version:        tc.candVer,
				Sum:            tc.candSum,
				Platforms:      []string{"linux/amd64"},
				ConstraintsMet: true,
			}
			res, err := registry.EvaluateBump(ctx, registry.BumpRequest{
				Entry:             entry,
				EvaluatedHeadSHA:  validPRHeadSHA,
				RequiredPlatforms: []string{"linux/amd64"},
				Lookup:            fakeLookup{cand: cand},
				Verifier:          fakeVerifier{},
				Smoke:             smoke,
				Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
			})
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if res.KeptCurrentPin || res.StageReached != tc.wantStage || smoke.calls != 1 {
					t.Fatalf("got kept=%t stage=%s smokeCalls=%d, want kept=false stage=%s smokeCalls=1",
						res.KeptCurrentPin, res.StageReached, smoke.calls, tc.wantStage)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v", err, tc.wantErr)
			}
			if !res.KeptCurrentPin || res.StageReached != tc.wantStage || smoke.calls != 0 {
				t.Fatalf("got kept=%t stage=%s smokeCalls=%d, want kept=true stage=%s smokeCalls=0",
					res.KeptCurrentPin, res.StageReached, smoke.calls, tc.wantStage)
			}
		})
	}
}

func TestApplyApprovedBumpCheckEntryAndCheckGoModulesRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	baseTools := `schema_version = 1

[[tool]]
id = "lib"
kind = "go-library"
module = "example.com/lib"
version = "v1.2.3"
sum = "` + validH1Sum + `"
source = "https://example.com/lib"
licence = "MIT"
last_review = "2026-11-22"
next_review = "2027-05-22"
purpose = "Example library"

[[tool]]
id = "lint"
kind = "go-tool"
module = "example.com/tools"
tool_path = "example.com/tools/cmd/lint"
version = "v0.4.0"
sum = "` + validH1Sum + `"
source = "https://example.com/tools"
licence = "MIT"
last_review = "2026-11-22"
next_review = "2027-05-22"
purpose = "Example tool"
`

	// Direct ApplyApprovedBump attempts with unprefixed version or sha256 sum on go-library must fail.
	rejectCases := []struct {
		name      string
		toolsTOML string
		version   string
		sum       string
		wantErr   error
		wantSub   string
	}{
		{
			name:      "go-library unprefixed version rejected",
			toolsTOML: baseTools,
			version:   "1.2.4",
			sum:       validNewH1Sum,
			wantErr:   registry.ErrFloatingVersion,
		},
		{
			name:      "go-library sha256 sum rejected",
			toolsTOML: baseTools,
			version:   "v1.2.4",
			sum:       validSHA256Sum,
			wantErr:   registry.ErrInvalidChecksum,
		},
		{
			name:      "checkEntry rejects non-https source",
			toolsTOML: strings.Replace(baseTools, `source = "https://example.com/lib"`, `source = "http://example.com/lib"`, 1),
			version:   "v1.2.4",
			sum:       validNewH1Sum,
			wantSub:   "non-https source",
		},
		{
			name:      "checkEntry rejects go-library with tool_path",
			toolsTOML: strings.Replace(baseTools, `module = "example.com/lib"`, "module = \"example.com/lib\"\ntool_path = \"example.com/lib/cmd\"", 1),
			version:   "v1.2.4",
			sum:       validNewH1Sum,
			wantSub:   "must not set tool_path",
		},
		{
			name:      "checkEntry rejects missing licence",
			toolsTOML: strings.Replace(baseTools, `licence = "MIT"`, `licence = ""`, 1),
			version:   "v1.2.4",
			sum:       validNewH1Sum,
			wantSub:   "has no licence",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			crafted := registry.BumpResult{
				ToolID:           "lib",
				CurrentVersion:   "v1.2.3",
				EvaluatedHeadSHA: validPRHeadSHA,
				Candidate: registry.Candidate{
					ToolID:  "lib",
					Version: tc.version,
					Sum:     tc.sum,
				},
				StageReached:   registry.StagePermission,
				KeptCurrentPin: false,
			}
			approval := registry.PRApproval{
				ToolID:         "lib",
				Version:        tc.version,
				Sum:            tc.sum,
				PRNumber:       72,
				PRHeadSHA:      validPRHeadSHA,
				HumanReviewer:  "reviewer",
				HumanMergedBy:  "owner",
				ChangelogEntry: "Bump lib",
			}
			_, err := registry.ApplyApprovedBump([]byte(tc.toolsTOML), crafted, approval, "2026-12-10", "2027-06-10")
			if err == nil {
				t.Fatalf("expected ApplyApprovedBump to fail, got nil")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v", err, tc.wantErr)
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("got err=%q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}

	// Valid bump round-trips cleanly through CheckGoModules.
	entry := registry.Entry{
		ID:      "lib",
		Kind:    registry.KindGoLibrary,
		Module:  "example.com/lib",
		Version: "v1.2.3",
		Sum:     validH1Sum,
	}
	cand := registry.Candidate{
		ToolID:         "lib",
		Version:        "v1.2.4",
		Sum:            validNewH1Sum,
		Platforms:      []string{"linux/amd64"},
		ConstraintsMet: true,
		IsLowRiskPatch: true,
	}
	res, err := registry.EvaluateBump(ctx, registry.BumpRequest{
		Entry:             entry,
		EvaluatedHeadSHA:  validPRHeadSHA,
		RequiredPlatforms: []string{"linux/amd64"},
		Lookup:            fakeLookup{cand: cand},
		Verifier:          fakeVerifier{},
		Smoke:             &countingSmoke{},
		Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
	})
	if err != nil {
		t.Fatalf("EvaluateBump: %v", err)
	}
	approval := registry.PRApproval{
		ToolID:         "lib",
		Version:        "v1.2.4",
		Sum:            validNewH1Sum,
		PRNumber:       72,
		PRHeadSHA:      validPRHeadSHA,
		HumanReviewer:  "reviewer",
		HumanMergedBy:  "owner",
		ChangelogEntry: "Bump lib to v1.2.4",
	}
	updated, err := registry.ApplyApprovedBump([]byte(baseTools), res, approval, "2026-12-10", "2027-06-10")
	if err != nil {
		t.Fatalf("ApplyApprovedBump: %v", err)
	}
	goMod := []byte(`module example.com/test

go 1.26.0

require example.com/lib v1.2.4

require example.com/tools v0.4.0 // indirect

tool example.com/tools/cmd/lint
`)
	goSum := []byte("example.com/lib v1.2.4 " + validNewH1Sum + "\nexample.com/tools v0.4.0 " + validH1Sum + "\n")
	if errs := registry.CheckGoModules(goMod, goSum, updated); len(errs) > 0 {
		t.Fatalf("CheckGoModules rejected ApplyApprovedBump output: %v", errs)
	}
}

func TestEvaluateBumpRejectsEqualOrOlderVersions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name       string
		current    string
		candidate  string
		wantReject bool
	}{
		{
			name:       "equal version rejected as no-op",
			current:    "v1.6.0",
			candidate:  "v1.6.0",
			wantReject: true,
		},
		{
			name:       "older patch rejected as downgrade",
			current:    "v1.6.0",
			candidate:  "v1.5.9",
			wantReject: true,
		},
		{
			name:       "older minor rejected by numeric semver",
			current:    "v1.10.0",
			candidate:  "v1.2.0",
			wantReject: true,
		},
		{
			name:       "prerelease of same release rejected as downgrade",
			current:    "v1.6.0",
			candidate:  "v1.6.0-rc.1",
			wantReject: true,
		},
		{
			name:       "older prerelease rejected",
			current:    "v1.6.0-rc.2",
			candidate:  "v1.6.0-rc.1",
			wantReject: true,
		},
		{
			name:       "equal semver precedence with incompatible build metadata rejected",
			current:    "v2.0.0",
			candidate:  "v2.0.0+incompatible",
			wantReject: true,
		},
		{
			name:       "prerelease to release accepted as upgrade",
			current:    "v1.6.0-rc.1",
			candidate:  "v1.6.0",
			wantReject: false,
		},
		{
			name:       "higher minor accepted by numeric semver",
			current:    "v1.2.0",
			candidate:  "v1.10.0",
			wantReject: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			smoke := &countingSmoke{}
			entry := registry.Entry{
				ID:      "toml",
				Kind:    registry.KindGoLibrary,
				Module:  "github.com/BurntSushi/toml",
				Version: tc.current,
				Sum:     validH1Sum,
			}
			cand := registry.Candidate{
				ToolID:         "toml",
				Version:        tc.candidate,
				Sum:            validNewH1Sum,
				Platforms:      []string{"linux/amd64"},
				ConstraintsMet: true,
			}
			res, err := registry.EvaluateBump(ctx, registry.BumpRequest{
				Entry:             entry,
				EvaluatedHeadSHA:  validPRHeadSHA,
				RequiredPlatforms: []string{"linux/amd64"},
				Lookup:            fakeLookup{cand: cand},
				Verifier:          fakeVerifier{},
				Smoke:             smoke,
				Vetter:            fakeVetter{rep: registry.VettingReport{MaintainerActive: true}},
			})
			if tc.wantReject {
				if !errors.Is(err, registry.ErrVersionNotNewer) {
					t.Fatalf("got err=%v, want ErrVersionNotNewer", err)
				}
				if !res.KeptCurrentPin || res.StageReached != registry.StageLookup || smoke.calls != 0 {
					t.Fatalf("got kept=%t stage=%s smokeCalls=%d, want kept=true stage=lookup smokeCalls=0",
						res.KeptCurrentPin, res.StageReached, smoke.calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for upgrade %s -> %s: %v", tc.current, tc.candidate, err)
			}
			if res.KeptCurrentPin || res.StageReached != registry.StagePermission || smoke.calls != 1 {
				t.Fatalf("got kept=%t stage=%s smokeCalls=%d, want kept=false stage=permission smokeCalls=1",
					res.KeptCurrentPin, res.StageReached, smoke.calls)
			}
		})
	}
}
