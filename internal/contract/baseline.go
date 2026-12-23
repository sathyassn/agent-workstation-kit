package contract

import (
	"io/fs"
	"time"
)

// BaselineLabel identifies whether a baseline captures a clean pre-kit host
// or an already-managed host (ADR 0005 section 5).
type BaselineLabel string

// Baseline labels.
const (
	BaselineLabelPreKit  BaselineLabel = "pre-kit"
	BaselineLabelAsFound BaselineLabel = "as-found"
)

// AllBaselineLabels returns every BaselineLabel in a stable order.
func AllBaselineLabels() []BaselineLabel {
	return []BaselineLabel{BaselineLabelPreKit, BaselineLabelAsFound}
}

// Valid reports whether l is a known BaselineLabel.
func (l BaselineLabel) Valid() bool { return contains(AllBaselineLabels(), l) }

// String returns l as written in JSON.
func (l BaselineLabel) String() string { return string(l) }

// UnmarshalText decodes a BaselineLabel and rejects unknown values.
func (l *BaselineLabel) UnmarshalText(b []byte) error {
	return decodeEnum(b, l, BaselineLabel.Valid, "baseline label")
}

// UnmarshalJSON decodes a BaselineLabel and rejects null and unknown values.
func (l *BaselineLabel) UnmarshalJSON(b []byte) error {
	return decodeEnumJSON(b, l, BaselineLabel.Valid, "baseline label")
}

// PackageMark records whether a package was installed explicitly or as an
// automatic dependency.
type PackageMark string

// Package marks.
const (
	PackageMarkManual PackageMark = "manual"
	PackageMarkAuto   PackageMark = "auto"
)

// AllPackageMarks returns every PackageMark in a stable order.
func AllPackageMarks() []PackageMark {
	return []PackageMark{PackageMarkManual, PackageMarkAuto}
}

// Valid reports whether m is a known PackageMark.
func (m PackageMark) Valid() bool { return contains(AllPackageMarks(), m) }

// String returns m as written in JSON.
func (m PackageMark) String() string { return string(m) }

// UnmarshalText decodes a PackageMark and rejects unknown values.
func (m *PackageMark) UnmarshalText(b []byte) error {
	return decodeEnum(b, m, PackageMark.Valid, "package mark")
}

// UnmarshalJSON decodes a PackageMark and rejects null and unknown values.
func (m *PackageMark) UnmarshalJSON(b []byte) error {
	return decodeEnumJSON(b, m, PackageMark.Valid, "package mark")
}

// PackageManager identifies the OS package manager that owns a package entry.
type PackageManager string

// Package managers supported by the kit.
const (
	PackageManagerAPT  PackageManager = "apt"
	PackageManagerBrew PackageManager = "brew"
	PackageManagerPkg  PackageManager = "pkg"
)

// AllPackageManagers returns every PackageManager in a stable order.
func AllPackageManagers() []PackageManager {
	return []PackageManager{PackageManagerAPT, PackageManagerBrew, PackageManagerPkg}
}

// Valid reports whether m is a known PackageManager.
func (m PackageManager) Valid() bool { return contains(AllPackageManagers(), m) }

// String returns m as written in JSON.
func (m PackageManager) String() string { return string(m) }

// UnmarshalText decodes a PackageManager and rejects unknown values.
func (m *PackageManager) UnmarshalText(b []byte) error {
	return decodeEnum(b, m, PackageManager.Valid, "package manager")
}

// UnmarshalJSON decodes a PackageManager and rejects null and unknown values.
func (m *PackageManager) UnmarshalJSON(b []byte) error {
	return decodeEnumJSON(b, m, PackageManager.Valid, "package manager")
}

// ServiceManager identifies the init or service manager for a service entry.
type ServiceManager string

// Service managers supported by the kit.
const (
	ServiceManagerSystemd ServiceManager = "systemd"
	ServiceManagerLaunchd ServiceManager = "launchd"
)

// AllServiceManagers returns every ServiceManager in a stable order.
func AllServiceManagers() []ServiceManager {
	return []ServiceManager{ServiceManagerSystemd, ServiceManagerLaunchd}
}

// Valid reports whether m is a known ServiceManager.
func (m ServiceManager) Valid() bool { return contains(AllServiceManagers(), m) }

// String returns m as written in JSON.
func (m ServiceManager) String() string { return string(m) }

// UnmarshalText decodes a ServiceManager and rejects unknown values.
func (m *ServiceManager) UnmarshalText(b []byte) error {
	return decodeEnum(b, m, ServiceManager.Valid, "service manager")
}

// UnmarshalJSON decodes a ServiceManager and rejects null and unknown values.
func (m *ServiceManager) UnmarshalJSON(b []byte) error {
	return decodeEnumJSON(b, m, ServiceManager.Valid, "service manager")
}

// StateFileKind classifies a file captured in a StateView.
type StateFileKind string

// State file kinds.
const (
	StateFileRegular StateFileKind = "file"
	StateFileSymlink StateFileKind = "symlink"
	StateFileAbsent  StateFileKind = "absent"
)

// AllStateFileKinds returns every StateFileKind in a stable order.
func AllStateFileKinds() []StateFileKind {
	return []StateFileKind{StateFileRegular, StateFileSymlink, StateFileAbsent}
}

// Valid reports whether k is a known StateFileKind.
func (k StateFileKind) Valid() bool { return contains(AllStateFileKinds(), k) }

// String returns k as written in JSON.
func (k StateFileKind) String() string { return string(k) }

// UnmarshalText decodes a StateFileKind and rejects unknown values.
func (k *StateFileKind) UnmarshalText(b []byte) error {
	return decodeEnum(b, k, StateFileKind.Valid, "state file kind")
}

