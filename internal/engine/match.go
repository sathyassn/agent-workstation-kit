package engine

import (
	"cmp"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// DifferenceOrigin identifies the proven origin of a difference left out of
// the match digest, or OriginUnknown when no allowed origin could be proved
// (ADR 0005 section 5).
type DifferenceOrigin string

// Difference origins recognised by the match digest.
const (
	OriginOSSecurityUpdate    DifferenceOrigin = "os-security-update"
	OriginDPKGRepair          DifferenceOrigin = "dpkg-repair"
	OriginOSSecurityUpdateDep DifferenceOrigin = "os-security-update-dependency"
	OriginRetainedAutoDep     DifferenceOrigin = "retained-created-auto-dependency"
	OriginKitBaselineUpgrade  DifferenceOrigin = "kit-baseline-upgrade"
	OriginPackageManagerCache DifferenceOrigin = "package-manager-cache"
	OriginKitRecords          DifferenceOrigin = "kit-records"
	OriginUninstallOnly       DifferenceOrigin = "uninstall-only"
	OriginTimestamp           DifferenceOrigin = "timestamp"
	OriginProtectedAccess     DifferenceOrigin = "protected-access-closure"
	OriginHumanAccepted       DifferenceOrigin = "human-accepted"
	OriginUnmanageTombstone   DifferenceOrigin = "unmanage-tombstone"
	OriginUnknown             DifferenceOrigin = "unknown"
)

// AllDifferenceOrigins returns every DifferenceOrigin in a stable order.
func AllDifferenceOrigins() []DifferenceOrigin {
	return []DifferenceOrigin{
		OriginOSSecurityUpdate,
		OriginDPKGRepair,
		OriginOSSecurityUpdateDep,
		OriginRetainedAutoDep,
		OriginKitBaselineUpgrade,
		OriginPackageManagerCache,
		OriginKitRecords,
		OriginUninstallOnly,
		OriginTimestamp,
		OriginProtectedAccess,
		OriginHumanAccepted,
		OriginUnmanageTombstone,
		OriginUnknown,
	}
}

// Valid reports whether o is a known DifferenceOrigin.
func (o DifferenceOrigin) Valid() bool { return slices.Contains(AllDifferenceOrigins(), o) }

// String returns o as written in JSON and reports.
func (o DifferenceOrigin) String() string { return string(o) }

// UnmarshalText decodes a DifferenceOrigin and rejects unknown values.
func (o *DifferenceOrigin) UnmarshalText(b []byte) error {
	v := DifferenceOrigin(b)
	if !v.Valid() {
		return fmt.Errorf("%w: difference origin %q", contract.ErrUnknownValue, string(b))
	}
	*o = v
	return nil
}

// UnmarshalJSON decodes a DifferenceOrigin and rejects null and unknown values.
func (o *DifferenceOrigin) UnmarshalJSON(b []byte) error {
	if string(b) == jsonNullLiteral {
		return fmt.Errorf("%w: difference origin is null", contract.ErrUnknownValue)
	}
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("difference origin: %w", err)
	}
	return o.UnmarshalText([]byte(raw))
}

const (
	kitDirSuffix        = "/agent-workstation-kit"
	stagedKitPrefix     = "/opt/agent-workstation-kit"
	stagedFleetPrefix   = "/opt/agent-workstation-fleet"
	wildcardChars       = "*?["
	reportNoneLabel     = "(none)"
	snapshotCapturedKey = "captured_at"
)

// ProtectedAccessClosure records the exact remote-access path established by
// the last connectivity proof (the mesh-VPN SSH path) and its full dependency
// closure: packages, account, groups, keys, firewall rules and services
// (ADR 0005 section 5). Only the exact items listed here are exempted by the
// match digest, and the revert report prints them.
type ProtectedAccessClosure struct {
	ProofRunID      contract.RunID `json:"proof_run_id"`
	ProvenAt        time.Time      `json:"proven_at"`
	Path            string         `json:"path"`
	Packages        []string       `json:"packages,omitempty"`
	Account         string         `json:"account,omitempty"`
	AccountUID      *int           `json:"account_uid,omitempty"`
	AccountShell    string         `json:"account_shell,omitempty"`
	Groups          []string       `json:"groups,omitempty"`
	KeyPaths        []string       `json:"key_paths,omitempty"`
	AuthorizedKeys  []string       `json:"authorized_keys,omitempty"`
	FirewallRules   []string       `json:"firewall_rules,omitempty"`
	FirewallEnabled bool           `json:"firewall_enabled,omitempty"`
	Services        []string       `json:"services,omitempty"`
	SSHEnabled      bool           `json:"ssh_enabled,omitempty"`
	SSHSettings     []string       `json:"ssh_settings,omitempty"`
}

// IsEmpty reports whether c declares no protected-access items.
func (c *ProtectedAccessClosure) IsEmpty() bool {
	if c == nil {
		return true
	}
	return len(c.Packages) == 0 && c.Account == "" && c.AccountUID == nil &&
		c.AccountShell == "" && len(c.Groups) == 0 && len(c.KeyPaths) == 0 &&
		len(c.AuthorizedKeys) == 0 && len(c.FirewallRules) == 0 && !c.FirewallEnabled &&
		len(c.Services) == 0 && !c.SSHEnabled && len(c.SSHSettings) == 0
}

// Validate checks that c carries connectivity-proof provenance and contains
// only exact, non-wildcard identifiers and clean absolute key paths.
func (c *ProtectedAccessClosure) Validate() error {
	if c == nil || c.IsEmpty() {
		return nil
	}
	if err := platform.ValidateRunID(c.ProofRunID); err != nil {
		return fmt.Errorf("%w: proof_run_id: %w", ErrInvalidClosure, err)
	}
	if strings.TrimSpace(c.Path) == "" {
		return fmt.Errorf("%w: path description is required", ErrInvalidClosure)
	}
	if c.Account != "" {
		if strings.ContainsAny(c.Account, wildcardChars+" \t\r\n\x00:") {
			return fmt.Errorf("%w: invalid account %q", ErrInvalidClosure, c.Account)
		}
	}
	if c.AccountUID != nil && *c.AccountUID <= 0 {
		return fmt.Errorf("%w: invalid account_uid %d (must be positive)", ErrInvalidClosure, *c.AccountUID)
	}
	if c.AccountShell != "" {
		if strings.ContainsAny(c.AccountShell, wildcardChars) {
			return fmt.Errorf("%w: account_shell %q must not contain wildcards", ErrInvalidClosure, c.AccountShell)
		}
		if err := validateStatePath(c.AccountShell); err != nil {
			return fmt.Errorf("%w: account_shell: %w", ErrInvalidClosure, err)
		}
	}
	for _, pkg := range c.Packages {
		if pkg == "" || strings.ContainsAny(pkg, wildcardChars+" \t\r\n\x00") {
			return fmt.Errorf("%w: invalid package %q", ErrInvalidClosure, pkg)
		}
	}
	for _, grp := range c.Groups {
		if grp == "" || strings.ContainsAny(grp, wildcardChars+" \t\r\n\x00:") {
			return fmt.Errorf("%w: invalid group %q", ErrInvalidClosure, grp)
		}
	}
	for _, kp := range c.KeyPaths {
		if strings.ContainsAny(kp, wildcardChars) {
			return fmt.Errorf("%w: key path %q must not contain wildcards", ErrInvalidClosure, kp)
		}
		if err := validateStatePath(kp); err != nil {
			return fmt.Errorf("%w: key path: %w", ErrInvalidClosure, err)
		}
	}
	for _, ak := range c.AuthorizedKeys {
		trimmed := strings.TrimSpace(ak)
		if trimmed == "" || strings.ContainsAny(trimmed, wildcardChars+"\r\n\x00") {
			return fmt.Errorf("%w: invalid authorized key %q", ErrInvalidClosure, ak)
		}
	}
	for _, rule := range c.FirewallRules {
		r := strings.TrimSpace(rule)
		if r == "" || strings.ContainsAny(r, wildcardChars+"\r\n\x00") {
			return fmt.Errorf("%w: invalid firewall rule %q", ErrInvalidClosure, rule)
		}
	}
	for _, svc := range c.Services {
		if svc == "" || strings.ContainsAny(svc, wildcardChars+" \t\r\n\x00") {
			return fmt.Errorf("%w: invalid service %q", ErrInvalidClosure, svc)
		}
	}
	for _, key := range c.SSHSettings {
		if key == "" || strings.ContainsAny(key, wildcardChars+" \t\r\n\x00") {
			return fmt.Errorf("%w: invalid ssh setting %q", ErrInvalidClosure, key)
		}
	}
	return nil
}

