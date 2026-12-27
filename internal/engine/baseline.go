package engine

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gowebpki/jcs"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	// BaselineRecordVersion is the schema version written to baseline.json and
	// baseline-receipt.json.
	BaselineRecordVersion = 1
	// BaselineRecordFile is the filename for the immutable baseline snapshot.
	BaselineRecordFile = "baseline.json"
	// BaselineReceiptFile is the filename for the non-secret public export
	// baseline receipt (ADR 0005 section 5 and section 11).
	BaselineReceiptFile = "baseline-receipt.json"
)

// canonicalPathOrAncestor resolves symlinks on the deepest existing ancestor
// of path so macOS symlinked temp roots (such as /var -> /private/var) walk
// cleanly with O_NOFOLLOW even before leaf directories exist.
func canonicalPathOrAncestor(path string) (string, error) {
	clean := filepath.Clean(path)
	var tail []string
	cur := clean
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || cur == "/" {
			return "", fmt.Errorf("stat %q: %w", cur, err)
		}
		tail = append(tail, filepath.Base(cur))
		cur = filepath.Dir(cur)
	}
	base, err := canonical(cur)
	if err != nil {
		return "", err
	}
	for _, seg := range slices.Backward(tail) {
		base = filepath.Join(base, seg)
	}
	return base, nil
}

// RequiresRootBaseline reports whether applying unit in scope requires the
// root baseline receipt to exist in the public export first (SPC-001
// "Baselines", ADR 0005 section 5).
//
// Root scopes (except baseline itself and read-only audits) and macOS
// packages-user require the root baseline. Standalone user-scope units use an
// account-local baseline instead.
func RequiresRootBaseline(unit contract.UnitID, scope contract.Scope) bool {
	if unit == contract.UnitBaseline || unit == contract.UnitDoctor || unit == contract.UnitAuditAgent {
		return false
	}
	if unit == contract.UnitPackagesUser {
		return true
	}
	return scope == contract.ScopeRoot
}

// RequiresAccountBaseline reports whether applying unit in scope requires an
// account-local baseline (or a verified root baseline receipt) before mutating
// account state (SPC-001 "Baselines").
func RequiresAccountBaseline(unit contract.UnitID, scope contract.Scope) bool {
	if unit == contract.UnitBaseline || unit == contract.UnitDoctor || unit == contract.UnitAuditAgent {
		return false
	}
	if RequiresRootBaseline(unit, scope) {
		return false
	}
	return scope == contract.ScopeUser
}

// AccountBaselinePath returns the path to the account-local baseline record
// stored in this engine's account state directory (Options.JournalDir).
func (e *Engine) AccountBaselinePath() string {
	if e.opts.JournalDir == "" {
		return ""
	}
	return filepath.Join(e.opts.JournalDir, BaselineRecordFile)
}

