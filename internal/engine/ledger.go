package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	ledgerVersion   = 1
	ledgerFile      = "ledger.json"
	jsonNullLiteral = "null"

	firewallRulePrefix     = "firewall:rule:"
	firewallEnabledTarget  = "firewall:enabled"
	firewallProviderTarget = "firewall:provider"
	firewallDefInTarget    = "firewall:default_incoming"
	firewallDefOutTarget   = "firewall:default_outgoing"
	firewallDefFwdTarget   = "firewall:default_forward"
	sshEnabledTarget       = "ssh:enabled"
	sshSettingPrefix       = "ssh:setting:"
	stateAbsentLabel       = "absent"
)

// OwnershipKind classifies how the kit affected one item between before and
// after provider views (ADR 0005 section 5).
type OwnershipKind string

// Ownership kinds.
const (
	OwnershipCreated     OwnershipKind = "created"
	OwnershipCreatedAuto OwnershipKind = "created-auto"
	OwnershipChanged     OwnershipKind = "changed"
	OwnershipRemoved     OwnershipKind = "removed"
)

// AllOwnershipKinds returns every OwnershipKind in a stable order.
func AllOwnershipKinds() []OwnershipKind {
	return []OwnershipKind{OwnershipCreated, OwnershipCreatedAuto, OwnershipChanged, OwnershipRemoved}
}

// Valid reports whether k is a known OwnershipKind.
func (k OwnershipKind) Valid() bool {
	return slices.Contains(AllOwnershipKinds(), k)
}

// String returns k as written in JSON and reports.
func (k OwnershipKind) String() string { return string(k) }

// UnmarshalText decodes an OwnershipKind and rejects unknown values.
func (k *OwnershipKind) UnmarshalText(b []byte) error {
	v := OwnershipKind(b)
	if !v.Valid() {
		return fmt.Errorf("%w: ownership kind %q", contract.ErrUnknownValue, string(b))
	}
	*k = v
	return nil
}

// UnmarshalJSON decodes an OwnershipKind and rejects null and unknown values.
func (k *OwnershipKind) UnmarshalJSON(b []byte) error {
	if string(b) == jsonNullLiteral {
		return fmt.Errorf("%w: ownership kind is null", contract.ErrUnknownValue)
	}
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("ownership kind: %w", err)
	}
	return k.UnmarshalText([]byte(raw))
}

// LedgerItemKind identifies the state domain of a LedgerEntry or Difference.
type LedgerItemKind string

// State domain kinds tracked in the ownership ledger and match report.
const (
	ItemPackage  LedgerItemKind = "package"
	ItemAccount  LedgerItemKind = "account"
	ItemGroup    LedgerItemKind = "group"
	ItemHostname LedgerItemKind = "hostname"
	ItemService  LedgerItemKind = "service"
	ItemFirewall LedgerItemKind = "firewall"
	ItemSSH      LedgerItemKind = "ssh"
	ItemFile     LedgerItemKind = "file"
	ItemSnapshot LedgerItemKind = "snapshot"
)

// AllLedgerItemKinds returns every LedgerItemKind in a stable order.
func AllLedgerItemKinds() []LedgerItemKind {
	return []LedgerItemKind{
		ItemPackage, ItemAccount, ItemGroup, ItemHostname,
		ItemService, ItemFirewall, ItemSSH, ItemFile, ItemSnapshot,
	}
}

// Valid reports whether k is a known LedgerItemKind.
func (k LedgerItemKind) Valid() bool {
	return slices.Contains(AllLedgerItemKinds(), k)
}

// String returns k as written in JSON and reports.
func (k LedgerItemKind) String() string { return string(k) }

// UnmarshalText decodes a LedgerItemKind and rejects unknown values.
func (k *LedgerItemKind) UnmarshalText(b []byte) error {
	v := LedgerItemKind(b)
	if !v.Valid() {
		return fmt.Errorf("%w: ledger item kind %q", contract.ErrUnknownValue, string(b))
	}
	*k = v
	return nil
}