func (c *ProtectedAccessClosure) normalise() *ProtectedAccessClosure {
	if c == nil || c.IsEmpty() {
		return nil
	}
	rules := make([]string, 0, len(c.FirewallRules))
	for _, r := range c.FirewallRules {
		rules = append(rules, strings.TrimSpace(r))
	}
	keys := make([]string, 0, len(c.AuthorizedKeys))
	for _, k := range c.AuthorizedKeys {
		keys = append(keys, strings.TrimSpace(k))
	}
	var uidCopy *int
	if c.AccountUID != nil {
		u := *c.AccountUID
		uidCopy = &u
	}
	return &ProtectedAccessClosure{
		ProofRunID:      c.ProofRunID,
		ProvenAt:        c.ProvenAt.UTC(),
		Path:            strings.TrimSpace(c.Path),
		Packages:        sortUniqueStrings(c.Packages),
		Account:         c.Account,
		AccountUID:      uidCopy,
		AccountShell:    c.AccountShell,
		Groups:          sortUniqueStrings(c.Groups),
		KeyPaths:        sortUniqueStrings(c.KeyPaths),
		AuthorizedKeys:  sortUniqueStrings(keys),
		FirewallRules:   sortUniqueStrings(rules),
		FirewallEnabled: c.FirewallEnabled,
		Services:        sortUniqueStrings(c.Services),
		SSHEnabled:      c.SSHEnabled,
		SSHSettings:     sortUniqueStrings(c.SSHSettings),
	}
}

func (c *ProtectedAccessClosure) hasPackage(mgr contract.PackageManager, name string) bool {
	if c == nil {
		return false
	}
	return slices.Contains(c.Packages, name) || slices.Contains(c.Packages, pkgKey(mgr, name))
}

func (c *ProtectedAccessClosure) hasGroup(name string) bool {
	return c != nil && slices.Contains(c.Groups, name)
}

func (c *ProtectedAccessClosure) hasKeyPath(path string) bool {
	return c != nil && slices.Contains(c.KeyPaths, path)
}

func (c *ProtectedAccessClosure) hasAuthorizedKey(key string) bool {
	return c != nil && slices.Contains(c.AuthorizedKeys, key)
}

func (c *ProtectedAccessClosure) hasFirewallRule(spec string) bool {
	return c != nil && slices.Contains(c.FirewallRules, spec)
}

func (c *ProtectedAccessClosure) hasService(mgr contract.ServiceManager, name string) bool {
	if c == nil {
		return false
	}
	return slices.Contains(c.Services, name) || slices.Contains(c.Services, svcKey(mgr, name))
}

func (c *ProtectedAccessClosure) hasSSHSetting(key string) bool {
	return c != nil && slices.Contains(c.SSHSettings, key)
}

func (c *ProtectedAccessClosure) proofDetail() string {
	return fmt.Sprintf("protected-access closure (proof run %s, path %s)", c.ProofRunID, c.Path)
}

// Format renders c as deterministic plain-text lines for revert previews and
// match reports (TSK-019 AC-2).
func (c *ProtectedAccessClosure) Format() string {
	if c == nil || c.IsEmpty() {
		return "Protected-access closure: " + reportNoneLabel + "\n"
	}
	n := c.normalise()
	lines := []string{
		fmt.Sprintf("Protected-access closure (proof run %s, path: %s):", n.ProofRunID, n.Path),
	}
	if !n.ProvenAt.IsZero() {
		lines = append(lines, "  Proven at:        "+n.ProvenAt.Format(time.RFC3339))
	}
	if n.Account != "" {
		lines = append(lines, "  Account:          "+n.Account)
	}
	if n.AccountUID != nil {
		lines = append(lines, "  Account UID:      "+strconv.Itoa(*n.AccountUID))
	}
	if n.AccountShell != "" {
		lines = append(lines, "  Account shell:    "+n.AccountShell)
	}
	if len(n.Groups) > 0 {
		lines = append(lines, "  Groups:           "+strings.Join(n.Groups, ", "))
	}
	if len(n.Packages) > 0 {
		lines = append(lines, "  Packages:         "+strings.Join(n.Packages, ", "))
	}
	if len(n.KeyPaths) > 0 {
		lines = append(lines, "  Key paths:        "+strings.Join(n.KeyPaths, ", "))
	}
	if len(n.AuthorizedKeys) > 0 {
		lines = append(lines, "  Authorized keys:  "+strconv.Itoa(len(n.AuthorizedKeys))+" listed")
	}
	if n.FirewallEnabled || len(n.FirewallRules) > 0 {
		lines = append(lines, "  Firewall enabled: "+strconv.FormatBool(n.FirewallEnabled))
	}
	if len(n.FirewallRules) > 0 {
		lines = append(lines, "  Firewall rules:   "+strings.Join(n.FirewallRules, "; "))
	}
	if len(n.Services) > 0 {
		lines = append(lines, "  Services:         "+strings.Join(n.Services, ", "))
	}
	if n.SSHEnabled || len(n.SSHSettings) > 0 {
		lines = append(lines, "  SSH enabled:      "+strconv.FormatBool(n.SSHEnabled))
	}
	if len(n.SSHSettings) > 0 {
		lines = append(lines, "  SSH settings:     "+strings.Join(n.SSHSettings, ", "))
	}
	return strings.Join(lines, "\n") + "\n"
}

// AcceptedException records a human-accepted difference or an unmanage
// tombstone exception bound strictly to one target and its exact before and
// after values (ADR 0005 section 5, SPC-001 "No lock-in").
type AcceptedException struct {
	Kind       LedgerItemKind   `json:"kind"`
	Target     string           `json:"target"`
	Before     string           `json:"before"`
	After      string           `json:"after"`
	Origin     DifferenceOrigin `json:"origin"`
	Reason     string           `json:"reason"`
	AcceptedBy string           `json:"accepted_by,omitempty"`
	AcceptedAt time.Time        `json:"accepted_at,omitempty"`
	Unit       contract.UnitID  `json:"unit,omitempty"`
}

func (e AcceptedException) validate() error {
	if !e.Kind.Valid() {
		return fmt.Errorf("%w: accepted exception invalid kind %q", ErrInvalidOptions, e.Kind)
	}
	if e.Target == "" {
		return fmt.Errorf("%w: accepted exception missing target", ErrInvalidOptions)
	}
	if e.Origin != OriginHumanAccepted && e.Origin != OriginUnmanageTombstone {
		return fmt.Errorf("%w: accepted exception origin %q must be %q or %q",
			ErrInvalidOptions, e.Origin, OriginHumanAccepted, OriginUnmanageTombstone)
	}
	if strings.TrimSpace(e.Reason) == "" {
		return fmt.Errorf("%w: accepted exception for %q missing reason", ErrInvalidOptions, e.Target)
	}
	return nil
}

