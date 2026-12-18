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
	"golang.org/x/mod/semver"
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

	fieldVersion    = "version"
	fieldSum        = "sum"
	fieldLastReview = "last_review"
	fieldNextReview = "next_review"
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
	// ErrUnknownTool is returned when the requested tool ID is absent or mismatched.
	ErrUnknownTool = errors.New("unknown or mismatched tool id in registry")
	// ErrVersionNotNewer is returned when a bump candidate version is equal to or older than the current pin.
	ErrVersionNotNewer = errors.New("candidate version is not newer than current pin")
)

var (
	exactPlainSemver = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)
	sha256Pin        = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	hexCommitSHA     = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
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

// PRApproval records the human-merged PR evidence bound to the exact tool,
// version, checksum, and PR head revision before a pin change is written to
// registry/tools.toml (EPC-026 AC-1).
type PRApproval struct {
	ToolID                   string
	Version                  string
	Sum                      string
	PRNumber                 int
	PRHeadSHA                string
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
	EvaluatedHeadSHA  string
	RequiredPlatforms []string
	Boundary          SensitiveBoundary
	Lookup            LookupProvider
	Verifier          ChecksumVerifier
	Smoke             SmokeRunner
	Vetter            VettingChecker
}

// BumpResult records the outcome of evaluating a bump candidate.
type BumpResult struct {
	ToolID           string
	CurrentVersion   string
	EvaluatedHeadSHA string
	Candidate        Candidate
	Vetting          VettingReport
	Permission       PermissionPolicy
	StageReached     BumpStage
	KeptCurrentPin   bool
	Reasons          []string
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

func isGoModuleKind(kind Kind) bool {
	return kind == KindGoLibrary || kind == KindGoTool
}

func validateEntryPinVersion(kind Kind, version string) error {
	if err := ValidateExactPin(version); err != nil {
		return err
	}
	if isGoModuleKind(kind) && !exactModVersion.MatchString(version) {
		return fmt.Errorf("%w: %s version %q must be a v-prefixed Go module SemVer", ErrFloatingVersion, kind, version)
	}
	return nil
}

func validateEntryPinSum(kind Kind, sum string) error {
	if err := ValidatePinSum(sum); err != nil {
		return err
	}
	if isGoModuleKind(kind) && !h1Sum.MatchString(sum) {
		return fmt.Errorf("%w: %s sum %q must be a go.sum h1: digest", ErrInvalidChecksum, kind, sum)
	}
	return nil
}

func canonicalSemver(version string) (string, bool) {
	v := version
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !semver.IsValid(v) {
		return "", false
	}
	return v, true
}

func comparePinSemver(candidate, current string) (int, error) {
	candV, ok := canonicalSemver(candidate)
	if !ok {
		return 0, fmt.Errorf("%w: invalid SemVer %q", ErrFloatingVersion, candidate)
	}
	curV, ok := canonicalSemver(current)
	if !ok {
		return 0, fmt.Errorf("%w: invalid current SemVer %q", ErrFloatingVersion, current)
	}
	return semver.Compare(candV, curV), nil
}

// EvaluateBump runs the lookup -> compatibility -> vetting -> permission stages
// of ADR 0005 section 9. Checksum/signature verification runs and fails closed
// BEFORE RunSmoke so an unverified artefact is never executed. If any check
// fails, KeptCurrentPin is true and exact refusal reasons are returned.
func EvaluateBump(ctx context.Context, req BumpRequest) (BumpResult, error) {
	res := BumpResult{
		ToolID:           req.Entry.ID,
		CurrentVersion:   req.Entry.Version,
		EvaluatedHeadSHA: req.EvaluatedHeadSHA,
		StageReached:     StageLookup,
		KeptCurrentPin:   true,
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
	if cand.ToolID != req.Entry.ID {
		msg := fmt.Sprintf("lookup returned tool %q, want %q", cand.ToolID, req.Entry.ID)
		res.Reasons = append(res.Reasons, msg)
		return res, fmt.Errorf("%w: %s", ErrUnknownTool, msg)
	}
	if err := validateEntryPinVersion(req.Entry.Kind, cand.Version); err != nil {
		res.Reasons = append(res.Reasons, err.Error())
		return res, err
	}
	if err := validateEntryPinVersion(req.Entry.Kind, req.Entry.Version); err != nil {
		msg := fmt.Sprintf("current pin version: %v", err)
		res.Reasons = append(res.Reasons, msg)
		return res, fmt.Errorf("current pin version: %w", err)
	}
	cmp, err := comparePinSemver(cand.Version, req.Entry.Version)
	if err != nil {
		res.Reasons = append(res.Reasons, err.Error())
		return res, err
	}
	if cmp <= 0 {
		var msg string
		if cmp == 0 {
			msg = fmt.Sprintf("candidate version %s equals current pin %s", cand.Version, req.Entry.Version)
		} else {
			msg = fmt.Sprintf("candidate version %s is older than current pin %s", cand.Version, req.Entry.Version)
		}
		res.Reasons = append(res.Reasons, msg)
		return res, fmt.Errorf("%w: %s", ErrVersionNotNewer, msg)
	}

	// Stage 2: Compatibility.
	// Checksum/signature MUST succeed BEFORE RunSmoke is ever invoked.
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
	var sumErr error
	checksumOK := true
	if err := validateEntryPinSum(req.Entry.Kind, cand.Sum); err != nil {
		sumErr = err
		compatErrs = append(compatErrs, err.Error())
		checksumOK = false
	} else if err := req.Verifier.VerifyChecksum(ctx, cand); err != nil {
		compatErrs = append(compatErrs, fmt.Sprintf("checksum/signature verification failed: %v", err))
		checksumOK = false
	}
	if !checksumOK {
		res.Reasons = append(res.Reasons, compatErrs...)
		if sumErr != nil {
			if len(compatErrs) == 1 {
				return res, fmt.Errorf("%w: %w", ErrCompatibilityFailed, sumErr)
			}
			return res, fmt.Errorf("%w: %s; %w", ErrCompatibilityFailed, strings.Join(compatErrs[:len(compatErrs)-1], "; "), sumErr)
		}
		return res, fmt.Errorf("%w: %s", ErrCompatibilityFailed, strings.Join(compatErrs, "; "))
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
	res.Permission = buildPermissionPolicy(cand, req.Boundary)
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

// ValidatePRApproval verifies that res reached StagePermission and that
// approval matches the exact tool, version, checksum, PR head SHA, human
// review/merge, and explicit operator approval rules (EPC-026 AC-1).
func ValidatePRApproval(res BumpResult, approval PRApproval) error {
	if res.KeptCurrentPin || res.StageReached != StagePermission {
		return fmt.Errorf("%w: bump result did not pass lookup, compatibility, and vetting", ErrPermissionRequired)
	}
	if approval.ToolID != res.ToolID {
		return fmt.Errorf("%w: approval tool %q does not match bump tool %q", ErrPermissionRequired, approval.ToolID, res.ToolID)
	}
	if approval.Version != res.Candidate.Version {
		return fmt.Errorf("%w: approval version %q does not match candidate %q", ErrPermissionRequired, approval.Version, res.Candidate.Version)
	}
	if approval.Sum != res.Candidate.Sum {
		return fmt.Errorf("%w: approval sum does not match verified candidate sum", ErrPermissionRequired)
	}
	if approval.PRNumber <= 0 {
		return fmt.Errorf("%w: positive pull request number required", ErrPermissionRequired)
	}
	if !hexCommitSHA.MatchString(res.EvaluatedHeadSHA) {
		return fmt.Errorf("%w: bump result must record a valid lowercase hex evaluated head SHA", ErrPermissionRequired)
	}
	if !hexCommitSHA.MatchString(approval.PRHeadSHA) {
		return fmt.Errorf("%w: valid lowercase hex PR head SHA required", ErrPermissionRequired)
	}
	if approval.PRHeadSHA != res.EvaluatedHeadSHA {
		return fmt.Errorf("%w: approval PR head SHA %q does not match evaluated head SHA %q", ErrPermissionRequired, approval.PRHeadSHA, res.EvaluatedHeadSHA)
	}
	if strings.TrimSpace(approval.HumanReviewer) == "" {
		return fmt.Errorf("%w: human reviewer required", ErrPermissionRequired)
	}
	if strings.TrimSpace(approval.HumanMergedBy) == "" {
		return fmt.Errorf("%w: human merger required (automated merge is forbidden)", ErrPermissionRequired)
	}
	if res.Permission.RequiresExplicitOperatorApproval && !approval.ExplicitOperatorApproved {
		return fmt.Errorf("%w: explicit operator approval in the PR is required for this sensitive tool", ErrPermissionRequired)
	}
	if strings.TrimSpace(approval.ChangelogEntry) == "" {
		return fmt.Errorf("%w: changelog entry required with every pin change", ErrPermissionRequired)
	}
	return nil
}

// ApplyApprovedBump records an evaluated and human-approved bump in
// registry/tools.toml (StagePinRecord). It locates the full [[tool]] block
// regardless of field order (e.g. version before id), preserves inline
// comments and all other blocks, and verifies all four pin fields (version,
// sum, last_review, next_review) were updated.
func ApplyApprovedBump(toolsTOML []byte, res BumpResult, approval PRApproval, lastReview, nextReview string) ([]byte, error) {
	if err := ValidatePRApproval(res, approval); err != nil {
		return nil, err
	}
	newVersion := res.Candidate.Version
	newSum := res.Candidate.Sum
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
	start, end, found := findToolBlockRange(lines, res.ToolID)
	if !found {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTool, res.ToolID)
	}

	wantValues := map[string]string{
		fieldVersion:    newVersion,
		fieldSum:        newSum,
		fieldLastReview: lastReview,
		fieldNextReview: nextReview,
	}
	updatedFields := map[string]bool{}
	out := slices.Clone(lines)
	for i := start + 1; i < end; i++ {
		key, inlineComment, ok := parseTOMLAssignmentKeyAndComment(out[i])
		if !ok {
			continue
		}
		if newVal, managed := wantValues[key]; managed && !updatedFields[key] {
			out[i] = fmt.Sprintf(`%s = %q%s`, key, newVal, inlineComment)
			updatedFields[key] = true
		}
	}
	for _, reqField := range []string{fieldVersion, fieldSum, fieldLastReview, fieldNextReview} {
		if !updatedFields[reqField] {
			return nil, fmt.Errorf("tool %q block missing required field %q", res.ToolID, reqField)
		}
	}

	updated := []byte(strings.Join(out, "\n") + "\n")
	var decoded Tools
	md, err := toml.Decode(string(updated), &decoded)
	if err != nil {
		return nil, fmt.Errorf("re-decode updated tools.toml: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("updated tools.toml has unknown keys: %v", undecoded)
	}
	if decoded.SchemaVersion != 1 {
		return nil, fmt.Errorf("updated tools.toml schema_version = %d, want 1", decoded.SchemaVersion)
	}
	ids := make(map[string]bool, len(decoded.Entries))
	var foundUpdated bool
	for _, e := range decoded.Entries {
		if e.ID == res.ToolID {
			foundUpdated = true
			if err := validateEntryPinVersion(e.Kind, e.Version); err != nil {
				return nil, err
			}
			if err := validateEntryPinSum(e.Kind, e.Sum); err != nil {
				return nil, err
			}
			if entryErrs := checkEntry(e, ids); len(entryErrs) > 0 {
				return nil, fmt.Errorf("updated tool %q failed registry entry validation: %w", res.ToolID, errors.Join(entryErrs...))
			}
			continue
		}
		if ids[e.ID] {
			return nil, fmt.Errorf("updated tools.toml has duplicate registry id %q", e.ID)
		}
		ids[e.ID] = true
	}
	if !foundUpdated {
		return nil, fmt.Errorf("%w: %q missing after update", ErrUnknownTool, res.ToolID)
	}
	return updated, nil
}

func findToolBlockRange(lines []string, toolID string) (start, end int, found bool) {
	for i := 0; i < len(lines); i++ {
		if stripTOMLHeaderComment(lines[i]) != "[[tool]]" {
			continue
		}
		blockEnd := len(lines)
		for j := i + 1; j < len(lines); j++ {
			hdr := stripTOMLHeaderComment(lines[j])
			if strings.HasPrefix(hdr, "[") && strings.HasSuffix(hdr, "]") {
				blockEnd = j
				break
			}
		}
		for j := i + 1; j < blockEnd; j++ {
			t := strings.TrimSpace(lines[j])
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if k, rest, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == "id" {
				valPart, _ := splitTOMLValueAndComment(strings.TrimSpace(rest))
				if strings.Trim(strings.TrimSpace(valPart), `"`) == toolID {
					return i, blockEnd, true
				}
			}
		}
		i = blockEnd - 1
	}
	return 0, 0, false
}

func stripTOMLHeaderComment(raw string) string {
	val, _ := splitTOMLValueAndComment(strings.TrimSpace(raw))
	return strings.TrimSpace(val)
}

func parseTOMLAssignmentKeyAndComment(raw string) (key, inlineComment string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", "", false
	}
	k, rest, found := strings.Cut(trimmed, "=")
	if !found {
		return "", "", false
	}
	_, comment := splitTOMLValueAndComment(strings.TrimSpace(rest))
	return strings.TrimSpace(k), comment, true
}

func splitTOMLValueAndComment(rest string) (value, comment string) {
	inQuote := false
	escaped := false
	for i := 0; i < len(rest); i++ {
		ch := rest[i]
		if inQuote {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inQuote = false
			}
			continue
		}
		if ch == '"' {
			inQuote = true
			continue
		}
		if ch == '#' {
			// Preserve leading whitespace before '#'.
			wsStart := i
			for wsStart > 0 && (rest[wsStart-1] == ' ' || rest[wsStart-1] == '\t') {
				wsStart--
			}
			return rest[:wsStart], rest[wsStart:]
		}
	}
	return rest, ""
}