// UnmarshalJSON decodes a LedgerItemKind and rejects null and unknown values.
func (k *LedgerItemKind) UnmarshalJSON(b []byte) error {
	if string(b) == jsonNullLiteral {
		return fmt.Errorf("%w: ledger item kind is null", contract.ErrUnknownValue)
	}
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("ledger item kind: %w", err)
	}
	return k.UnmarshalText([]byte(raw))
}

// LedgerEntry records one item whose state changed between before and after
// provider views.
type LedgerEntry struct {
	Kind           LedgerItemKind          `json:"kind"`
	Target         string                  `json:"target"`
	Ownership      OwnershipKind           `json:"ownership"`
	Unit           contract.UnitID         `json:"unit,omitempty"`
	RunID          contract.RunID          `json:"run_id,omitempty"`
	BeforeDigest   contract.Digest         `json:"before_digest,omitempty"`
	AfterDigest    contract.Digest         `json:"after_digest,omitempty"`
	BeforeSummary  string                  `json:"before_summary,omitempty"`
	AfterSummary   string                  `json:"after_summary,omitempty"`
	PackageManager contract.PackageManager `json:"package_manager,omitempty"`
	PackageName    string                  `json:"package_name,omitempty"`
	BeforeVersion  string                  `json:"before_version,omitempty"`
	AfterVersion   string                  `json:"after_version,omitempty"`
	BeforeMark     contract.PackageMark    `json:"before_mark,omitempty"`
	AfterMark      contract.PackageMark    `json:"after_mark,omitempty"`
	PulledBy       []string                `json:"pulled_by,omitempty"`
}

// OwnershipLedger records items created, created-auto, changed or removed by
// the kit, derived strictly from before and after provider views (ADR 0005
// section 5).
type OwnershipLedger struct {
	Version int           `json:"version"`
	Entries []LedgerEntry `json:"entries"`
}

// ComputeLedger computes the ownership ledger by diffing normalised before
// and after provider views directly, never trusting what a phase reports about
// itself (ADR 0005 section 5).
func ComputeLedger(unit contract.UnitID, runID contract.RunID, before, after contract.StateView) (OwnershipLedger, error) {
	bNorm, err := NormaliseStateView(before)
	if err != nil {
		return OwnershipLedger{}, fmt.Errorf("before state view: %w", err)
	}
	aNorm, err := NormaliseStateView(after)
	if err != nil {
		return OwnershipLedger{}, fmt.Errorf("after state view: %w", err)
	}

	var entries []LedgerEntry
	pkgEntries, err := diffPackagesForLedger(unit, runID, bNorm.Packages, aNorm.Packages)
	if err != nil {
		return OwnershipLedger{}, err
	}
	entries = append(entries, pkgEntries...)

	acctEntries, err := diffAccountsForLedger(unit, runID, bNorm.Accounts, aNorm.Accounts)
	if err != nil {
		return OwnershipLedger{}, err
	}
	entries = append(entries, acctEntries...)

	grpEntries, err := diffGroupsForLedger(unit, runID, bNorm.Groups, aNorm.Groups)
	if err != nil {
		return OwnershipLedger{}, err
	}
	entries = append(entries, grpEntries...)

	entries = append(entries, diffHostnameForLedger(unit, runID, bNorm.Hostname, aNorm.Hostname)...)

	svcEntries, err := diffServicesForLedger(unit, runID, bNorm.Services, aNorm.Services)
	if err != nil {
		return OwnershipLedger{}, err
	}
	entries = append(entries, svcEntries...)

	entries = append(entries, diffFirewallForLedger(unit, runID, bNorm.Firewall, aNorm.Firewall)...)
	entries = append(entries, diffSSHForLedger(unit, runID, bNorm.SSH, aNorm.SSH)...)

	fileEntries, err := diffFilesForLedger(unit, runID, bNorm.Files, aNorm.Files)
	if err != nil {
		return OwnershipLedger{}, err
	}
	entries = append(entries, fileEntries...)

	sortLedgerEntries(entries)
	if entries == nil {
		entries = []LedgerEntry{}
	}
	return OwnershipLedger{
		Version: ledgerVersion,
		Entries: entries,
	}, nil
}