// MatchOptions supplies the proven evidence and allowed path scopes used by
// CompareMatchDigest.
type MatchOptions struct {
	// OS selects platform-specific cache and kit-record paths ("linux" or
	// "darwin"). Empty defaults to runtime.GOOS.
	OS string
	// BaselineLabel records whether the baseline was pre-kit or as-found.
	BaselineLabel contract.BaselineLabel
	// Ledger holds the kit's cumulative ownership ledger.
	Ledger *OwnershipLedger
	// Provenance holds package manager history and external reverse-dependency
	// records.
	Provenance *PackageProvenance
	// ProtectedAccess holds the proven remote-access closure exempted by
	// revert.
	ProtectedAccess *ProtectedAccessClosure
	// AcceptedExceptions holds explicit human acceptances and unmanage
	// tombstones.
	AcceptedExceptions []AcceptedException
	// DayZeroPaths lists the exact day-zero kit copy and agent CLI paths in
	// the setup user's home (uninstall-only items, ADR 0005 section 9).
	DayZeroPaths []string
	// AccountStateDir and AccountRunDir optionally name account-local kit
	// state and run directories (must end with "/agent-workstation-kit").
	AccountStateDir string
	AccountRunDir   string
	// ExtraCachePrefixes optionally lists additional package-manager cache
	// prefixes (such as a user's Homebrew cache dir). Package-database paths
	// are refused.
	ExtraCachePrefixes []string
}

// Difference describes one item that differed between the baseline and the
// current host state, together with its proven origin (or OriginUnknown).
type Difference struct {
	Kind   LedgerItemKind   `json:"kind"`
	Target string           `json:"target"`
	Change OwnershipKind    `json:"change"`
	Before string           `json:"before,omitempty"`
	After  string           `json:"after,omitempty"`
	Origin DifferenceOrigin `json:"origin"`
	Proof  string           `json:"proof,omitempty"`
}

// MatchReport is the complete result of comparing a host's current state
// against its baseline via both the full state digest and the match digest.
type MatchReport struct {
	Matched                 bool                    `json:"matched"`
	BaselineLabel           contract.BaselineLabel  `json:"baseline_label,omitempty"`
	BaselineStateDigest     contract.Digest         `json:"baseline_state_digest"`
	CurrentStateDigest      contract.Digest         `json:"current_state_digest"`
	BaselineMatchDigest     contract.Digest         `json:"baseline_match_digest"`
	CurrentMatchDigest      contract.Digest         `json:"current_match_digest"`
	Coverage                []string                `json:"coverage"`
	ProtectedAccess         *ProtectedAccessClosure `json:"protected_access,omitempty"`
	ProtectedAccessExempted []Difference            `json:"protected_access_exempted,omitempty"`
	Exempted                []Difference            `json:"exempted"`
	Unexplained             []Difference            `json:"unexplained"`
}

