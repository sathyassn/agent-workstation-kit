package registry

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// BumpStage identifies one stage of the ADR 0005 section 9 pin-bump flow.
type BumpStage string

// Ordered stages of `wskit registry bump TOOL`.
const (
	StageLookup        BumpStage = "lookup"
	StageCompatibility BumpStage = "compatibility"
	StageVetting       BumpStage = "vetting"
	StagePermission    BumpStage = "permission"
	StagePinRecord     BumpStage = "pin-record"
)

// Sentinel errors returned by the pin-bump pipeline.
var (
	// ErrFloatingVersion is returned when a candidate or pin uses latest, a range, or a non-exact version.
	ErrFloatingVersion = errors.New("floating or range version is forbidden")
	// ErrInvalidChecksum is returned when a candidate sum is not a valid h1 or sha256 pin.
	ErrInvalidChecksum = errors.New("invalid pin checksum")
	// ErrCompatibilityFailed is returned when any of the 4 compatibility checks fail.
	ErrCompatibilityFailed = errors.New("compatibility check failed")
	// ErrVettingFailed is returned when vulnerability or maintainer vetting fails.
	ErrVettingFailed = errors.New("vetting check failed")
	// ErrPermissionRequired is returned when a pin change lacks required human PR approval.
	ErrPermissionRequired = errors.New("human-merged PR approval required")
	// ErrUnknownTool is returned when the requested tool ID is absent from registry/tools.toml.
	ErrUnknownTool = errors.New("unknown tool id in registry")
)

var (
	exactPlainSemver = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)
	sha256Pin        = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Candidate is a newer version discovered during StageLookup.
type Candidate struct {
	ToolID         string
	Version        string
	Sum            string
	Platforms      []string
	ConstraintsMet bool
	ConstraintNote string
	IsLowRiskPatch bool
}

// SensitiveBoundary captures privilege and security-boundary traits that
// require explicit operator approval in the PR (ADR 0005 section 9).
type SensitiveBoundary struct {
	RunsAsRoot              bool
	TouchesNetwork          bool
	TouchesSecurityBoundary bool
	HandlesCredentials      bool
	LiveSetupActive         bool
}

// NeedsExplicitApproval reports whether any sensitive-boundary condition holds.
func (s SensitiveBoundary) NeedsExplicitApproval() bool {
	return s.RunsAsRoot || s.TouchesNetwork || s.TouchesSecurityBoundary || s.HandlesCredentials || s.LiveSetupActive
}

// VettingReport is returned by VettingChecker during StageVetting.
type VettingReport struct {
	KnownVulnerabilities []string
	MaintainerActive     bool
	Notes                string
}

// PermissionPolicy describes the PR approval requirements derived during StagePermission.
type PermissionPolicy struct {
	RequiresPR                       bool
	AutoMergeAllowed                 bool
	UpdateWatchMayOpenPR             bool
	RequiresExplicitOperatorApproval bool
	Reasons                          []string
}

// PRApproval records the human-merged PR evidence required before a pin change
// is written to registry/tools.toml (EPC-026 AC-1).
type PRApproval struct {
	PRNumber                 int
	HumanReviewer            string
	HumanMergedBy            string
	ExplicitOperatorApproved bool
	ChangelogEntry           string
}

// LookupProvider fetches the newest candidate version from the tool's declared source.
type LookupProvider interface {
	Lookup(ctx context.Context, entry Entry) (Candidate, error)
}

// ChecksumVerifier verifies a candidate's checksum or cryptographic signature.
type ChecksumVerifier interface {
	VerifyChecksum(ctx context.Context, cand Candidate) error
}

// SmokeRunner runs a fixture smoke test against a candidate version.
type SmokeRunner interface {
	RunSmoke(ctx context.Context, cand Candidate) error
}

// VettingChecker checks known vulnerabilities and maintainer status for a candidate.
type VettingChecker interface {
	Vet(ctx context.Context, cand Candidate) (VettingReport, error)
}

// BumpRequest configures one evaluation of `wskit registry bump TOOL`.
type BumpRequest struct {
	Entry             Entry
	RequiredPlatforms []string
	Boundary          SensitiveBoundary
	Lookup            LookupProvider
	Verifier          ChecksumVerifier
	Smoke             SmokeRunner
	Vetter            VettingChecker
}

// BumpResult records the outcome of evaluating a bump candidate.
type BumpResult struct {
	ToolID         string
	CurrentVersion string
	Candidate      Candidate
	Vetting        VettingReport
	Permission     PermissionPolicy
	StageReached   BumpStage
	KeptCurrentPin bool
	Reasons        []string
}