func diffPackagesForLedger(unit contract.UnitID, runID contract.RunID, before, after []contract.PackageEntry) ([]LedgerEntry, error) {
	bMap := make(map[string]contract.PackageEntry, len(before))
	for _, p := range before {
		bMap[pkgKey(p.Manager, p.Name)] = p
	}
	aMap := make(map[string]contract.PackageEntry, len(after))
	var createdManual []string
	for _, p := range after {
		k := pkgKey(p.Manager, p.Name)
		aMap[k] = p
		if _, existed := bMap[k]; !existed && p.Mark == contract.PackageMarkManual {
			createdManual = append(createdManual, k)
		}
	}
	slices.Sort(createdManual)

	var out []LedgerEntry
	for k, a := range aMap {
		b, existed := bMap[k]
		if !existed {
			own := OwnershipCreated
			var pulledBy []string
			if a.Mark == contract.PackageMarkAuto {
				own = OwnershipCreatedAuto
				if len(createdManual) > 0 {
					pulledBy = slices.Clone(createdManual)
				}
			}
			aDigest, err := packageContentDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind:           ItemPackage,
				Target:         k,
				Ownership:      own,
				Unit:           unit,
				RunID:          runID,
				AfterDigest:    aDigest,
				AfterSummary:   formatPackageSummary(a),
				PackageManager: a.Manager,
				PackageName:    a.Name,
				AfterVersion:   a.Version,
				AfterMark:      a.Mark,
				PulledBy:       pulledBy,
			})
			continue
		}
		if b.Version != a.Version || b.Mark != a.Mark {
			bDigest, err := packageContentDigest(b)
			if err != nil {
				return nil, err
			}
			aDigest, err := packageContentDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind:           ItemPackage,
				Target:         k,
				Ownership:      OwnershipChanged,
				Unit:           unit,
				RunID:          runID,
				BeforeDigest:   bDigest,
				AfterDigest:    aDigest,
				BeforeSummary:  formatPackageSummary(b),
				AfterSummary:   formatPackageSummary(a),
				PackageManager: a.Manager,
				PackageName:    a.Name,
				BeforeVersion:  b.Version,
				AfterVersion:   a.Version,
				BeforeMark:     b.Mark,
				AfterMark:      a.Mark,
			})
		}
	}
	for k, b := range bMap {
		if _, exists := aMap[k]; !exists {
			bDigest, err := packageContentDigest(b)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind:           ItemPackage,
				Target:         k,
				Ownership:      OwnershipRemoved,
				Unit:           unit,
				RunID:          runID,
				BeforeDigest:   bDigest,
				BeforeSummary:  formatPackageSummary(b),
				PackageManager: b.Manager,
				PackageName:    b.Name,
				BeforeVersion:  b.Version,
				BeforeMark:     b.Mark,
			})
		}
	}
	return out, nil
}

func packageContentDigest(p contract.PackageEntry) (contract.Digest, error) {
	p.InstalledAt = nil
	return canonicalJSONDigest(p)
}

func formatPackageSummary(p contract.PackageEntry) string {
	return fmt.Sprintf("%s@%s (%s)", p.Name, p.Version, p.Mark)
}

func diffAccountsForLedger(unit contract.UnitID, runID contract.RunID, before, after []contract.AccountEntry) ([]LedgerEntry, error) {
	bMap := make(map[string]contract.AccountEntry, len(before))
	for _, a := range before {
		bMap[a.Name] = a
	}
	aMap := make(map[string]contract.AccountEntry, len(after))
	for _, a := range after {
		aMap[a.Name] = a
	}
	var out []LedgerEntry
	for name, a := range aMap {
		b, existed := bMap[name]
		if !existed {
			d, err := canonicalJSONDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemAccount, Target: name, Ownership: OwnershipCreated,
				Unit: unit, RunID: runID, AfterDigest: d, AfterSummary: formatAccountSummary(a),
			})
			continue
		}
		if !sameAccountEntry(b, a) {
			bd, err := canonicalJSONDigest(b)
			if err != nil {
				return nil, err
			}
			ad, err := canonicalJSONDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemAccount, Target: name, Ownership: OwnershipChanged,
				Unit: unit, RunID: runID, BeforeDigest: bd, AfterDigest: ad,
				BeforeSummary: formatAccountSummary(b), AfterSummary: formatAccountSummary(a),
			})
		}
	}
	for name, b := range bMap {
		if _, exists := aMap[name]; !exists {
			bd, err := canonicalJSONDigest(b)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemAccount, Target: name, Ownership: OwnershipRemoved,
				Unit: unit, RunID: runID, BeforeDigest: bd, BeforeSummary: formatAccountSummary(b),
			})
		}
	}
	return out, nil
}