// ReadAccountBaselineRecord reads and validates the account-local baseline
// record from AccountBaselinePath without following symlinks. It returns
// (nil, nil) when no account-local baseline exists yet.
func (e *Engine) ReadAccountBaselineRecord() (*contract.BaselineRecord, error) {
	path := e.AccountBaselinePath()
	if path == "" {
		return nil, nil
	}
	rec, err := ReadBaselineRecord(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return rec, nil
}

// CheckBaselineGate refuses machine-changing units when no valid baseline is
// present (SPC-001 "Baselines", ADR 0005 section 5).
//
//   - Units requiring the root baseline (root scopes except baseline/doctor,
//     and macOS packages-user) fail closed when Options.PublicExportDir is
//     empty or lacks a valid verified root baseline receipt.
//   - Standalone user-scope units require a valid account-local baseline
//     (ScopeUser) in AccountBaselinePath, or a verified root baseline receipt
//     in Options.PublicExportDir.
func (e *Engine) CheckBaselineGate(unit contract.UnitID, scope contract.Scope) error {
	if RequiresRootBaseline(unit, scope) {
		if e.opts.PublicExportDir == "" {
			return fmt.Errorf("%w: %s requires PublicExportDir configured with a verified root baseline receipt", ErrBaselineRequired, unit)
		}
		rec, err := e.ReadPublicBaselineReceipt()
		if err != nil {
			return fmt.Errorf("%w: %s requires baseline scope first: %s: %w. The preview of the part baseline says what to do with this file",
				ErrBaselineRequired, unit, filepath.Join(e.opts.PublicExportDir, BaselineReceiptFile), err)
		}
		if rec == nil || rec.Outcome != contract.OutcomeVerified {
			return fmt.Errorf("%w: %s requires a verified root baseline receipt in %s", ErrBaselineRequired, unit, e.opts.PublicExportDir)
		}
		if e.opts.BaselineRecord == "" {
			return nil
		}
		switch _, err := os.Lstat(e.opts.BaselineRecord); {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("%w: %s: the receipt is there, but its record %s is not. The preview of the part baseline says what to do",
				ErrBaselineRequired, unit, e.opts.BaselineRecord)
		case err != nil:
			return fmt.Errorf("%w: %s: look at the baseline record: %w", ErrBaselineRequired, unit, err)
		}
		return nil
	}
	if RequiresAccountBaseline(unit, scope) {
		if acctPath := e.AccountBaselinePath(); acctPath != "" {
			acctRec, err := e.ReadAccountBaselineRecord()
			if err != nil {
				return fmt.Errorf("%w: %s account-local baseline invalid: %w", ErrBaselineRequired, unit, err)
			}
			if acctRec != nil {
				if acctRec.Scope != contract.ScopeUser {
					return fmt.Errorf("%w: %s account-local baseline in %s has scope %q, want %q", ErrBaselineRequired, unit, acctPath, acctRec.Scope, contract.ScopeUser)
				}
				return nil
			}
		}
		if e.opts.PublicExportDir != "" {
			pubRec, err := e.ReadPublicBaselineReceipt()
			if err != nil {
				return fmt.Errorf("%w: %s requires baseline scope first: %w", ErrBaselineRequired, unit, err)
			}
			if pubRec != nil && pubRec.Outcome == contract.OutcomeVerified {
				return nil
			}
		}
		return fmt.Errorf("%w: %s requires an account-local baseline in %s before changing account state", ErrBaselineRequired, unit, e.AccountBaselinePath())
	}
	return nil
}

// ReadPublicBaselineReceipt reads and validates the exported root baseline
// receipt from Options.PublicExportDir without following symlinks. It returns
// (nil, nil) when no public receipt file exists yet.
func (e *Engine) ReadPublicBaselineReceipt() (*contract.BaselineReceiptExport, error) {
	if e.opts.PublicExportDir == "" {
		return nil, nil
	}
	path := filepath.Join(e.opts.PublicExportDir, BaselineReceiptFile)
	var rec contract.BaselineReceiptExport
	found, err := readJSON(path, &rec)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !found {
		return nil, nil
	}
	if err := validateBaselineReceiptExport(&rec); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
	}
	return &rec, nil
}

func validateBaselineReceiptExport(rec *contract.BaselineReceiptExport) error {
	switch {
	case rec.Version != BaselineRecordVersion:
		return fmt.Errorf("unsupported baseline receipt version %d", rec.Version)
	case rec.Unit != contract.UnitBaseline:
		return fmt.Errorf("baseline receipt unit = %q, want %q", rec.Unit, contract.UnitBaseline)
	case !rec.Label.Valid():
		return fmt.Errorf("invalid baseline label %q", rec.Label)
	case !validDigest(rec.StateDigest):
		return fmt.Errorf("invalid baseline state digest %q", rec.StateDigest)
	case rec.CapturedAt.IsZero():
		return errors.New("baseline receipt missing captured_at")
	case !rec.Outcome.Valid():
		return fmt.Errorf("invalid baseline receipt outcome %q", rec.Outcome)
	default:
		return nil
	}
}