// UnmarshalJSON decodes a StateFileKind and rejects null and unknown values.
func (k *StateFileKind) UnmarshalJSON(b []byte) error {
	return decodeEnumJSON(b, k, StateFileKind.Valid, "state file kind")
}

// PackageEntry records one installed package with its manual or auto mark.
type PackageEntry struct {
	Manager     PackageManager `json:"manager"`
	Name        string         `json:"name"`
	Version     string         `json:"version"`
	Mark        PackageMark    `json:"mark"`
	InstalledAt *time.Time     `json:"installed_at,omitempty"`
}

// AccountEntry records one local user account in a StateView.
type AccountEntry struct {
	Name           string   `json:"name"`
	UID            int      `json:"uid"`
	GID            int      `json:"gid"`
	Home           string   `json:"home"`
	Shell          string   `json:"shell"`
	Groups         []string `json:"groups,omitempty"`
	AuthorizedKeys []string `json:"authorized_keys,omitempty"`
}

// GroupEntry records one local group in a StateView.
type GroupEntry struct {
	Name    string   `json:"name"`
	GID     int      `json:"gid"`
	Members []string `json:"members,omitempty"`
}

// HostnameView records the host's configured hostname fields.
type HostnameView struct {
	Static    string `json:"static,omitempty"`
	Pretty    string `json:"pretty,omitempty"`
	Transient string `json:"transient,omitempty"`
	LocalName string `json:"localname,omitempty"`
}

// ServiceEntry records one system service, mask or launchd job.
type ServiceEntry struct {
	Manager    ServiceManager `json:"manager"`
	Name       string         `json:"name"`
	Enabled    bool           `json:"enabled"`
	Running    bool           `json:"running"`
	Masked     bool           `json:"masked"`
	UnitDigest Digest         `json:"unit_digest,omitempty"`
}

// FirewallRule records one normalised firewall rule.
type FirewallRule struct {
	Spec string `json:"spec"`
}

// FirewallView records the firewall's state and rules.
type FirewallView struct {
	Provider        StateProviderName `json:"provider,omitempty"`
	Enabled         bool              `json:"enabled"`
	DefaultIncoming string            `json:"default_incoming,omitempty"`
	DefaultOutgoing string            `json:"default_outgoing,omitempty"`
	DefaultForward  string            `json:"default_forward,omitempty"`
	Rules           []FirewallRule    `json:"rules,omitempty"`
}

// SSHView records SSH service state and effective configuration settings.
type SSHView struct {
	Enabled  bool              `json:"enabled"`
	Settings map[string]string `json:"settings,omitempty"`
}

// FileEntry records one tracked file path (/etc/hosts, sudoers.d, declared
// /etc paths, SSH key/config paths, and declared user files).
type FileEntry struct {
	Path           string        `json:"path"`
	Kind           StateFileKind `json:"kind"`
	Mode           fs.FileMode   `json:"mode,omitempty"`
	UID            int           `json:"uid,omitempty"`
	GID            int           `json:"gid,omitempty"`
	Digest         Digest        `json:"digest,omitempty"`
	Link           string        `json:"link,omitempty"`
	MetadataDigest Digest        `json:"metadata_digest,omitempty"`
	ModTime        *time.Time    `json:"mod_time,omitempty"`
}

// StateView holds the exact provider-captured state covered by the baseline
// and the state digest (ADR 0005 section 5): packages with manual/auto marks,
// accounts and groups, hostname and /etc/hosts, services/masks/launchd jobs,
// firewall and SSH, sudoers.d, and declared /etc and user files.
type StateView struct {
	CapturedAt *time.Time     `json:"captured_at,omitempty"`
	Packages   []PackageEntry `json:"packages"`
	Accounts   []AccountEntry `json:"accounts"`
	Groups     []GroupEntry   `json:"groups"`
	Hostname   HostnameView   `json:"hostname"`
	Services   []ServiceEntry `json:"services"`
	Firewall   FirewallView   `json:"firewall"`
	SSH        SSHView        `json:"ssh"`
	Files      []FileEntry    `json:"files"`
}

// BaselineCoverage returns the exact list of state domains covered by the
// baseline and state digest (ADR 0005 section 5).
func BaselineCoverage() []string {
	return []string{
		"packages with manual or auto marks",
		"accounts and groups",
		"hostname and /etc/hosts",
		"services, masks and launchd jobs",
		"firewall and SSH",
		"sudoers.d",
		"declared /etc paths and user files",
	}
}

// BaselineRecord is the immutable baseline snapshot stored on the machine.
type BaselineRecord struct {
	Version        int           `json:"version"`
	Label          BaselineLabel `json:"label"`
	AsFoundReasons []string      `json:"as_found_reasons,omitempty"`
	Scope          Scope         `json:"scope"`
	Platform       PlatformFacts `json:"platform"`
	CapturedAt     time.Time     `json:"captured_at"`
	Coverage       []string      `json:"coverage"`
	StateDigest    Digest        `json:"state_digest"`
	State          StateView     `json:"state"`
}

// BaselineReceiptExport is the non-secret baseline receipt published in the
// public export directory so root and package-owner scopes can verify that the
// root baseline has been captured before changing the machine.
type BaselineReceiptExport struct {
	Version     int           `json:"version"`
	RunID       RunID         `json:"run_id,omitempty"`
	Unit        UnitID        `json:"unit"`
	Label       BaselineLabel `json:"label"`
	StateDigest Digest        `json:"state_digest"`
	CapturedAt  time.Time     `json:"captured_at"`
	Outcome     Outcome       `json:"outcome"`
}