func formatAccountSummary(a contract.AccountEntry) string {
	return fmt.Sprintf("uid=%d gid=%d home=%s shell=%s groups=[%s]", a.UID, a.GID, a.Home, a.Shell, strings.Join(a.Groups, ","))
}

func diffGroupsForLedger(unit contract.UnitID, runID contract.RunID, before, after []contract.GroupEntry) ([]LedgerEntry, error) {
	bMap := make(map[string]contract.GroupEntry, len(before))
	for _, g := range before {
		bMap[g.Name] = g
	}
	aMap := make(map[string]contract.GroupEntry, len(after))
	for _, g := range after {
		aMap[g.Name] = g
	}
	var out []LedgerEntry
	for name, a := range aMap {
		b, existed := bMap[name]
		if !existed {
			ad, err := canonicalJSONDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemGroup, Target: name, Ownership: OwnershipCreated,
				Unit: unit, RunID: runID, AfterDigest: ad, AfterSummary: formatGroupSummary(a),
			})
			continue
		}
		if !sameGroupEntry(b, a) {
			bd, err := canonicalJSONDigest(b)
			if err != nil {
				return nil, err
			}
			ad, err := canonicalJSONDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemGroup, Target: name, Ownership: OwnershipChanged,
				Unit: unit, RunID: runID, BeforeDigest: bd, AfterDigest: ad,
				BeforeSummary: formatGroupSummary(b), AfterSummary: formatGroupSummary(a),
			})
		}
	}
	for name, b := range bMap {
		if _, exists := aMap[name]; !exists {
			bd, err := canonicalJSONDigest(b)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemGroup, Target: name, Ownership: OwnershipRemoved,
				Unit: unit, RunID: runID, BeforeDigest: bd, BeforeSummary: formatGroupSummary(b),
			})
		}
	}
	return out, nil
}

func formatGroupSummary(g contract.GroupEntry) string {
	return fmt.Sprintf("gid=%d members=[%s]", g.GID, strings.Join(g.Members, ","))
}

func diffHostnameForLedger(unit contract.UnitID, runID contract.RunID, before, after contract.HostnameView) []LedgerEntry {
	fields := []struct {
		key  contract.StateKey
		bVal string
		aVal string
	}{
		{platform.HostnameKeyStatic, before.Static, after.Static},
		{platform.HostnameKeyPretty, before.Pretty, after.Pretty},
		{platform.HostnameKeyTransient, before.Transient, after.Transient},
		{platform.HostnameKeyLocal, before.LocalName, after.LocalName},
	}
	var out []LedgerEntry
	for _, f := range fields {
		if f.bVal == f.aVal {
			continue
		}
		own := OwnershipChanged
		var bd, ad contract.Digest
		if f.bVal == "" {
			own = OwnershipCreated
		} else {
			bd = digest([]byte(f.bVal))
		}
		if f.aVal == "" {
			own = OwnershipRemoved
		} else {
			ad = digest([]byte(f.aVal))
		}
		out = append(out, LedgerEntry{
			Kind: ItemHostname, Target: string(f.key), Ownership: own,
			Unit: unit, RunID: runID, BeforeDigest: bd, AfterDigest: ad,
			BeforeSummary: f.bVal, AfterSummary: f.aVal,
		})
	}
	return out
}