// ReadBaselineRecord reads, decodes and verifies an immutable baseline record
// from path without following symlinks.
func ReadBaselineRecord(path string) (*contract.BaselineRecord, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: baseline path %q must be absolute", ErrInvalidOptions, path)
	}
	// Resolve only the parent folder (system links such as /var on macOS), then
	// look at the record itself with Lstat: a link there, dangling or not, is
	// refused rather than read through or taken as a missing record.
	dir, err := canonicalPathOrAncestor(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	resolved := filepath.Join(dir, filepath.Base(path))
	st, err := os.Lstat(resolved)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("read baseline %q: %w", path, fs.ErrNotExist)
	case err != nil:
		return nil, fmt.Errorf("stat baseline %q: %w", path, err)
	case !st.Mode().IsRegular():
		return nil, fmt.Errorf("%w: baseline %q is not a regular file (mode %s)", ErrCorruptRecord, path, st.Mode().Type())
	}
	var rec contract.BaselineRecord
	found, err := readJSON(resolved, &rec)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("read baseline %q: %w", path, fs.ErrNotExist)
	}
	if err := validateBaselineRecord(&rec); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
	}
	gotDigest, err := StateDigest(rec.State)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
	}
	if gotDigest != rec.StateDigest {
		return nil, fmt.Errorf("%w: baseline state digest mismatch (recorded %s, computed %s)", ErrCorruptRecord, rec.StateDigest, gotDigest)
	}
	return &rec, nil
}

func validateBaselineRecord(rec *contract.BaselineRecord) error {
	switch {
	case rec.Version != BaselineRecordVersion:
		return fmt.Errorf("unsupported baseline record version %d", rec.Version)
	case !rec.Label.Valid():
		return fmt.Errorf("invalid baseline label %q", rec.Label)
	case !rec.Scope.Valid():
		return fmt.Errorf("invalid baseline scope %q", rec.Scope)
	case rec.CapturedAt.IsZero():
		return errors.New("baseline missing captured_at")
	case !validDigest(rec.StateDigest):
		return fmt.Errorf("invalid baseline state digest %q", rec.StateDigest)
	case len(rec.Coverage) == 0:
		return errors.New("baseline missing coverage list")
	default:
		return nil
	}
}

// NormaliseStateView validates v and returns a canonically ordered copy so
// identical machine states always produce identical JSON and SHA-256 digests.
// Duplicate conflicting entries and malformed paths or enums are refused.
func NormaliseStateView(v contract.StateView) (contract.StateView, error) {
	out := contract.StateView{
		Hostname: contract.HostnameView{
			Static:    strings.TrimSpace(v.Hostname.Static),
			Pretty:    strings.TrimSpace(v.Hostname.Pretty),
			Transient: strings.TrimSpace(v.Hostname.Transient),
			LocalName: strings.TrimSpace(v.Hostname.LocalName),
		},
	}
	if v.CapturedAt != nil && !v.CapturedAt.IsZero() {
		t := v.CapturedAt.UTC()
		out.CapturedAt = &t
	}

	pkgs, err := normalisePackages(v.Packages)
	if err != nil {
		return contract.StateView{}, err
	}
	out.Packages = pkgs

	accts, err := normaliseAccounts(v.Accounts)
	if err != nil {
		return contract.StateView{}, err
	}
	out.Accounts = accts

	groups, err := normaliseGroups(v.Groups)
	if err != nil {
		return contract.StateView{}, err
	}
	out.Groups = groups

	svcs, err := normaliseServices(v.Services)
	if err != nil {
		return contract.StateView{}, err
	}
	out.Services = svcs

	fw, err := normaliseFirewall(v.Firewall)
	if err != nil {
		return contract.StateView{}, err
	}
	out.Firewall = fw

	sshView, err := normaliseSSH(v.SSH)
	if err != nil {
		return contract.StateView{}, err
	}
	out.SSH = sshView

	files, err := normaliseFiles(v.Files)
	if err != nil {
		return contract.StateView{}, err
	}
	out.Files = files

	return out, nil
}

