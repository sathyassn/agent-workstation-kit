package baseline

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gowebpki/jcs"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// NormaliseStateView validates and canonically sorts v so identical machine
// states produce byte-identical canonical JSON and SHA-256 digests, matching
// engine.NormaliseStateView.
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

// StateDigest computes the canonical RFC 8785 SHA-256 digest of v.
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
		return "", fmt.Errorf("marshal canonical view: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise JSON: %w", err)
	}
	sum := sha256.Sum256(canon)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}

func normalisePackages(in []contract.PackageEntry) ([]contract.PackageEntry, error) {
	out := make([]contract.PackageEntry, 0, len(in))
	seen := make(map[string]contract.PackageEntry, len(in))
	for _, p := range in {
		if !p.Manager.Valid() {
			return nil, fmt.Errorf("%w: package %q has invalid manager %q", ErrConfig, p.Name, p.Manager)
		}
		if p.Name == "" || strings.ContainsAny(p.Name, " \t\r\n\x00") {
			return nil, fmt.Errorf("%w: invalid package name %q", ErrConfig, p.Name)
		}
		if p.Version == "" || strings.ContainsAny(p.Version, "\r\n\x00") {
			return nil, fmt.Errorf("%w: package %q has invalid version %q", ErrConfig, p.Name, p.Version)
		}
		if !p.Mark.Valid() {
			return nil, fmt.Errorf("%w: package %q has invalid mark %q", ErrConfig, p.Name, p.Mark)
		}
		cp := p
		if p.InstalledAt != nil && !p.InstalledAt.IsZero() {
			t := p.InstalledAt.UTC()
			cp.InstalledAt = &t
		} else {
			cp.InstalledAt = nil
		}
		key := string(cp.Manager) + ":" + cp.Name
		if prev, dup := seen[key]; dup {
			if prev.Version != cp.Version || prev.Mark != cp.Mark || !sameTimePtr(prev.InstalledAt, cp.InstalledAt) {
				return nil, fmt.Errorf("%w: duplicate conflicting package %q", ErrConfig, key)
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

func normaliseAccounts(in []contract.AccountEntry) ([]contract.AccountEntry, error) {
	out := make([]contract.AccountEntry, 0, len(in))
	seen := make(map[string]contract.AccountEntry, len(in))
	for _, a := range in {
		if a.Name == "" || strings.ContainsAny(a.Name, " \t\r\n\x00:") {
			return nil, fmt.Errorf("%w: invalid account name %q", ErrConfig, a.Name)
		}
		if a.UID < 0 || a.GID < 0 {
			return nil, fmt.Errorf("%w: account %q has negative uid/gid", ErrConfig, a.Name)
		}
		if a.Home != "" {
			if err := validateAbsCleanPath(a.Home); err != nil {
				return nil, fmt.Errorf("%w: account %q home: %w", ErrConfig, a.Name, err)
			}
		}
		cp := contract.AccountEntry{
			Name:           a.Name,
			UID:            a.UID,
			GID:            a.GID,
			Home:           a.Home,
			Shell:          a.Shell,
			Groups:         sortUnique(a.Groups),
			AuthorizedKeys: sortUnique(a.AuthorizedKeys),
		}
		if prev, dup := seen[cp.Name]; dup {
			if prev.UID != cp.UID || prev.GID != cp.GID || prev.Home != cp.Home || prev.Shell != cp.Shell ||
				!slices.Equal(prev.Groups, cp.Groups) || !slices.Equal(prev.AuthorizedKeys, cp.AuthorizedKeys) {
				return nil, fmt.Errorf("%w: duplicate conflicting account %q", ErrConfig, cp.Name)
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

func normaliseGroups(in []contract.GroupEntry) ([]contract.GroupEntry, error) {
	out := make([]contract.GroupEntry, 0, len(in))
	seen := make(map[string]contract.GroupEntry, len(in))
	for _, g := range in {
		if g.Name == "" || strings.ContainsAny(g.Name, " \t\r\n\x00:") {
			return nil, fmt.Errorf("%w: invalid group name %q", ErrConfig, g.Name)
		}
		if g.GID < 0 {
			return nil, fmt.Errorf("%w: group %q has negative gid", ErrConfig, g.Name)
		}
		cp := contract.GroupEntry{
			Name:    g.Name,
			GID:     g.GID,
			Members: sortUnique(g.Members),
		}
		if prev, dup := seen[cp.Name]; dup {
			if prev.GID != cp.GID || !slices.Equal(prev.Members, cp.Members) {
				return nil, fmt.Errorf("%w: duplicate conflicting group %q", ErrConfig, cp.Name)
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

func normaliseServices(in []contract.ServiceEntry) ([]contract.ServiceEntry, error) {
	out := make([]contract.ServiceEntry, 0, len(in))
	seen := make(map[string]contract.ServiceEntry, len(in))
	for _, s := range in {
		if !s.Manager.Valid() {
			return nil, fmt.Errorf("%w: service %q has invalid manager %q", ErrConfig, s.Name, s.Manager)
		}
		if s.Name == "" || strings.ContainsAny(s.Name, " \t\r\n\x00") {
			return nil, fmt.Errorf("%w: invalid service name %q", ErrConfig, s.Name)
		}
		key := string(s.Manager) + ":" + s.Name
		if prev, dup := seen[key]; dup {
			if prev != s {
				return nil, fmt.Errorf("%w: duplicate conflicting service %q", ErrConfig, key)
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
			return contract.FirewallView{}, fmt.Errorf("%w: invalid firewall rule %q", ErrConfig, r.Spec)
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
			return contract.SSHView{}, fmt.Errorf("%w: invalid SSH setting key %q", ErrConfig, k)
		}
		out.Settings[k] = strings.TrimSpace(val)
	}
	return out, nil
}

func normaliseFiles(in []contract.FileEntry) ([]contract.FileEntry, error) {
	out := make([]contract.FileEntry, 0, len(in))
	seen := make(map[string]contract.FileEntry, len(in))
	for _, f := range in {
		if err := validateAbsCleanPath(f.Path); err != nil {
			return nil, fmt.Errorf("%w: file entry: %w", ErrConfig, err)
		}
		if !f.Kind.Valid() {
			return nil, fmt.Errorf("%w: file %q has invalid kind %q", ErrConfig, f.Path, f.Kind)
		}
		if f.Kind == contract.StateFileAbsent {
			if prev, dup := seen[f.Path]; dup && prev.Kind != contract.StateFileAbsent {
				return nil, fmt.Errorf("%w: duplicate conflicting file %q", ErrConfig, f.Path)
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
			if prev.Kind == contract.StateFileAbsent ||
				prev.Kind != cp.Kind || prev.Mode != cp.Mode || prev.UID != cp.UID || prev.GID != cp.GID ||
				prev.Digest != cp.Digest || prev.Link != cp.Link || prev.MetadataDigest != cp.MetadataDigest ||
				!sameTimePtr(prev.ModTime, cp.ModTime) {
				return nil, fmt.Errorf("%w: duplicate conflicting file %q", ErrConfig, cp.Path)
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

func validateAbsCleanPath(p string) error {
	if p == "" || !filepath.IsAbs(p) {
		return fmt.Errorf("path %q must be absolute", p)
	}
	if strings.ContainsRune(p, '\x00') {
		return fmt.Errorf("path %q contains NUL byte", p)
	}
	if filepath.Clean(p) != p {
		return fmt.Errorf("path %q must be clean", p)
	}
	return nil
}

func sortUnique(in []string) []string {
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

func sameTimePtr(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Equal(*b)
}