func diffServicesForLedger(unit contract.UnitID, runID contract.RunID, before, after []contract.ServiceEntry) ([]LedgerEntry, error) {
	bMap := make(map[string]contract.ServiceEntry, len(before))
	for _, s := range before {
		bMap[svcKey(s.Manager, s.Name)] = s
	}
	aMap := make(map[string]contract.ServiceEntry, len(after))
	for _, s := range after {
		aMap[svcKey(s.Manager, s.Name)] = s
	}
	var out []LedgerEntry
	for k, a := range aMap {
		b, existed := bMap[k]
		if !existed {
			ad, err := canonicalJSONDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemService, Target: k, Ownership: OwnershipCreated,
				Unit: unit, RunID: runID, AfterDigest: ad, AfterSummary: formatServiceSummary(a),
			})
			continue
		}
		if b != a {
			bd, err := canonicalJSONDigest(b)
			if err != nil {
				return nil, err
			}
			ad, err := canonicalJSONDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemService, Target: k, Ownership: OwnershipChanged,
				Unit: unit, RunID: runID, BeforeDigest: bd, AfterDigest: ad,
				BeforeSummary: formatServiceSummary(b), AfterSummary: formatServiceSummary(a),
			})
		}
	}
	for k, b := range bMap {
		if _, exists := aMap[k]; !exists {
			bd, err := canonicalJSONDigest(b)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemService, Target: k, Ownership: OwnershipRemoved,
				Unit: unit, RunID: runID, BeforeDigest: bd, BeforeSummary: formatServiceSummary(b),
			})
		}
	}
	return out, nil
}

func formatServiceSummary(s contract.ServiceEntry) string {
	return fmt.Sprintf("enabled=%t running=%t masked=%t digest=%s", s.Enabled, s.Running, s.Masked, s.UnitDigest)
}

func diffFirewallForLedger(unit contract.UnitID, runID contract.RunID, before, after contract.FirewallView) []LedgerEntry {
	var out []LedgerEntry
	addField := func(target, bVal, aVal string) {
		if bVal == aVal {
			return
		}
		out = append(out, LedgerEntry{
			Kind: ItemFirewall, Target: target, Ownership: OwnershipChanged,
			Unit: unit, RunID: runID,
			BeforeDigest: digest([]byte(bVal)), AfterDigest: digest([]byte(aVal)),
			BeforeSummary: bVal, AfterSummary: aVal,
		})
	}
	addField(firewallProviderTarget, string(before.Provider), string(after.Provider))
	addField(firewallEnabledTarget, strconv.FormatBool(before.Enabled), strconv.FormatBool(after.Enabled))
	addField(firewallDefInTarget, before.DefaultIncoming, after.DefaultIncoming)
	addField(firewallDefOutTarget, before.DefaultOutgoing, after.DefaultOutgoing)
	addField(firewallDefFwdTarget, before.DefaultForward, after.DefaultForward)

	bRules := make(map[string]bool, len(before.Rules))
	for _, r := range before.Rules {
		bRules[r.Spec] = true
	}
	aRules := make(map[string]bool, len(after.Rules))
	for _, r := range after.Rules {
		aRules[r.Spec] = true
	}
	for spec := range aRules {
		if !bRules[spec] {
			out = append(out, LedgerEntry{
				Kind: ItemFirewall, Target: firewallRulePrefix + spec, Ownership: OwnershipCreated,
				Unit: unit, RunID: runID, AfterDigest: digest([]byte(spec)), AfterSummary: spec,
			})
		}
	}
	for spec := range bRules {
		if !aRules[spec] {
			out = append(out, LedgerEntry{
				Kind: ItemFirewall, Target: firewallRulePrefix + spec, Ownership: OwnershipRemoved,
				Unit: unit, RunID: runID, BeforeDigest: digest([]byte(spec)), BeforeSummary: spec,
			})
		}
	}
	return out
}