// ValidateExactPin rejects empty, floating ("latest", "stable", "nightly",
// "canary", "next"), wildcard, or range versions, accepting only exact pinned
// versions (vX.Y.Z or X.Y.Z with optional pre-release).
func ValidateExactPin(version string) error {
	trimmed := strings.TrimSpace(version)
	if trimmed == "" || trimmed != version {
		return fmt.Errorf("%w: %q", ErrFloatingVersion, version)
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "latest", "stable", "nightly", "canary", "next", "main", "master", "head":
		return fmt.Errorf("%w: %q", ErrFloatingVersion, version)
	}
	if strings.ContainsAny(trimmed, "*^~><=|, ") || strings.Contains(lower, ".x") {
		return fmt.Errorf("%w: range or wildcard %q", ErrFloatingVersion, version)
	}
	if !exactModVersion.MatchString(trimmed) && !exactPlainSemver.MatchString(trimmed) {
		return fmt.Errorf("%w: non-exact version %q", ErrFloatingVersion, version)
	}
	return nil
}

// ValidatePinSum verifies that sum is either a Go module h1 sum or a lowercase
// sha256:<64-hex> digest.
func ValidatePinSum(sum string) error {
	if !h1Sum.MatchString(sum) && !sha256Pin.MatchString(sum) {
		return fmt.Errorf("%w: %q (want h1:... or sha256:...)", ErrInvalidChecksum, sum)
	}
	return nil
}

// EvaluateBump runs the lookup -> compatibility -> vetting -> permission stages
// of ADR 0005 section 9. If any check fails, KeptCurrentPin is true and the
// exact refusal reasons are returned; AutoMergeAllowed is always false.
func EvaluateBump(ctx context.Context, req BumpRequest) (BumpResult, error) {
	res := BumpResult{
		ToolID:         req.Entry.ID,
		CurrentVersion: req.Entry.Version,
		StageReached:   StageLookup,
		KeptCurrentPin: true,
	}
	if req.Lookup == nil || req.Verifier == nil || req.Smoke == nil || req.Vetter == nil {
		return res, fmt.Errorf("%w: lookup, verifier, smoke, and vetter providers are required", ErrCompatibilityFailed)
	}

	// Stage 1: Lookup.
	cand, err := req.Lookup.Lookup(ctx, req.Entry)
	if err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("lookup failed: %v", err))
		return res, fmt.Errorf("lookup %s: %w", req.Entry.ID, err)
	}
	res.Candidate = cand
	if err := ValidateExactPin(cand.Version); err != nil {
		res.Reasons = append(res.Reasons, err.Error())
		return res, err
	}

	// Stage 2: Compatibility (all 4 must pass, or current pin stays).
	res.StageReached = StageCompatibility
	var compatErrs []string
	for _, wantPlat := range req.RequiredPlatforms {
		if !slices.Contains(cand.Platforms, wantPlat) {
			compatErrs = append(compatErrs, fmt.Sprintf("platform %q not supported by %s %s", wantPlat, req.Entry.ID, cand.Version))
		}
	}
	if !cand.ConstraintsMet {
		note := cand.ConstraintNote
		if note == "" {
			note = "entry constraints not met"
		}
		compatErrs = append(compatErrs, note)
	}
	if err := ValidatePinSum(cand.Sum); err != nil {
		compatErrs = append(compatErrs, err.Error())
	} else if err := req.Verifier.VerifyChecksum(ctx, cand); err != nil {
		compatErrs = append(compatErrs, fmt.Sprintf("checksum/signature verification failed: %v", err))
	}
	if err := req.Smoke.RunSmoke(ctx, cand); err != nil {
		compatErrs = append(compatErrs, fmt.Sprintf("fixture smoke test failed: %v", err))
	}
	if len(compatErrs) > 0 {
		res.Reasons = append(res.Reasons, compatErrs...)
		return res, fmt.Errorf("%w: %s", ErrCompatibilityFailed, strings.Join(compatErrs, "; "))
	}

	// Stage 3: Vetting.
	res.StageReached = StageVetting
	vet, err := req.Vetter.Vet(ctx, cand)
	if err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("vetting failed: %v", err))
		return res, fmt.Errorf("vet %s: %w", req.Entry.ID, err)
	}
	res.Vetting = vet
	var vetErrs []string
	if len(vet.KnownVulnerabilities) > 0 {
		vetErrs = append(vetErrs, fmt.Sprintf("known vulnerabilities: %s", strings.Join(vet.KnownVulnerabilities, ", ")))
	}
	if !vet.MaintainerActive {
		vetErrs = append(vetErrs, "maintainer status is inactive or archived")
	}
	if len(vetErrs) > 0 {
		res.Reasons = append(res.Reasons, vetErrs...)
		return res, fmt.Errorf("%w: %s", ErrVettingFailed, strings.Join(vetErrs, "; "))
	}

	// Stage 4: Permission (every pin change lands through a human-merged PR).
	res.StageReached = StagePermission
	perm := buildPermissionPolicy(cand, req.Boundary)
	res.Permission = perm
	res.KeptCurrentPin = false
	return res, nil
}