func normalisePackages(in []contract.PackageEntry) ([]contract.PackageEntry, error) {
	out := make([]contract.PackageEntry, 0, len(in))
	seen := make(map[string]contract.PackageEntry, len(in))
	for _, p := range in {
		if !p.Manager.Valid() {
			return nil, fmt.Errorf("%w: package %q has invalid manager %q", ErrInvalidStateView, p.Name, p.Manager)
		}
		if p.Name == "" || strings.ContainsAny(p.Name, " \t\r\n\x00") {
			return nil, fmt.Errorf("%w: invalid package name %q", ErrInvalidStateView, p.Name)
		}
		if p.Version == "" || strings.ContainsAny(p.Version, "\r\n\x00") {
			return nil, fmt.Errorf("%w: package %q has invalid version %q", ErrInvalidStateView, p.Name, p.Version)
		}
		if !p.Mark.Valid() {
			return nil, fmt.Errorf("%w: package %q has invalid mark %q", ErrInvalidStateView, p.Name, p.Mark)
		}
		cp := p
		if p.InstalledAt != nil && !p.InstalledAt.IsZero() {
			t := p.InstalledAt.UTC()
			cp.InstalledAt = &t
		} else {
			cp.InstalledAt = nil
		}
		key := pkgKey(cp.Manager, cp.Name)
		if prev, dup := seen[key]; dup {
			if !samePackageEntry(prev, cp) {
				return nil, fmt.Errorf("%w: duplicate conflicting package %q", ErrInvalidStateView, key)
			}
			continue
		}
		seen[key] = cp
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b contract.PackageEntry) int {
		if c := cmp.Compare(a.Manager, b.Manager); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func pkgKey(mgr contract.PackageManager, name string) string {
	return string(mgr) + ":" + name
}

func samePackageEntry(a, b contract.PackageEntry) bool {
	return a.Manager == b.Manager && a.Name == b.Name && a.Version == b.Version &&
		a.Mark == b.Mark && sameTimePtr(a.InstalledAt, b.InstalledAt)
}

func sameTimePtr(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Equal(*b)
}

func normaliseAccounts(in []contract.AccountEntry) ([]contract.AccountEntry, error) {
	out := make([]contract.AccountEntry, 0, len(in))
	seen := make(map[string]contract.AccountEntry, len(in))
	for _, a := range in {
		if a.Name == "" || strings.ContainsAny(a.Name, " \t\r\n\x00:") {
			return nil, fmt.Errorf("%w: invalid account name %q", ErrInvalidStateView, a.Name)
		}
		if a.UID < 0 || a.GID < 0 {
			return nil, fmt.Errorf("%w: account %q has negative uid/gid", ErrInvalidStateView, a.Name)
		}
		if a.Home != "" {
			if err := validateStatePath(a.Home); err != nil {
				return nil, fmt.Errorf("%w: account %q home: %w", ErrInvalidStateView, a.Name, err)
			}
		}
		cp := contract.AccountEntry{
			Name:           a.Name,
			UID:            a.UID,
			GID:            a.GID,
			Home:           a.Home,
			Shell:          a.Shell,
			Groups:         sortUniqueStrings(a.Groups),
			AuthorizedKeys: sortUniqueStrings(a.AuthorizedKeys),
		}
		if prev, dup := seen[cp.Name]; dup {
			if !sameAccountEntry(prev, cp) {
				return nil, fmt.Errorf("%w: duplicate conflicting account %q", ErrInvalidStateView, cp.Name)
			}
			continue
		}
		seen[cp.Name] = cp
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b contract.AccountEntry) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func sameAccountEntry(a, b contract.AccountEntry) bool {
	return a.Name == b.Name && a.UID == b.UID && a.GID == b.GID &&
		a.Home == b.Home && a.Shell == b.Shell &&
		slices.Equal(a.Groups, b.Groups) && slices.Equal(a.AuthorizedKeys, b.AuthorizedKeys)
}

func normaliseGroups(in []contract.GroupEntry) ([]contract.GroupEntry, error) {
	out := make([]contract.GroupEntry, 0, len(in))
	seen := make(map[string]contract.GroupEntry, len(in))
	for _, g := range in {
		if g.Name == "" || strings.ContainsAny(g.Name, " \t\r\n\x00:") {
			return nil, fmt.Errorf("%w: invalid group name %q", ErrInvalidStateView, g.Name)
		}
		if g.GID < 0 {
			return nil, fmt.Errorf("%w: group %q has negative gid", ErrInvalidStateView, g.Name)
		}
		cp := contract.GroupEntry{
			Name:    g.Name,
			GID:     g.GID,
			Members: sortUniqueStrings(g.Members),
		}
		if prev, dup := seen[cp.Name]; dup {
			if !sameGroupEntry(prev, cp) {
				return nil, fmt.Errorf("%w: duplicate conflicting group %q", ErrInvalidStateView, cp.Name)
			}
			continue
		}
		seen[cp.Name] = cp
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b contract.GroupEntry) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func sameGroupEntry(a, b contract.GroupEntry) bool {
	return a.Name == b.Name && a.GID == b.GID && slices.Equal(a.Members, b.Members)
}

func normaliseServices(in []contract.ServiceEntry) ([]contract.ServiceEntry, error) {
	out := make([]contract.ServiceEntry, 0, len(in))
	seen := make(map[string]contract.ServiceEntry, len(in))
	for _, s := range in {
		if !s.Manager.Valid() {
			return nil, fmt.Errorf("%w: service %q has invalid manager %q", ErrInvalidStateView, s.Name, s.Manager)
		}
		if s.Name == "" || strings.ContainsAny(s.Name, " \t\r\n\x00") {
			return nil, fmt.Errorf("%w: invalid service name %q", ErrInvalidStateView, s.Name)
		}
		key := svcKey(s.Manager, s.Name)
		if prev, dup := seen[key]; dup {
			if prev != s {
				return nil, fmt.Errorf("%w: duplicate conflicting service %q", ErrInvalidStateView, key)
			}
			continue
		}
		seen[key] = s
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b contract.ServiceEntry) int {
		if c := cmp.Compare(a.Manager, b.Manager); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func svcKey(mgr contract.ServiceManager, name string) string {
	return string(mgr) + ":" + name
}

func normaliseFirewall(in contract.FirewallView) (contract.FirewallView, error) {
	out := contract.FirewallView{
		Provider:        in.Provider,
		Enabled:         in.Enabled,
		DefaultIncoming: strings.TrimSpace(in.DefaultIncoming),
		DefaultOutgoing: strings.TrimSpace(in.DefaultOutgoing),
		DefaultForward:  strings.TrimSpace(in.DefaultForward),
		Rules:           make([]contract.FirewallRule, 0, len(in.Rules)),
	}
	seen := make(map[string]bool, len(in.Rules))
	for _, r := range in.Rules {
		spec := strings.TrimSpace(r.Spec)
		if spec == "" || strings.ContainsAny(spec, "\r\n\x00") {
			return contract.FirewallView{}, fmt.Errorf("%w: invalid firewall rule %q", ErrInvalidStateView, r.Spec)
		}
		if seen[spec] {
			continue
		}
		seen[spec] = true
		out.Rules = append(out.Rules, contract.FirewallRule{Spec: spec})
	}
	slices.SortFunc(out.Rules, func(a, b contract.FirewallRule) int {
		return cmp.Compare(a.Spec, b.Spec)
	})
	return out, nil
}

func normaliseSSH(in contract.SSHView) (contract.SSHView, error) {
	out := contract.SSHView{Enabled: in.Enabled}
	if len(in.Settings) == 0 {
		return out, nil
	}
	out.Settings = make(map[string]string, len(in.Settings))
	for k, val := range in.Settings {
		k = strings.TrimSpace(k)
		if k == "" || strings.ContainsAny(k, " \t\r\n\x00") {
			return contract.SSHView{}, fmt.Errorf("%w: invalid SSH setting key %q", ErrInvalidStateView, k)
		}
		out.Settings[k] = strings.TrimSpace(val)
	}
	return out, nil
}

func normaliseFiles(in []contract.FileEntry) ([]contract.FileEntry, error) {
	out := make([]contract.FileEntry, 0, len(in))
	seen := make(map[string]contract.FileEntry, len(in))
	for _, f := range in {
		if err := validateStatePath(f.Path); err != nil {
			return nil, fmt.Errorf("%w: file entry: %w", ErrInvalidStateView, err)
		}
		if !f.Kind.Valid() {
			return nil, fmt.Errorf("%w: file %q has invalid kind %q", ErrInvalidStateView, f.Path, f.Kind)
		}
		if f.Kind == contract.StateFileAbsent {
			// Absent entries canonicalise to omission so explicit absence and
			// omission produce the exact same normalised view and digest.
			if prev, dup := seen[f.Path]; dup && prev.Kind != contract.StateFileAbsent {
				return nil, fmt.Errorf("%w: duplicate conflicting file %q", ErrInvalidStateView, f.Path)
			}
			seen[f.Path] = contract.FileEntry{Path: f.Path, Kind: contract.StateFileAbsent}
			continue
		}
		cp := f
		if f.ModTime != nil && !f.ModTime.IsZero() {
			t := f.ModTime.UTC()
			cp.ModTime = &t
		} else {
			cp.ModTime = nil
		}
		if prev, dup := seen[cp.Path]; dup {
			if prev.Kind == contract.StateFileAbsent || !sameFileEntry(prev, cp) {
				return nil, fmt.Errorf("%w: duplicate conflicting file %q", ErrInvalidStateView, cp.Path)
			}
			continue
		}
		seen[cp.Path] = cp
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b contract.FileEntry) int {
		return cmp.Compare(a.Path, b.Path)
	})
	return out, nil
}

func sameFileEntry(a, b contract.FileEntry) bool {
	return sameFileContentAndMeta(a, b) && sameTimePtr(a.ModTime, b.ModTime)
}

func sameFileContentAndMeta(a, b contract.FileEntry) bool {
	return a.Path == b.Path && a.Kind == b.Kind && a.Mode == b.Mode &&
		a.UID == b.UID && a.GID == b.GID && a.Digest == b.Digest &&
		a.Link == b.Link && a.MetadataDigest == b.MetadataDigest
}

func validateStatePath(p string) error {
	if p == "" || !filepath.IsAbs(p) {
		return fmt.Errorf("path %q must be absolute", p)
	}
	if strings.ContainsRune(p, '\x00') {
		return fmt.Errorf("path %q contains NUL byte", p)
	}
	if filepath.Clean(p) != p {
		return fmt.Errorf("path %q must be clean (no .. or redundant separators)", p)
	}
	return nil
}

func sortUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := slices.Clone(in)
	slices.Sort(cp)
	cp = slices.Compact(cp)
	if len(cp) == 0 {
		return nil
	}
	return cp
}

// StateDigest computes the canonical RFC 8785 SHA-256 state digest over the
// normalised StateView (ADR 0005 section 5). It covers exactly the baseline
// provider categories in StateView and nothing else.
func StateDigest(v contract.StateView) (contract.Digest, error) {
	norm, err := NormaliseStateView(v)
	if err != nil {
		return "", err
	}
	return canonicalJSONDigest(norm)
}

func canonicalJSONDigest(v any) (contract.Digest, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("marshal state for digest: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise state JSON: %w", err)
	}
	sum := sha256.Sum256(canon)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}