func diffSSHForLedger(unit contract.UnitID, runID contract.RunID, before, after contract.SSHView) []LedgerEntry {
	var out []LedgerEntry
	if before.Enabled != after.Enabled {
		bVal := strconv.FormatBool(before.Enabled)
		aVal := strconv.FormatBool(after.Enabled)
		out = append(out, LedgerEntry{
			Kind: ItemSSH, Target: sshEnabledTarget, Ownership: OwnershipChanged,
			Unit: unit, RunID: runID,
			BeforeDigest: digest([]byte(bVal)), AfterDigest: digest([]byte(aVal)),
			BeforeSummary: bVal, AfterSummary: aVal,
		})
	}
	for k, aVal := range after.Settings {
		bVal, existed := before.Settings[k]
		if !existed {
			out = append(out, LedgerEntry{
				Kind: ItemSSH, Target: sshSettingPrefix + k, Ownership: OwnershipCreated,
				Unit: unit, RunID: runID, AfterDigest: digest([]byte(aVal)), AfterSummary: aVal,
			})
		} else if bVal != aVal {
			out = append(out, LedgerEntry{
				Kind: ItemSSH, Target: sshSettingPrefix + k, Ownership: OwnershipChanged,
				Unit: unit, RunID: runID,
				BeforeDigest: digest([]byte(bVal)), AfterDigest: digest([]byte(aVal)),
				BeforeSummary: bVal, AfterSummary: aVal,
			})
		}
	}
	for k, bVal := range before.Settings {
		if _, exists := after.Settings[k]; !exists {
			out = append(out, LedgerEntry{
				Kind: ItemSSH, Target: sshSettingPrefix + k, Ownership: OwnershipRemoved,
				Unit: unit, RunID: runID, BeforeDigest: digest([]byte(bVal)), BeforeSummary: bVal,
			})
		}
	}
	return out
}

func diffFilesForLedger(unit contract.UnitID, runID contract.RunID, before, after []contract.FileEntry) ([]LedgerEntry, error) {
	bMap := make(map[string]contract.FileEntry, len(before))
	for _, f := range before {
		bMap[f.Path] = f
	}
	aMap := make(map[string]contract.FileEntry, len(after))
	for _, f := range after {
		aMap[f.Path] = f
	}
	var out []LedgerEntry
	for path, a := range aMap {
		b, existed := bMap[path]
		if !existed {
			ad, err := fileContentDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemFile, Target: path, Ownership: OwnershipCreated,
				Unit: unit, RunID: runID, AfterDigest: ad, AfterSummary: formatFileSummary(a),
			})
			continue
		}
		// Ignore ModTime for ownership tracking; timestamp-only changes are
		// not ownership mutations.
		if !sameFileContentAndMeta(b, a) {
			bd, err := fileContentDigest(b)
			if err != nil {
				return nil, err
			}
			ad, err := fileContentDigest(a)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemFile, Target: path, Ownership: OwnershipChanged,
				Unit: unit, RunID: runID, BeforeDigest: bd, AfterDigest: ad,
				BeforeSummary: formatFileSummary(b), AfterSummary: formatFileSummary(a),
			})
		}
	}
	for path, b := range bMap {
		if _, exists := aMap[path]; !exists {
			bd, err := fileContentDigest(b)
			if err != nil {
				return nil, err
			}
			out = append(out, LedgerEntry{
				Kind: ItemFile, Target: path, Ownership: OwnershipRemoved,
				Unit: unit, RunID: runID, BeforeDigest: bd, BeforeSummary: formatFileSummary(b),
			})
		}
	}
	return out, nil
}

func fileContentDigest(f contract.FileEntry) (contract.Digest, error) {
	f.ModTime = nil
	return canonicalJSONDigest(f)
}

func formatFileSummary(f contract.FileEntry) string {
	if f.Kind == contract.StateFileSymlink {
		return fmt.Sprintf("symlink->%s", f.Link)
	}
	return fmt.Sprintf("mode=%04o uid=%d gid=%d digest=%s", f.Mode, f.UID, f.GID, f.Digest)
}

func ledgerKey(kind LedgerItemKind, target string) string {
	return string(kind) + "\x00" + target
}

func sortLedgerEntries(entries []LedgerEntry) {
	slices.SortFunc(entries, func(a, b LedgerEntry) int {
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return cmp.Compare(a.Target, b.Target)
	})
}