// Format renders r as a human-readable revert/match report showing both
// digests, the baseline label, the exact coverage list, the protected-access
// closure, every left-out difference with its origin, and every unexplained
// difference (ADR 0005 section 5, TSK-019 AC-1 and AC-2).
func (r MatchReport) Format() string {
	status := "FAIL"
	if r.Matched {
		status = "PASS"
	}
	lines := []string{
		"Baseline match digest: " + status,
	}
	if r.BaselineLabel == contract.BaselineLabelAsFound {
		lines = append(lines, "Baseline label: as-found (not the pre-kit state)")
	} else if r.BaselineLabel != "" {
		lines = append(lines, "Baseline label: "+string(r.BaselineLabel))
	}
	lines = append(lines,
		"Match digest (baseline): "+string(r.BaselineMatchDigest),
		"Match digest (current):  "+string(r.CurrentMatchDigest),
		"State digest (baseline): "+string(r.BaselineStateDigest)+" (for information)",
		"State digest (current):  "+string(r.CurrentStateDigest)+" (for information)",
	)
	if len(r.Coverage) > 0 {
		lines = append(lines, "Covered state (and nothing else): "+strings.Join(r.Coverage, "; "))
	}
	lines = append(lines, strings.TrimSuffix(r.ProtectedAccess.Format(), "\n"))
	if len(r.ProtectedAccessExempted) > 0 {
		lines = append(lines, "Exempted by protected-access closure:")
		for _, d := range r.ProtectedAccessExempted {
			lines = append(lines, formatDiffLine(d))
		}
	}
	if len(r.Exempted) == 0 {
		lines = append(lines, "Left-out differences: "+reportNoneLabel)
	} else {
		lines = append(lines, "Left-out differences (with proven origins):")
		for _, d := range r.Exempted {
			lines = append(lines, formatDiffLine(d))
		}
	}
	if len(r.Unexplained) > 0 {
		lines = append(lines, "Unexplained differences (match failed):")
		for _, d := range r.Unexplained {
			lines = append(lines, formatDiffLine(d))
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func formatDiffLine(d Difference) string {
	line := fmt.Sprintf("  - [%s] %s (%s): origin=%s", d.Kind, d.Target, d.Change, d.Origin)
	if d.Before != "" || d.After != "" {
		line += fmt.Sprintf(" [%s -> %s]", d.Before, d.After)
	}
	if d.Proof != "" {
		line += fmt.Sprintf(" (%s)", d.Proof)
	}
	return line
}

type projectedState struct {
	CapturedAt *time.Time              `json:"captured_at,omitempty"`
	Packages   []projectedPackage      `json:"packages"`
	Accounts   []contract.AccountEntry `json:"accounts"`
	Groups     []contract.GroupEntry   `json:"groups"`
	Hostname   contract.HostnameView   `json:"hostname"`
	Services   []contract.ServiceEntry `json:"services"`
	Firewall   contract.FirewallView   `json:"firewall"`
	SSH        contract.SSHView        `json:"ssh"`
	Files      []contract.FileEntry    `json:"files"`
}

type projectedPackage struct {
	Manager     contract.PackageManager `json:"manager"`
	Name        string                  `json:"name"`
	Version     string                  `json:"version,omitempty"`
	Mark        contract.PackageMark    `json:"mark"`
	InstalledAt *time.Time              `json:"installed_at,omitempty"`
}

func toProjectedPackage(p contract.PackageEntry, omitVersion, omitTime bool) projectedPackage {
	out := projectedPackage{
		Manager:     p.Manager,
		Name:        p.Name,
		Version:     p.Version,
		Mark:        p.Mark,
		InstalledAt: p.InstalledAt,
	}
	if omitVersion {
		out.Version = ""
	}
	if omitTime {
		out.InstalledAt = nil
	}
	return out
}

type validatedMatchOpts struct {
	osName        string
	ledger        *OwnershipLedger
	prov          *PackageProvenance
	closure       *ProtectedAccessClosure
	exceptions    []AcceptedException
	cachePrefixes []string
	kitPrefixes   []string
	uninstallPath []string
}

func validateMatchOptions(opts MatchOptions) (validatedMatchOpts, error) {
	osName := opts.OS
	if osName == "" {
		osName = runtime.GOOS
	}
	if osName != platform.Linux && osName != platform.Darwin {
		return validatedMatchOpts{}, fmt.Errorf("%w: unsupported OS %q", ErrInvalidOptions, osName)
	}
	if opts.BaselineLabel != "" && !opts.BaselineLabel.Valid() {
		return validatedMatchOpts{}, fmt.Errorf("%w: invalid baseline label %q", ErrInvalidOptions, opts.BaselineLabel)
	}
	if err := opts.ProtectedAccess.Validate(); err != nil {
		return validatedMatchOpts{}, err
	}
	for _, exc := range opts.AcceptedExceptions {
		if err := exc.validate(); err != nil {
			return validatedMatchOpts{}, err
		}
	}

	caches := defaultCachePrefixes(osName)
	for _, p := range opts.ExtraCachePrefixes {
		if err := validateStatePath(p); err != nil {
			return validatedMatchOpts{}, fmt.Errorf("%w: extra cache prefix: %w", ErrInvalidOptions, err)
		}
		if isTopLevelSystemDir(p) || isPackageDBPathForOS(p, osName) {
			return validatedMatchOpts{}, fmt.Errorf("%w: cache prefix %q is unsafe or overlaps a package database", ErrInvalidOptions, p)
		}
		caches = append(caches, p)
	}

	kitRecs := defaultKitRecordPrefixes(osName)
	for _, dir := range []string{opts.AccountStateDir, opts.AccountRunDir} {
		if dir == "" {
			continue
		}
		if err := validateStatePath(dir); err != nil {
			return validatedMatchOpts{}, fmt.Errorf("%w: account kit dir: %w", ErrInvalidOptions, err)
		}
		if !strings.HasSuffix(dir, kitDirSuffix) {
			return validatedMatchOpts{}, fmt.Errorf("%w: account kit dir %q must end with %q", ErrInvalidOptions, dir, kitDirSuffix)
		}
		kitRecs = append(kitRecs, dir)
	}

	uninstall := []string{stagedKitPrefix, stagedFleetPrefix}
	for _, p := range opts.DayZeroPaths {
		if err := validateStatePath(p); err != nil {
			return validatedMatchOpts{}, fmt.Errorf("%w: day-zero path: %w", ErrInvalidOptions, err)
		}
		if isTopLevelSystemDir(p) {
			return validatedMatchOpts{}, fmt.Errorf("%w: day-zero path %q is too broad", ErrInvalidOptions, p)
		}
		uninstall = append(uninstall, p)
	}

	return validatedMatchOpts{
		osName:        osName,
		ledger:        opts.Ledger,
		prov:          opts.Provenance,
		closure:       opts.ProtectedAccess.normalise(),
		exceptions:    slices.Clone(opts.AcceptedExceptions),
		cachePrefixes: sortUniqueStrings(caches),
		kitPrefixes:   sortUniqueStrings(kitRecs),
		uninstallPath: sortUniqueStrings(uninstall),
	}, nil
}

func defaultCachePrefixes(osName string) []string {
	if osName == platform.Darwin {
		return []string{
			"/Library/Caches/Homebrew",
			"/opt/homebrew/var/homebrew/locks",
			"/usr/local/var/homebrew/locks",
		}
	}
	return []string{
		aptCachePrefix,
		"/var/lib/apt/lists",
	}
}

func defaultKitRecordPrefixes(osName string) []string {
	if osName == platform.Darwin {
		return []string{
			"/Library/Application Support/agent-workstation-kit",
			"/Library/Logs/agent-workstation-kit",
		}
	}
	return []string{
		"/var/lib/agent-workstation-kit",
		"/run/agent-workstation-kit",
		"/var/backups/agent-workstation-kit",
		"/var/log/agent-workstation-kit",
	}
}

func isTopLevelSystemDir(p string) bool {
	switch p {
	case "/", "/etc", "/usr", "/var", "/opt", "/home", "/Users", "/Library", "/System", "/bin", "/sbin", "/tmp":
		return true
	default:
		return false
	}
}

func pathUnderAny(path string, prefixes []string) (string, bool) {
	for _, pref := range prefixes {
		if path == pref || strings.HasPrefix(path, pref+"/") {
			return pref, true
		}
	}
	return "", false
}

func (v validatedMatchOpts) matchAccepted(kind LedgerItemKind, target, before, after string) (AcceptedException, bool) {
	for _, exc := range v.exceptions {
		if exc.Kind == kind && exc.Target == target && exc.Before == before && exc.After == after {
			return exc, true
		}
	}
	return AcceptedException{}, false
}

// CompareMatchDigest compares current against baseline using both the full
// StateDigest and the MatchDigest (ADR 0005 section 5).
//
// Only the exact listed differences with proven origins, the exact
// ProtectedAccessClosure, and explicitly bound AcceptedExceptions are left out
// of the match digest. Every left-out difference is reported with its origin;
// any unexplained difference fails the match.
func CompareMatchDigest(baseline, current contract.StateView, opts MatchOptions) (MatchReport, error) {
	bNorm, err := NormaliseStateView(baseline)
	if err != nil {
		return MatchReport{}, fmt.Errorf("baseline state view: %w", err)
	}
	cNorm, err := NormaliseStateView(current)
	if err != nil {
		return MatchReport{}, fmt.Errorf("current state view: %w", err)
	}
	vopts, err := validateMatchOptions(opts)
	if err != nil {
		return MatchReport{}, err
	}

	bStateDigest, err := canonicalJSONDigest(bNorm)
	if err != nil {
		return MatchReport{}, err
	}
	cStateDigest, err := canonicalJSONDigest(cNorm)
	if err != nil {
		return MatchReport{}, err
	}

	bProj := projectedState{
		Packages: []projectedPackage{},
		Accounts: []contract.AccountEntry{},
		Groups:   []contract.GroupEntry{},
		Services: []contract.ServiceEntry{},
		Firewall: contract.FirewallView{Rules: []contract.FirewallRule{}},
		Files:    []contract.FileEntry{},
	}
	cProj := projectedState{
		Packages: []projectedPackage{},
		Accounts: []contract.AccountEntry{},
		Groups:   []contract.GroupEntry{},
		Services: []contract.ServiceEntry{},
		Firewall: contract.FirewallView{Rules: []contract.FirewallRule{}},
		Files:    []contract.FileEntry{},
	}

	var exempted, paExempted, unexplained []Difference
	addExempt := func(d Difference) {
		exempted = append(exempted, d)
		if d.Origin == OriginProtectedAccess {
			paExempted = append(paExempted, d)
		}
	}
	addUnexplained := func(d Difference) {
		d.Origin = OriginUnknown
		unexplained = append(unexplained, d)
	}

	// 1. Snapshot capture timestamp.
	if !sameTimePtr(bNorm.CapturedAt, cNorm.CapturedAt) {
		addExempt(Difference{
			Kind:   ItemSnapshot,
			Target: snapshotCapturedKey,
			Change: OwnershipChanged,
			Before: formatTimePtr(bNorm.CapturedAt),
			After:  formatTimePtr(cNorm.CapturedAt),
			Origin: OriginTimestamp,
			Proof:  "snapshot capture timestamp",
		})
	} else {
		bProj.CapturedAt = bNorm.CapturedAt
		cProj.CapturedAt = cNorm.CapturedAt
	}

	// 2. Packages.
	comparePackages(bNorm.Packages, cNorm.Packages, vopts, &bProj.Packages, &cProj.Packages, addExempt, addUnexplained)

	// 3. Accounts.
	compareAccounts(bNorm.Accounts, cNorm.Accounts, vopts, &bProj.Accounts, &cProj.Accounts, addExempt, addUnexplained)

	// 4. Groups.
	compareGroups(bNorm.Groups, cNorm.Groups, vopts, &bProj.Groups, &cProj.Groups, addExempt, addUnexplained)

	// 5. Hostname.
	compareHostname(bNorm.Hostname, cNorm.Hostname, vopts, &bProj.Hostname, &cProj.Hostname, addExempt, addUnexplained)

	// 6. Services, masks and launchd jobs.
	compareServices(bNorm.Services, cNorm.Services, vopts, &bProj.Services, &cProj.Services, addExempt, addUnexplained)

	// 7. Firewall.
	compareFirewall(bNorm.Firewall, cNorm.Firewall, vopts, &bProj.Firewall, &cProj.Firewall, addExempt, addUnexplained)

	// 8. SSH.
	compareSSH(bNorm.SSH, cNorm.SSH, vopts, &bProj.SSH, &cProj.SSH, addExempt, addUnexplained)

	// 9. Files (/etc/hosts, sudoers.d, declared /etc paths, SSH keys/config, user files).
	compareFiles(bNorm.Files, cNorm.Files, vopts, &bProj.Files, &cProj.Files, addExempt, addUnexplained)

	sortDifferences(exempted)
	sortDifferences(paExempted)
	sortDifferences(unexplained)
	if exempted == nil {
		exempted = []Difference{}
	}
	if unexplained == nil {
		unexplained = []Difference{}
	}

	bMatchDigest, err := canonicalJSONDigest(bProj)
	if err != nil {
		return MatchReport{}, err
	}
	cMatchDigest, err := canonicalJSONDigest(cProj)
	if err != nil {
		return MatchReport{}, err
	}

	return MatchReport{
		Matched:                 len(unexplained) == 0 && bMatchDigest == cMatchDigest,
		BaselineLabel:           opts.BaselineLabel,
		BaselineStateDigest:     bStateDigest,
		CurrentStateDigest:      cStateDigest,
		BaselineMatchDigest:     bMatchDigest,
		CurrentMatchDigest:      cMatchDigest,
		Coverage:                contract.BaselineCoverage(),
		ProtectedAccess:         vopts.closure,
		ProtectedAccessExempted: paExempted,
		Exempted:                exempted,
		Unexplained:             unexplained,
	}, nil
}

func comparePackages(
	base, cur []contract.PackageEntry,
	opts validatedMatchOpts,
	bOut, cOut *[]projectedPackage,
	addExempt, addUnexplained func(Difference),
) {
	bMap := make(map[string]contract.PackageEntry, len(base))
	keys := make([]string, 0, len(base)+len(cur))
	for _, p := range base {
		k := pkgKey(p.Manager, p.Name)
		bMap[k] = p
		keys = append(keys, k)
	}
	cMap := make(map[string]contract.PackageEntry, len(cur))
	for _, p := range cur {
		k := pkgKey(p.Manager, p.Name)
		cMap[k] = p
		if _, ok := bMap[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	for _, k := range keys {
		b, inB := bMap[k]
		c, inC := cMap[k]
		switch {
		case inB && inC:
			if b.Version == c.Version && b.Mark == c.Mark {
				omitTime := !sameTimePtr(b.InstalledAt, c.InstalledAt)
				if omitTime {
					addExempt(Difference{
						Kind:   ItemPackage,
						Target: k,
						Change: OwnershipChanged,
						Before: formatTimePtr(b.InstalledAt),
						After:  formatTimePtr(c.InstalledAt),
						Origin: OriginTimestamp,
						Proof:  "package installed_at timestamp",
					})
				}
				*bOut = append(*bOut, toProjectedPackage(b, false, omitTime))
				*cOut = append(*cOut, toProjectedPackage(c, false, omitTime))
				continue
			}
			bSum, cSum := formatPackageSummary(b), formatPackageSummary(c)
			if opts.closure.hasPackage(c.Manager, c.Name) {
				addExempt(Difference{
					Kind: ItemPackage, Target: k, Change: OwnershipChanged,
					Before: bSum, After: cSum,
					Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
				})
				continue
			}
			if b.Mark == c.Mark && b.Version != c.Version {
				if origin, proof, ok := opts.prov.proveBaselinePackageVersionChange(b, c, opts.ledger); ok {
					addExempt(Difference{
						Kind: ItemPackage, Target: k, Change: OwnershipChanged,
						Before: bSum, After: cSum, Origin: origin, Proof: proof,
					})
					*bOut = append(*bOut, toProjectedPackage(b, true, true))
					*cOut = append(*cOut, toProjectedPackage(c, true, true))
					continue
				}
			}
			if exc, ok := opts.matchAccepted(ItemPackage, k, bSum, cSum); ok {
				addExempt(Difference{
					Kind: ItemPackage, Target: k, Change: OwnershipChanged,
					Before: bSum, After: cSum, Origin: exc.Origin, Proof: formatExceptionProof(exc),
				})
				continue
			}
			*bOut = append(*bOut, toProjectedPackage(b, false, false))
			*cOut = append(*cOut, toProjectedPackage(c, false, false))
			addUnexplained(Difference{
				Kind: ItemPackage, Target: k, Change: OwnershipChanged,
				Before: bSum, After: cSum,
				Proof: unexplainedPkgChangeReason(b, c),
			})

		case !inB && inC:
			cSum := formatPackageSummary(c)
			change := OwnershipCreated
			if c.Mark == contract.PackageMarkAuto {
				change = OwnershipCreatedAuto
			}
			if opts.closure.hasPackage(c.Manager, c.Name) {
				addExempt(Difference{
					Kind: ItemPackage, Target: k, Change: change,
					Before: stateAbsentLabel, After: cSum,
					Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
				})
				continue
			}
			if c.Mark == contract.PackageMarkAuto {
				if proof, ok := opts.prov.proveSecurityUpdateAutoDep(c, bMap); ok {
					addExempt(Difference{
						Kind: ItemPackage, Target: k, Change: OwnershipCreatedAuto,
						Before: stateAbsentLabel, After: cSum,
						Origin: OriginOSSecurityUpdateDep, Proof: proof,
					})
					continue
				}
				var revDeps map[string][]string
				if opts.prov != nil {
					revDeps = opts.prov.ExternalReverseDeps
				}
				if extDeps, ok := opts.ledger.ShouldRetainAutoPackage(c.Manager, c.Name, revDeps); ok {
					addExempt(Difference{
						Kind: ItemPackage, Target: k, Change: OwnershipCreatedAuto,
						Before: stateAbsentLabel, After: cSum,
						Origin: OriginRetainedAutoDep,
						Proof:  fmt.Sprintf("created-auto in ledger; external dependants: %s", strings.Join(extDeps, ", ")),
					})
					continue
				}
			}
			if exc, ok := opts.matchAccepted(ItemPackage, k, stateAbsentLabel, cSum); ok {
				addExempt(Difference{
					Kind: ItemPackage, Target: k, Change: change,
					Before: stateAbsentLabel, After: cSum,
					Origin: exc.Origin, Proof: formatExceptionProof(exc),
				})
				continue
			}
			*cOut = append(*cOut, toProjectedPackage(c, false, false))
			addUnexplained(Difference{
				Kind: ItemPackage, Target: k, Change: change,
				Before: stateAbsentLabel, After: cSum,
				Proof: "unproven package addition",
			})

		case inB && !inC:
			bSum := formatPackageSummary(b)
			if exc, ok := opts.matchAccepted(ItemPackage, k, bSum, stateAbsentLabel); ok {
				addExempt(Difference{
					Kind: ItemPackage, Target: k, Change: OwnershipRemoved,
					Before: bSum, After: stateAbsentLabel,
					Origin: exc.Origin, Proof: formatExceptionProof(exc),
				})
				continue
			}
			*bOut = append(*bOut, toProjectedPackage(b, false, false))
			addUnexplained(Difference{
				Kind: ItemPackage, Target: k, Change: OwnershipRemoved,
				Before: bSum, After: stateAbsentLabel,
				Proof: "baseline package missing",
			})
		}
	}
}

func unexplainedPkgChangeReason(b, c contract.PackageEntry) string {
	if b.Mark != c.Mark {
		return fmt.Sprintf("package mark changed (%s -> %s)", b.Mark, c.Mark)
	}
	if c.Manager == contract.PackageManagerBrew {
		return "Homebrew keeps no requester log; upgrade not in kit ledger"
	}
	return "no proven unattended-upgrades, dpkg-repair or kit-ledger origin"
}

func compareAccounts(
	base, cur []contract.AccountEntry,
	opts validatedMatchOpts,
	bOut, cOut *[]contract.AccountEntry,
	addExempt, addUnexplained func(Difference),
) {
	bMap := make(map[string]contract.AccountEntry, len(base))
	names := make([]string, 0, len(base)+len(cur))
	for _, a := range base {
		bMap[a.Name] = a
		names = append(names, a.Name)
	}
	cMap := make(map[string]contract.AccountEntry, len(cur))
	for _, a := range cur {
		cMap[a.Name] = a
		if _, ok := bMap[a.Name]; !ok {
			names = append(names, a.Name)
		}
	}
	slices.Sort(names)

	for _, name := range names {
		b, inB := bMap[name]
		c, inC := cMap[name]
		if inB && inC && sameAccountEntry(b, c) {
			*bOut = append(*bOut, b)
			*cOut = append(*cOut, c)
			continue
		}
		change := OwnershipChanged
		bSum, cSum := stateAbsentLabel, stateAbsentLabel
		if !inB {
			change = OwnershipCreated
			cSum = formatAccountSummary(c)
		} else if !inC {
			change = OwnershipRemoved
			bSum = formatAccountSummary(b)
		} else {
			bSum, cSum = formatAccountSummary(b), formatAccountSummary(c)
		}
		// Protected-access account exemption is exact:
		//   - For an existing baseline account, UID/GID/Home/Shell must remain
		//     unchanged and only additions in closure.Groups / closure.AuthorizedKeys
		//     are exempted.
		//   - For a newly created closure account, UID must be positive (and
		//     match AccountUID when pinned), Shell must match AccountShell when
		//     pinned, and every group / authorized key must be listed in closure.
		if inC && closureExemptsAccount(b, inB, c, opts.closure) {
			addExempt(Difference{
				Kind: ItemAccount, Target: name, Change: change,
				Before: bSum, After: cSum,
				Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
			})
			if inB {
				*bOut = append(*bOut, b)
				*cOut = append(*cOut, b)
			}
			continue
		}
		if exc, ok := opts.matchAccepted(ItemAccount, name, bSum, cSum); ok {
			addExempt(Difference{
				Kind: ItemAccount, Target: name, Change: change,
				Before: bSum, After: cSum, Origin: exc.Origin, Proof: formatExceptionProof(exc),
			})
			continue
		}
		if inB {
			*bOut = append(*bOut, b)
		}
		if inC {
			*cOut = append(*cOut, c)
		}
		addUnexplained(Difference{
			Kind: ItemAccount, Target: name, Change: change,
			Before: bSum, After: cSum, Proof: "account differs from baseline",
		})
	}
}

func compareGroups(
	base, cur []contract.GroupEntry,
	opts validatedMatchOpts,
	bOut, cOut *[]contract.GroupEntry,
	addExempt, addUnexplained func(Difference),
) {
	bMap := make(map[string]contract.GroupEntry, len(base))
	names := make([]string, 0, len(base)+len(cur))
	for _, g := range base {
		bMap[g.Name] = g
		names = append(names, g.Name)
	}
	cMap := make(map[string]contract.GroupEntry, len(cur))
	for _, g := range cur {
		cMap[g.Name] = g
		if _, ok := bMap[g.Name]; !ok {
			names = append(names, g.Name)
		}
	}
	slices.Sort(names)

	for _, name := range names {
		b, inB := bMap[name]
		c, inC := cMap[name]
		if inB && inC && sameGroupEntry(b, c) {
			*bOut = append(*bOut, b)
			*cOut = append(*cOut, c)
			continue
		}
		change := OwnershipChanged
		bSum, cSum := stateAbsentLabel, stateAbsentLabel
		if !inB {
			change = OwnershipCreated
			cSum = formatGroupSummary(c)
		} else if !inC {
			change = OwnershipRemoved
			bSum = formatGroupSummary(b)
		} else {
			bSum, cSum = formatGroupSummary(b), formatGroupSummary(c)
		}

		// Protected-access group exemption is exact: either a newly created
		// closure group containing at most the closure account, or an existing
		// closure group with ONLY the closure account added as a member.
		if inC && opts.closure.hasGroup(name) {
			if !inB && groupMembersWithinClosureAccount(c.Members, opts.closure.Account) {
				addExempt(Difference{
					Kind: ItemGroup, Target: name, Change: OwnershipCreated,
					Before: stateAbsentLabel, After: cSum,
					Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
				})
				continue
			}
			if inB && b.GID == c.GID && opts.closure.Account != "" {
				wantMembers := sortUniqueStrings(append(slices.Clone(b.Members), opts.closure.Account))
				if slices.Equal(c.Members, wantMembers) {
					addExempt(Difference{
						Kind: ItemGroup, Target: name, Change: OwnershipChanged,
						Before: bSum, After: cSum,
						Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
					})
					*bOut = append(*bOut, b)
					*cOut = append(*cOut, b)
					continue
				}
			}
		}

		if exc, ok := opts.matchAccepted(ItemGroup, name, bSum, cSum); ok {
			addExempt(Difference{
				Kind: ItemGroup, Target: name, Change: change,
				Before: bSum, After: cSum, Origin: exc.Origin, Proof: formatExceptionProof(exc),
			})
			continue
		}
		if inB {
			*bOut = append(*bOut, b)
		}
		if inC {
			*cOut = append(*cOut, c)
		}
		addUnexplained(Difference{
			Kind: ItemGroup, Target: name, Change: change,
			Before: bSum, After: cSum, Proof: "group differs from baseline",
		})
	}
}

func closureExemptsAccount(b contract.AccountEntry, inB bool, c contract.AccountEntry, closure *ProtectedAccessClosure) bool {
	if closure == nil || closure.Account == "" || closure.Account != c.Name {
		return false
	}
	if !inB {
		if c.UID <= 0 {
			return false
		}
		if closure.AccountUID != nil && c.UID != *closure.AccountUID {
			return false
		}
		if closure.AccountShell != "" && c.Shell != closure.AccountShell {
			return false
		}
		for _, g := range c.Groups {
			if !closure.hasGroup(g) {
				return false
			}
		}
		for _, k := range c.AuthorizedKeys {
			if !closure.hasAuthorizedKey(k) {
				return false
			}
		}
		return true
	}
	if b.UID != c.UID || b.GID != c.GID || b.Home != c.Home || b.Shell != c.Shell {
		return false
	}
	return sliceChangesWithinAllowed(b.Groups, c.Groups, closure.hasGroup) &&
		sliceChangesWithinAllowed(b.AuthorizedKeys, c.AuthorizedKeys, closure.hasAuthorizedKey)
}

func sliceChangesWithinAllowed(before, after []string, allowed func(string) bool) bool {
	for _, item := range before {
		if !slices.Contains(after, item) {
			return false
		}
	}
	for _, item := range after {
		if !slices.Contains(before, item) && !allowed(item) {
			return false
		}
	}
	return true
}

func groupMembersWithinClosureAccount(members []string, acct string) bool {
	if len(members) == 0 {
		return true
	}
	return acct != "" && len(members) == 1 && members[0] == acct
}

func compareHostname(
	base, cur contract.HostnameView,
	opts validatedMatchOpts,
	bOut, cOut *contract.HostnameView,
	addExempt, addUnexplained func(Difference),
) {
	check := func(key contract.StateKey, bVal, cVal string, setB, setC func(string)) {
		if bVal == cVal {
			setB(bVal)
			setC(cVal)
			return
		}
		change := OwnershipChanged
		if bVal == "" {
			change = OwnershipCreated
		} else if cVal == "" {
			change = OwnershipRemoved
		}
		if exc, ok := opts.matchAccepted(ItemHostname, string(key), bVal, cVal); ok {
			addExempt(Difference{
				Kind: ItemHostname, Target: string(key), Change: change,
				Before: bVal, After: cVal, Origin: exc.Origin, Proof: formatExceptionProof(exc),
			})
			return
		}
		setB(bVal)
		setC(cVal)
		addUnexplained(Difference{
			Kind: ItemHostname, Target: string(key), Change: change,
			Before: bVal, After: cVal, Proof: "hostname differs from baseline",
		})
	}
	check(platform.HostnameKeyStatic, base.Static, cur.Static,
		func(s string) { bOut.Static = s }, func(s string) { cOut.Static = s })
	check(platform.HostnameKeyPretty, base.Pretty, cur.Pretty,
		func(s string) { bOut.Pretty = s }, func(s string) { cOut.Pretty = s })
	check(platform.HostnameKeyTransient, base.Transient, cur.Transient,
		func(s string) { bOut.Transient = s }, func(s string) { cOut.Transient = s })
	check(platform.HostnameKeyLocal, base.LocalName, cur.LocalName,
		func(s string) { bOut.LocalName = s }, func(s string) { cOut.LocalName = s })
}

func compareServices(
	base, cur []contract.ServiceEntry,
	opts validatedMatchOpts,
	bOut, cOut *[]contract.ServiceEntry,
	addExempt, addUnexplained func(Difference),
) {
	bMap := make(map[string]contract.ServiceEntry, len(base))
	keys := make([]string, 0, len(base)+len(cur))
	for _, s := range base {
		k := svcKey(s.Manager, s.Name)
		bMap[k] = s
		keys = append(keys, k)
	}
	cMap := make(map[string]contract.ServiceEntry, len(cur))
	for _, s := range cur {
		k := svcKey(s.Manager, s.Name)
		cMap[k] = s
		if _, ok := bMap[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	for _, k := range keys {
		b, inB := bMap[k]
		c, inC := cMap[k]
		if inB && inC && b == c {
			*bOut = append(*bOut, b)
			*cOut = append(*cOut, c)
			continue
		}
		change := OwnershipChanged
		bSum, cSum := stateAbsentLabel, stateAbsentLabel
		if !inB {
			change = OwnershipCreated
			cSum = formatServiceSummary(c)
		} else if !inC {
			change = OwnershipRemoved
			bSum = formatServiceSummary(b)
		} else {
			bSum, cSum = formatServiceSummary(b), formatServiceSummary(c)
		}
		if inC && opts.closure.hasService(c.Manager, c.Name) {
			addExempt(Difference{
				Kind: ItemService, Target: k, Change: change,
				Before: bSum, After: cSum,
				Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
			})
			continue
		}
		if exc, ok := opts.matchAccepted(ItemService, k, bSum, cSum); ok {
			addExempt(Difference{
				Kind: ItemService, Target: k, Change: change,
				Before: bSum, After: cSum, Origin: exc.Origin, Proof: formatExceptionProof(exc),
			})
			continue
		}
		if inB {
			*bOut = append(*bOut, b)
		}
		if inC {
			*cOut = append(*cOut, c)
		}
		addUnexplained(Difference{
			Kind: ItemService, Target: k, Change: change,
			Before: bSum, After: cSum, Proof: "service state differs from baseline",
		})
	}
}

func compareFirewall(
	base, cur contract.FirewallView,
	opts validatedMatchOpts,
	bOut, cOut *contract.FirewallView,
	addExempt, addUnexplained func(Difference),
) {
	checkScalar := func(target, bVal, cVal string, setB, setC func(string)) {
		if bVal == cVal {
			setB(bVal)
			setC(cVal)
			return
		}
		if exc, ok := opts.matchAccepted(ItemFirewall, target, bVal, cVal); ok {
			addExempt(Difference{
				Kind: ItemFirewall, Target: target, Change: OwnershipChanged,
				Before: bVal, After: cVal, Origin: exc.Origin, Proof: formatExceptionProof(exc),
			})
			return
		}
		setB(bVal)
		setC(cVal)
		addUnexplained(Difference{
			Kind: ItemFirewall, Target: target, Change: OwnershipChanged,
			Before: bVal, After: cVal, Proof: "firewall setting differs from baseline",
		})
	}

	checkScalar(firewallProviderTarget, string(base.Provider), string(cur.Provider),
		func(s string) { bOut.Provider = contract.StateProviderName(s) },
		func(s string) { cOut.Provider = contract.StateProviderName(s) })

	if base.Enabled == cur.Enabled {
		bOut.Enabled = base.Enabled
		cOut.Enabled = cur.Enabled
	} else if !base.Enabled && cur.Enabled && opts.closure != nil && opts.closure.FirewallEnabled {
		addExempt(Difference{
			Kind: ItemFirewall, Target: firewallEnabledTarget, Change: OwnershipChanged,
			Before: strconv.FormatBool(base.Enabled), After: strconv.FormatBool(cur.Enabled),
			Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
		})
	} else if exc, ok := opts.matchAccepted(ItemFirewall, firewallEnabledTarget, strconv.FormatBool(base.Enabled), strconv.FormatBool(cur.Enabled)); ok {
		addExempt(Difference{
			Kind: ItemFirewall, Target: firewallEnabledTarget, Change: OwnershipChanged,
			Before: strconv.FormatBool(base.Enabled), After: strconv.FormatBool(cur.Enabled),
			Origin: exc.Origin, Proof: formatExceptionProof(exc),
		})
	} else {
		bOut.Enabled = base.Enabled
		cOut.Enabled = cur.Enabled
		addUnexplained(Difference{
			Kind: ItemFirewall, Target: firewallEnabledTarget, Change: OwnershipChanged,
			Before: strconv.FormatBool(base.Enabled), After: strconv.FormatBool(cur.Enabled),
			Proof: "firewall enabled state differs from baseline",
		})
	}

	checkScalar(firewallDefInTarget, base.DefaultIncoming, cur.DefaultIncoming,
		func(s string) { bOut.DefaultIncoming = s }, func(s string) { cOut.DefaultIncoming = s })
	checkScalar(firewallDefOutTarget, base.DefaultOutgoing, cur.DefaultOutgoing,
		func(s string) { bOut.DefaultOutgoing = s }, func(s string) { cOut.DefaultOutgoing = s })
	checkScalar(firewallDefFwdTarget, base.DefaultForward, cur.DefaultForward,
		func(s string) { bOut.DefaultForward = s }, func(s string) { cOut.DefaultForward = s })

	bRules := make(map[string]bool, len(base.Rules))
	specs := make([]string, 0, len(base.Rules)+len(cur.Rules))
	for _, r := range base.Rules {
		bRules[r.Spec] = true
		specs = append(specs, r.Spec)
	}
	cRules := make(map[string]bool, len(cur.Rules))
	for _, r := range cur.Rules {
		cRules[r.Spec] = true
		if !bRules[r.Spec] {
			specs = append(specs, r.Spec)
		}
	}
	slices.Sort(specs)

	for _, spec := range specs {
		inB, inC := bRules[spec], cRules[spec]
		if inB && inC {
			bOut.Rules = append(bOut.Rules, contract.FirewallRule{Spec: spec})
			cOut.Rules = append(cOut.Rules, contract.FirewallRule{Spec: spec})
			continue
		}
		target := firewallRulePrefix + spec
		if !inB && inC {
			if opts.closure.hasFirewallRule(spec) {
				addExempt(Difference{
					Kind: ItemFirewall, Target: target, Change: OwnershipCreated,
					Before: stateAbsentLabel, After: spec,
					Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
				})
				continue
			}
			if exc, ok := opts.matchAccepted(ItemFirewall, target, stateAbsentLabel, spec); ok {
				addExempt(Difference{
					Kind: ItemFirewall, Target: target, Change: OwnershipCreated,
					Before: stateAbsentLabel, After: spec, Origin: exc.Origin, Proof: formatExceptionProof(exc),
				})
				continue
			}
			cOut.Rules = append(cOut.Rules, contract.FirewallRule{Spec: spec})
			addUnexplained(Difference{
				Kind: ItemFirewall, Target: target, Change: OwnershipCreated,
				Before: stateAbsentLabel, After: spec, Proof: "firewall rule outside baseline and protected-access closure",
			})
			continue
		}
		if exc, ok := opts.matchAccepted(ItemFirewall, target, spec, stateAbsentLabel); ok {
			addExempt(Difference{
				Kind: ItemFirewall, Target: target, Change: OwnershipRemoved,
				Before: spec, After: stateAbsentLabel, Origin: exc.Origin, Proof: formatExceptionProof(exc),
			})
			continue
		}
		bOut.Rules = append(bOut.Rules, contract.FirewallRule{Spec: spec})
		addUnexplained(Difference{
			Kind: ItemFirewall, Target: target, Change: OwnershipRemoved,
			Before: spec, After: stateAbsentLabel, Proof: "baseline firewall rule missing",
		})
	}
}

func compareSSH(
	base, cur contract.SSHView,
	opts validatedMatchOpts,
	bOut, cOut *contract.SSHView,
	addExempt, addUnexplained func(Difference),
) {
	if base.Enabled == cur.Enabled {
		bOut.Enabled = base.Enabled
		cOut.Enabled = cur.Enabled
	} else if !base.Enabled && cur.Enabled && opts.closure != nil && opts.closure.SSHEnabled {
		addExempt(Difference{
			Kind: ItemSSH, Target: sshEnabledTarget, Change: OwnershipChanged,
			Before: strconv.FormatBool(base.Enabled), After: strconv.FormatBool(cur.Enabled),
			Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
		})
	} else if exc, ok := opts.matchAccepted(ItemSSH, sshEnabledTarget, strconv.FormatBool(base.Enabled), strconv.FormatBool(cur.Enabled)); ok {
		addExempt(Difference{
			Kind: ItemSSH, Target: sshEnabledTarget, Change: OwnershipChanged,
			Before: strconv.FormatBool(base.Enabled), After: strconv.FormatBool(cur.Enabled),
			Origin: exc.Origin, Proof: formatExceptionProof(exc),
		})
	} else {
		bOut.Enabled = base.Enabled
		cOut.Enabled = cur.Enabled
		addUnexplained(Difference{
			Kind: ItemSSH, Target: sshEnabledTarget, Change: OwnershipChanged,
			Before: strconv.FormatBool(base.Enabled), After: strconv.FormatBool(cur.Enabled),
			Proof: "SSH enabled state differs from baseline",
		})
	}

	keys := make([]string, 0, len(base.Settings)+len(cur.Settings))
	for k := range base.Settings {
		keys = append(keys, k)
	}
	for k := range cur.Settings {
		if _, ok := base.Settings[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	bSettings := make(map[string]string)
	cSettings := make(map[string]string)
	for _, k := range keys {
		bVal, inB := base.Settings[k]
		cVal, inC := cur.Settings[k]
		if inB && inC && bVal == cVal {
			bSettings[k] = bVal
			cSettings[k] = cVal
			continue
		}
		target := sshSettingPrefix + k
		change := OwnershipChanged
		bSum, cSum := bVal, cVal
		if !inB {
			change = OwnershipCreated
			bSum = stateAbsentLabel
		} else if !inC {
			change = OwnershipRemoved
			cSum = stateAbsentLabel
		}
		if inC && opts.closure.hasSSHSetting(k) {
			addExempt(Difference{
				Kind: ItemSSH, Target: target, Change: change,
				Before: bSum, After: cSum,
				Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
			})
			continue
		}
		if exc, ok := opts.matchAccepted(ItemSSH, target, bSum, cSum); ok {
			addExempt(Difference{
				Kind: ItemSSH, Target: target, Change: change,
				Before: bSum, After: cSum, Origin: exc.Origin, Proof: formatExceptionProof(exc),
			})
			continue
		}
		if inB {
			bSettings[k] = bVal
		}
		if inC {
			cSettings[k] = cVal
		}
		addUnexplained(Difference{
			Kind: ItemSSH, Target: target, Change: change,
			Before: bSum, After: cSum, Proof: "SSH setting differs from baseline",
		})
	}
	if len(bSettings) > 0 {
		bOut.Settings = bSettings
	}
	if len(cSettings) > 0 {
		cOut.Settings = cSettings
	}
}

func compareFiles(
	base, cur []contract.FileEntry,
	opts validatedMatchOpts,
	bOut, cOut *[]contract.FileEntry,
	addExempt, addUnexplained func(Difference),
) {
	bMap := make(map[string]contract.FileEntry, len(base))
	paths := make([]string, 0, len(base)+len(cur))
	for _, f := range base {
		bMap[f.Path] = f
		paths = append(paths, f.Path)
	}
	cMap := make(map[string]contract.FileEntry, len(cur))
	for _, f := range cur {
		cMap[f.Path] = f
		if _, ok := bMap[f.Path]; !ok {
			paths = append(paths, f.Path)
		}
	}
	slices.Sort(paths)

	for _, path := range paths {
		b, inB := bMap[path]
		c, inC := cMap[path]
		if inB && inC && sameFileContentAndMeta(b, c) {
			if !sameTimePtr(b.ModTime, c.ModTime) {
				addExempt(Difference{
					Kind: ItemFile, Target: path, Change: OwnershipChanged,
					Before: formatTimePtr(b.ModTime), After: formatTimePtr(c.ModTime),
					Origin: OriginTimestamp, Proof: "file modification timestamp",
				})
				b.ModTime = nil
				c.ModTime = nil
			}
			*bOut = append(*bOut, b)
			*cOut = append(*cOut, c)
			continue
		}
		change := OwnershipChanged
		bSum, cSum := stateAbsentLabel, stateAbsentLabel
		if !inB {
			change = OwnershipCreated
			cSum = formatFileSummary(c)
		} else if !inC {
			change = OwnershipRemoved
			bSum = formatFileSummary(b)
		} else {
			bSum, cSum = formatFileSummary(b), formatFileSummary(c)
		}

		if inC && opts.closure.hasKeyPath(path) {
			addExempt(Difference{
				Kind: ItemFile, Target: path, Change: change,
				Before: bSum, After: cSum,
				Origin: OriginProtectedAccess, Proof: opts.closure.proofDetail(),
			})
			continue
		}
		if pref, ok := pathUnderAny(path, opts.cachePrefixes); ok {
			addExempt(Difference{
				Kind: ItemFile, Target: path, Change: change,
				Before: bSum, After: cSum,
				Origin: OriginPackageManagerCache, Proof: fmt.Sprintf("package manager cache/list under %s", pref),
			})
			continue
		}
		if pref, ok := pathUnderAny(path, opts.kitPrefixes); ok {
			addExempt(Difference{
				Kind: ItemFile, Target: path, Change: change,
				Before: bSum, After: cSum,
				Origin: OriginKitRecords, Proof: fmt.Sprintf("kit state/records under %s", pref),
			})
			continue
		}
		if pref, ok := pathUnderAny(path, opts.uninstallPath); ok {
			addExempt(Difference{
				Kind: ItemFile, Target: path, Change: change,
				Before: bSum, After: cSum,
				Origin: OriginUninstallOnly, Proof: fmt.Sprintf("uninstall-only item under %s", pref),
			})
			continue
		}
		if exc, ok := opts.matchAccepted(ItemFile, path, bSum, cSum); ok {
			addExempt(Difference{
				Kind: ItemFile, Target: path, Change: change,
				Before: bSum, After: cSum, Origin: exc.Origin, Proof: formatExceptionProof(exc),
			})
			continue
		}
		if inB {
			*bOut = append(*bOut, b)
		}
		if inC {
			*cOut = append(*cOut, c)
		}
		addUnexplained(Difference{
			Kind: ItemFile, Target: path, Change: change,
			Before: bSum, After: cSum, Proof: "file differs from baseline",
		})
	}
}

func formatTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return stateAbsentLabel
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func formatExceptionProof(exc AcceptedException) string {
	if exc.Origin == OriginUnmanageTombstone {
		return fmt.Sprintf("unmanage tombstone (%s): %s", exc.Unit, exc.Reason)
	}
	if exc.AcceptedBy != "" {
		return fmt.Sprintf("accepted by %s: %s", exc.AcceptedBy, exc.Reason)
	}
	return fmt.Sprintf("human accepted: %s", exc.Reason)
}

func sortDifferences(diffs []Difference) {
	slices.SortFunc(diffs, func(a, b Difference) int {
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Target, b.Target); c != 0 {
			return c
		}
		return cmp.Compare(a.Origin, b.Origin)
	})
}