func buildPermissionPolicy(cand Candidate, boundary SensitiveBoundary) PermissionPolicy {
	explicit := boundary.NeedsExplicitApproval()
	var reasons []string
	reasons = append(reasons, "every pin change must land through a human-merged pull request (auto-merge is forbidden)")
	if boundary.RunsAsRoot {
		reasons = append(reasons, "tool runs as root: requires explicit operator approval in the PR")
	}
	if boundary.TouchesNetwork {
		reasons = append(reasons, "tool touches the network: requires explicit operator approval in the PR")
	}
	if boundary.TouchesSecurityBoundary {
		reasons = append(reasons, "tool touches the security boundary: requires explicit operator approval in the PR")
	}
	if boundary.HandlesCredentials {
		reasons = append(reasons, "tool handles credentials: requires explicit operator approval in the PR")
	}
	if boundary.LiveSetupActive {
		reasons = append(reasons, "update requested during a live setup: requires explicit operator approval in the PR")
	}
	return PermissionPolicy{
		RequiresPR:                       true,
		AutoMergeAllowed:                 false,
		UpdateWatchMayOpenPR:             cand.IsLowRiskPatch && !explicit,
		RequiresExplicitOperatorApproval: explicit,
		Reasons:                          reasons,
	}
}

// ValidatePRApproval verifies that approval satisfies policy before a pin
// change may be recorded in registry/tools.toml (EPC-026 AC-1).
func ValidatePRApproval(policy PermissionPolicy, approval PRApproval) error {
	if approval.PRNumber <= 0 {
		return fmt.Errorf("%w: positive pull request number required", ErrPermissionRequired)
	}
	if strings.TrimSpace(approval.HumanReviewer) == "" {
		return fmt.Errorf("%w: human reviewer required", ErrPermissionRequired)
	}
	if strings.TrimSpace(approval.HumanMergedBy) == "" {
		return fmt.Errorf("%w: human merger required (automated merge is forbidden)", ErrPermissionRequired)
	}
	if policy.RequiresExplicitOperatorApproval && !approval.ExplicitOperatorApproved {
		return fmt.Errorf("%w: explicit operator approval in the PR is required for this sensitive tool", ErrPermissionRequired)
	}
	if strings.TrimSpace(approval.ChangelogEntry) == "" {
		return fmt.Errorf("%w: changelog entry required with every pin change", ErrPermissionRequired)
	}
	return nil
}

// UpdateToolPin updates the version, sum, last_review, and next_review fields
// of the single [[tool]] block matching toolID in toolsTOML, preserving all
// other entries and comments verbatim, and validates the resulting TOML.
func UpdateToolPin(toolsTOML []byte, toolID, newVersion, newSum, lastReview, nextReview string) ([]byte, error) {
	if err := ValidateExactPin(newVersion); err != nil {
		return nil, err
	}
	if err := ValidatePinSum(newSum); err != nil {
		return nil, err
	}
	lv, err := time.Parse(time.DateOnly, lastReview)
	if err != nil {
		return nil, fmt.Errorf("invalid last_review %q: %w", lastReview, err)
	}
	nr, err := time.Parse(time.DateOnly, nextReview)
	if err != nil {
		return nil, fmt.Errorf("invalid next_review %q: %w", nextReview, err)
	}
	if !nr.After(lv) {
		return nil, fmt.Errorf("next_review %s must be after last_review %s", nextReview, lastReview)
	}

	lines := strings.Split(strings.TrimSuffix(string(toolsTOML), "\n"), "\n")
	inTool := false
	matchedBlock := false
	foundTool := false
	out := make([]string, 0, len(lines))

	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "[[tool]]" {
			inTool = true
			matchedBlock = false
			out = append(out, raw)
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inTool = false
			matchedBlock = false
			out = append(out, raw)
			continue
		}
		if inTool {
			if k, v, ok := strings.Cut(trimmed, "="); ok {
				key := strings.TrimSpace(k)
				val := strings.Trim(strings.TrimSpace(v), `"`)
				if key == "id" && val == toolID {
					matchedBlock = true
					foundTool = true
				}
				if matchedBlock {
					switch key {
					case "version":
						out = append(out, fmt.Sprintf(`version = %q`, newVersion))
						continue
					case "sum":
						out = append(out, fmt.Sprintf(`sum = %q`, newSum))
						continue
					case "last_review":
						out = append(out, fmt.Sprintf(`last_review = %q`, lastReview))
						continue
					case "next_review":
						out = append(out, fmt.Sprintf(`next_review = %q`, nextReview))
						continue
					}
				}
			}
		}
		out = append(out, raw)
	}
	if !foundTool {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTool, toolID)
	}

	updated := []byte(strings.Join(out, "\n") + "\n")
	var decoded Tools
	if _, err := toml.Decode(string(updated), &decoded); err != nil {
		return nil, fmt.Errorf("re-decode updated tools.toml: %w", err)
	}
	return updated, nil
}