// MergeLedgers merges a subsequent step's ledger into a cumulative baseline-
// relative ledger, preserving baseline before-values and collapsing net-zero
// create-then-remove cycles.
func MergeLedgers(base, next OwnershipLedger) (OwnershipLedger, error) {
	merged := make(map[string]LedgerEntry, len(base.Entries)+len(next.Entries))
	for _, en := range base.Entries {
		if err := validateLedgerEntry(en); err != nil {
			return OwnershipLedger{}, err
		}
		merged[ledgerKey(en.Kind, en.Target)] = cloneLedgerEntry(en)
	}
	for _, en := range next.Entries {
		if err := validateLedgerEntry(en); err != nil {
			return OwnershipLedger{}, err
		}
		k := ledgerKey(en.Kind, en.Target)
		prev, exists := merged[k]
		if !exists {
			merged[k] = cloneLedgerEntry(en)
			continue
		}
		combined, keep := mergeEntry(prev, en)
		if !keep {
			delete(merged, k)
			continue
		}
		merged[k] = combined
	}
	out := make([]LedgerEntry, 0, len(merged))
	for _, en := range merged {
		out = append(out, en)
	}
	sortLedgerEntries(out)
	return OwnershipLedger{Version: ledgerVersion, Entries: out}, nil
}

func mergeEntry(prev, next LedgerEntry) (LedgerEntry, bool) {
	switch prev.Ownership {
	case OwnershipCreated, OwnershipCreatedAuto:
		if next.Ownership == OwnershipRemoved {
			return LedgerEntry{}, false
		}
		out := cloneLedgerEntry(prev)
		out.Unit = next.Unit
		out.RunID = next.RunID
		out.AfterDigest = next.AfterDigest
		out.AfterSummary = next.AfterSummary
		out.AfterVersion = next.AfterVersion
		out.AfterMark = next.AfterMark
		if prev.Ownership == OwnershipCreatedAuto && next.AfterMark == contract.PackageMarkManual {
			out.Ownership = OwnershipCreated
			out.PulledBy = nil
		}
		if len(next.PulledBy) > 0 && out.Ownership == OwnershipCreatedAuto {
			out.PulledBy = sortUniqueStrings(append(out.PulledBy, next.PulledBy...))
		}
		return out, true
	case OwnershipChanged:
		out := cloneLedgerEntry(prev)
		out.Unit = next.Unit
		out.RunID = next.RunID
		if next.Ownership == OwnershipRemoved {
			out.Ownership = OwnershipRemoved
			out.AfterDigest = ""
			out.AfterSummary = ""
			out.AfterVersion = ""
			out.AfterMark = ""
			return out, true
		}
		out.AfterDigest = next.AfterDigest
		out.AfterSummary = next.AfterSummary
		out.AfterVersion = next.AfterVersion
		out.AfterMark = next.AfterMark
		if out.BeforeDigest != "" && out.BeforeDigest == out.AfterDigest {
			return LedgerEntry{}, false
		}
		return out, true
	case OwnershipRemoved:
		if next.Ownership == OwnershipCreated || next.Ownership == OwnershipCreatedAuto {
			if prev.BeforeDigest != "" && prev.BeforeDigest == next.AfterDigest {
				return LedgerEntry{}, false
			}
			out := cloneLedgerEntry(prev)
			out.Ownership = OwnershipChanged
			out.Unit = next.Unit
			out.RunID = next.RunID
			out.AfterDigest = next.AfterDigest
			out.AfterSummary = next.AfterSummary
			out.AfterVersion = next.AfterVersion
			out.AfterMark = next.AfterMark
			return out, true
		}
		return cloneLedgerEntry(next), true
	default:
		return cloneLedgerEntry(next), true
	}
}

func cloneLedgerEntry(en LedgerEntry) LedgerEntry {
	en.PulledBy = slices.Clone(en.PulledBy)
	return en
}

func validateLedgerEntry(en LedgerEntry) error {
	if !en.Kind.Valid() {
		return fmt.Errorf("%w: invalid ledger entry kind %q", ErrCorruptRecord, en.Kind)
	}
	if en.Target == "" {
		return fmt.Errorf("%w: ledger entry has empty target", ErrCorruptRecord)
	}
	if !en.Ownership.Valid() {
		return fmt.Errorf("%w: invalid ledger ownership %q for %q", ErrCorruptRecord, en.Ownership, en.Target)
	}
	return nil
}

// Lookup returns the LedgerEntry for kind and target, if present.
func (l *OwnershipLedger) Lookup(kind LedgerItemKind, target string) (LedgerEntry, bool) {
	if l == nil {
		return LedgerEntry{}, false
	}
	for _, en := range l.Entries {
		if en.Kind == kind && en.Target == target {
			return en, true
		}
	}
	return LedgerEntry{}, false
}

// LookupPackageUpgrade returns the ledger entry recording a kit-made change
// (upgrade) to a baseline package.
func (l *OwnershipLedger) LookupPackageUpgrade(mgr contract.PackageManager, name string) (LedgerEntry, bool) {
	en, ok := l.Lookup(ItemPackage, pkgKey(mgr, name))
	if !ok || en.Ownership != OwnershipChanged {
		return LedgerEntry{}, false
	}
	return en, true
}

// LookupCreatedAuto returns the ledger entry when (mgr, name) was recorded as
// created-auto.
func (l *OwnershipLedger) LookupCreatedAuto(mgr contract.PackageManager, name string) (LedgerEntry, bool) {
	en, ok := l.Lookup(ItemPackage, pkgKey(mgr, name))
	if !ok || en.Ownership != OwnershipCreatedAuto {
		return LedgerEntry{}, false
	}
	return en, true
}

// ShouldRetainAutoPackage reports whether a created-auto package must stay on
// revert because at least one installed package outside the ledger depends on
// it (ADR 0005 section 5). It returns the sorted external dependants.
func (l *OwnershipLedger) ShouldRetainAutoPackage(mgr contract.PackageManager, name string, externalReverseDeps map[string][]string) ([]string, bool) {
	if _, ok := l.LookupCreatedAuto(mgr, name); !ok {
		return nil, false
	}
	if len(externalReverseDeps) == 0 {
		return nil, false
	}
	key := pkgKey(mgr, name)
	deps := externalReverseDeps[key]
	if len(deps) == 0 {
		deps = externalReverseDeps[name]
	}
	if len(deps) == 0 {
		return nil, false
	}
	ownedCreated := make(map[string]bool, len(l.Entries))
	for _, en := range l.Entries {
		if en.Kind == ItemPackage && (en.Ownership == OwnershipCreated || en.Ownership == OwnershipCreatedAuto) {
			ownedCreated[en.Target] = true
			if en.PackageName != "" {
				ownedCreated[en.PackageName] = true
			}
		}
	}
	var external []string
	for _, dep := range deps {
		if dep == "" || ownedCreated[dep] || ownedCreated[pkgKey(mgr, dep)] {
			continue
		}
		external = append(external, dep)
	}
	external = sortUniqueStrings(external)
	return external, len(external) > 0
}

func (e *Engine) ledgerPath() string {
	return filepath.Join(e.opts.JournalDir, ledgerFile)
}

// WriteLedger writes ledger durably into the engine's journal under the
// journal lock.
func (e *Engine) WriteLedger(ctx context.Context, ledger OwnershipLedger) error {
	for _, en := range ledger.Entries {
		if err := validateLedgerEntry(en); err != nil {
			return err
		}
	}
	cp := OwnershipLedger{
		Version: ledgerVersion,
		Entries: make([]LedgerEntry, len(ledger.Entries)),
	}
	for i, en := range ledger.Entries {
		cp.Entries[i] = cloneLedgerEntry(en)
	}
	sortLedgerEntries(cp.Entries)
	l := &locks{e: e}
	return l.withJournal(ctx, func() error {
		return e.writeJSON(e.ledgerPath(), cp)
	})
}

// ReadLedger reads and validates the journal's ownership ledger without
// following symlinks. It returns (nil, nil) when no ledger exists yet.
func (e *Engine) ReadLedger() (*OwnershipLedger, error) {
	var ledger OwnershipLedger
	found, err := readJSON(e.ledgerPath(), &ledger)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !found {
		return nil, nil
	}
	if ledger.Version != ledgerVersion {
		return nil, fmt.Errorf("%w: unsupported ledger version %d", ErrCorruptRecord, ledger.Version)
	}
	for _, en := range ledger.Entries {
		if err := validateLedgerEntry(en); err != nil {
			return nil, err
		}
	}
	return &ledger, nil
}
