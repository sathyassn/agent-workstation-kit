package engine

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// APTActor classifies who requested an APT history stanza.
type APTActor string

// APT history actors recognised for origin proof.
const (
	APTActorUnattendedUpgrades APTActor = "unattended-upgrades"
	APTActorDPKGRepair         APTActor = "dpkg-repair"
	APTActorOther              APTActor = "other"
)

const (
	aptFieldStartDate   = "Start-Date"
	aptFieldEndDate     = "End-Date"
	aptFieldRequestedBy = "Requested-By"
	aptFieldCommandline = "Commandline"
	aptFieldUpgrade     = "Upgrade"
	aptFieldInstall     = "Install"
	aptAutoFlag         = "automatic"
	unattendedUser      = "unattended-upgrades"
	unattendedBin       = "unattended-upgrade"
	unattendedAbsBin    = "/usr/bin/unattended-upgrade"
	dpkgBin             = "dpkg"
	dpkgAbsBin          = "/usr/bin/dpkg"
	aptGetBin           = "apt-get"
	aptGetAbsBin        = "/usr/bin/apt-get"
	aptBin              = "apt"
	aptAbsBin           = "/usr/bin/apt"
)

// APTPackageChange records one package version transition from an APT Upgrade
// line, for example "openssl:amd64 (3.0.13-1, 3.0.13-2)".
type APTPackageChange struct {
	Name       string `json:"name"`
	Arch       string `json:"arch,omitempty"`
	OldVersion string `json:"old_version"`
	NewVersion string `json:"new_version"`
}

// APTPackageInstall records one package install from an APT Install line, for
// example "libnewdep:amd64 (1.0-1, automatic)".
type APTPackageInstall struct {
	Name      string `json:"name"`
	Arch      string `json:"arch,omitempty"`
	Version   string `json:"version"`
	Automatic bool   `json:"automatic"`
}

// APTHistoryStanza represents one stanza parsed from /var/log/apt/history.log.
type APTHistoryStanza struct {
	StartDate   string              `json:"start_date,omitempty"`
	EndDate     string              `json:"end_date,omitempty"`
	RequestedBy string              `json:"requested_by,omitempty"`
	Commandline string              `json:"commandline,omitempty"`
	Actor       APTActor            `json:"actor"`
	Upgrades    []APTPackageChange  `json:"upgrades,omitempty"`
	Installs    []APTPackageInstall `json:"installs,omitempty"`
}

// ParseAPTHistory parses Debian/Ubuntu /var/log/apt/history.log stanzas.
// Only stanzas with an explicit unattended-upgrades requester/command or a
// clean dpkg repair command are classified as proven OS external actors.
func ParseAPTHistory(r io.Reader) ([]APTHistoryStanza, error) {
	if r == nil {
		return nil, nil
	}
	sc := bufio.NewScanner(r)
	// Real apt history lines listing many packages can exceed the 64 KiB
	// default scanner buffer.
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var (
		stanzas []APTHistoryStanza
		cur     APTHistoryStanza
		inBlock bool
	)
	flush := func() {
		if !inBlock {
			return
		}
		cur.Actor = classifyAPTActor(cur.RequestedBy, cur.Commandline)
		stanzas = append(stanzas, cur)
		cur = APTHistoryStanza{}
		inBlock = false
	}

	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			flush()
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("apt history line %d: malformed header %q", lineNo, line)
		}
		inBlock = true
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case aptFieldStartDate:
			cur.StartDate = val
		case aptFieldEndDate:
			cur.EndDate = val
		case aptFieldRequestedBy:
			cur.RequestedBy = val
		case aptFieldCommandline:
			cur.Commandline = val
		case aptFieldUpgrade:
			upgrades, err := parseAPTUpgrades(val)
			if err != nil {
				return nil, fmt.Errorf("apt history line %d: %w", lineNo, err)
			}
			cur.Upgrades = append(cur.Upgrades, upgrades...)
		case aptFieldInstall:
			installs, err := parseAPTInstalls(val)
			if err != nil {
				return nil, fmt.Errorf("apt history line %d: %w", lineNo, err)
			}
			cur.Installs = append(cur.Installs, installs...)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read apt history: %w", err)
	}
	flush()
	return stanzas, nil
}

func classifyAPTActor(requestedBy, commandline string) APTActor {
	// Requested-By looks like "unattended-upgrades (0)" or "unattended-upgrades".
	reqUser := strings.TrimSpace(requestedBy)
	if idx := strings.IndexByte(reqUser, ' '); idx > 0 {
		reqUser = reqUser[:idx]
	}
	if reqUser == unattendedUser {
		return APTActorUnattendedUpgrades
	}
	fields := strings.Fields(commandline)
	if len(fields) == 0 {
		return APTActorOther
	}
	bin := fields[0]
	if bin == unattendedBin || bin == unattendedAbsBin {
		return APTActorUnattendedUpgrades
	}
	if isDPKGRepairCommand(fields) {
		return APTActorDPKGRepair
	}
	return APTActorOther
}

func isDPKGRepairCommand(fields []string) bool {
	if len(fields) < 2 {
		return false
	}
	bin := fields[0]
	args := fields[1:]
	if bin == dpkgBin || bin == dpkgAbsBin {
		return len(args) == 2 && args[0] == "--configure" && (args[1] == "-a" || args[1] == "--pending")
	}
	if bin != aptGetBin && bin != aptGetAbsBin && bin != aptBin && bin != aptAbsBin {
		return false
	}
	hasFix := false
	hasInstall := false
	for _, a := range args {
		switch {
		case a == "-f" || a == "--fix-broken":
			hasFix = true
		case a == "install":
			hasInstall = true
		case a == "-y" || a == "--yes" || a == "-q" || a == "-qq" || a == "--quiet" || strings.HasPrefix(a, "-o="):
			// Allowed non-interactive flags for repair.
		case strings.HasPrefix(a, "-"):
			// Reject unknown or package-selecting flags to avoid over-broad matching.
			return false
		default:
			// Positional package arguments mean an explicit package install,
			// not a pure dpkg repair.
			return false
		}
	}
	return hasFix && hasInstall
}

func splitTopLevelCommas(s string) ([]string, error) {
	var parts []string
	depth := 0
	start := 0
	for i := range len(s) {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return nil, fmt.Errorf("unbalanced ')' in %q", s)
			}
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if depth != 0 {
		return nil, fmt.Errorf("unclosed '(' in %q", s)
	}
	if tail := strings.TrimSpace(s[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts, nil
}

func parseAPTPkgItem(item string) (name, arch, parens string, err error) {
	openIdx := strings.IndexByte(item, '(')
	closeIdx := strings.LastIndexByte(item, ')')
	if openIdx <= 0 || closeIdx != len(item)-1 || closeIdx <= openIdx+1 {
		return "", "", "", fmt.Errorf("malformed apt package item %q", item)
	}
	spec := strings.TrimSpace(item[:openIdx])
	parens = strings.TrimSpace(item[openIdx+1 : closeIdx])
	name, arch, _ = strings.Cut(spec, ":")
	if name == "" {
		return "", "", "", fmt.Errorf("empty package name in %q", item)
	}
	return name, arch, parens, nil
}

func parseAPTUpgrades(val string) ([]APTPackageChange, error) {
	items, err := splitTopLevelCommas(val)
	if err != nil {
		return nil, err
	}
	out := make([]APTPackageChange, 0, len(items))
	for _, item := range items {
		name, arch, parens, err := parseAPTPkgItem(item)
		if err != nil {
			return nil, err
		}
		oldVer, newVer, ok := strings.Cut(parens, ",")
		if !ok {
			return nil, fmt.Errorf("malformed apt upgrade versions %q", item)
		}
		oldVer = strings.TrimSpace(oldVer)
		newVer = strings.TrimSpace(newVer)
		if oldVer == "" || newVer == "" {
			return nil, fmt.Errorf("empty apt upgrade version in %q", item)
		}
		out = append(out, APTPackageChange{
			Name: name, Arch: arch, OldVersion: oldVer, NewVersion: newVer,
		})
	}
	return out, nil
}

func parseAPTInstalls(val string) ([]APTPackageInstall, error) {
	items, err := splitTopLevelCommas(val)
	if err != nil {
		return nil, err
	}
	out := make([]APTPackageInstall, 0, len(items))
	for _, item := range items {
		name, arch, parens, err := parseAPTPkgItem(item)
		if err != nil {
			return nil, err
		}
		ver, extra, hasExtra := strings.Cut(parens, ",")
		ver = strings.TrimSpace(ver)
		if ver == "" {
			return nil, fmt.Errorf("empty apt install version in %q", item)
		}
		auto := hasExtra && strings.TrimSpace(extra) == aptAutoFlag
		out = append(out, APTPackageInstall{
			Name: name, Arch: arch, Version: ver, Automatic: auto,
		})
	}
	return out, nil
}

func aptPkgMatches(pkgName, aptName, aptArch string) bool {
	if pkgName == aptName {
		return true
	}
	if aptArch != "" && pkgName == aptName+":"+aptArch {
		return true
	}
	return false
}

// PackageProvenance supplies the package manager records and removal-simulation
// dependency evidence needed to prove package difference origins (ADR 0005
// section 5). Origin is never assumed.
type PackageProvenance struct {
	// APTHistory holds parsed stanzas from /var/log/apt/history.log in
	// chronological order.
	APTHistory []APTHistoryStanza
	// ExternalReverseDeps maps a package name (or "manager:name") to the
	// installed packages reported by a removal simulation as depending on it.
	ExternalReverseDeps map[string][]string
	// SecurityDepRequiredBy optionally maps a newly installed automatic package
	// name (or "apt:name") to the packages that depend on it. When non-nil, a
	// new auto-marked security-update dependency must be required by a baseline
	// package upgraded in the same unattended-upgrades stanza.
	SecurityDepRequiredBy map[string][]string
}

type versionHop struct {
	from      string
	to        string
	stanzaIdx int // -1 for kit ledger hops; >= 0 for chronological APT stanzas
	origin    DifferenceOrigin
	detail    string
}

// proveBaselinePackageVersionChange checks whether a version change on a
// baseline package whose manual/auto mark is unchanged has a proven origin:
// either a kit baseline upgrade recorded in the ownership ledger, or an
// unbroken APT/dpkg history chain from unattended-upgrades or dpkg repair.
// Homebrew keeps no requester log, so unrecorded Homebrew changes always fail.
func (p *PackageProvenance) proveBaselinePackageVersionChange(
	before, after contract.PackageEntry,
	ledger *OwnershipLedger,
) (DifferenceOrigin, string, bool) {
	if before.Manager != after.Manager || before.Name != after.Name || before.Mark != after.Mark || before.Version == after.Version {
		return "", "", false
	}

	// Direct kit-made upgrade recorded in the ownership ledger (works for both
	// APT and Homebrew).
	if ledger != nil {
		if en, ok := ledger.LookupPackageUpgrade(after.Manager, after.Name); ok &&
			en.BeforeVersion == before.Version && en.AfterVersion == after.Version &&
			en.BeforeMark == before.Mark && en.AfterMark == after.Mark {
			detail := fmt.Sprintf("kit ledger (%s run %s): %s -> %s", en.Unit, en.RunID, before.Version, after.Version)
			return OriginKitBaselineUpgrade, detail, true
		}
	}

	// Only APT keeps requester history; Homebrew keeps no record of who asked
	// for a change, so any unrecorded Homebrew upgrade has unknown origin.
	if after.Manager != contract.PackageManagerAPT || p == nil || len(p.APTHistory) == 0 {
		return "", "", false
	}

	var hops []versionHop
	if ledger != nil {
		if en, ok := ledger.LookupPackageUpgrade(after.Manager, after.Name); ok &&
			en.BeforeVersion != "" && en.AfterVersion != "" &&
			en.BeforeMark == before.Mark && en.AfterMark == after.Mark {
			hops = append(hops, versionHop{
				from:      en.BeforeVersion,
				to:        en.AfterVersion,
				stanzaIdx: -1,
				origin:    OriginKitBaselineUpgrade,
				detail:    fmt.Sprintf("kit ledger (%s %s->%s)", en.Unit, en.BeforeVersion, en.AfterVersion),
			})
		}
	}
	for idx, st := range p.APTHistory {
		if st.Actor != APTActorUnattendedUpgrades && st.Actor != APTActorDPKGRepair {
			continue
		}
		origin := OriginOSSecurityUpdate
		if st.Actor == APTActorDPKGRepair {
			origin = OriginDPKGRepair
		}
		for _, up := range st.Upgrades {
			if !aptPkgMatches(after.Name, up.Name, up.Arch) {
				continue
			}
			hops = append(hops, versionHop{
				from:      up.OldVersion,
				to:        up.NewVersion,
				stanzaIdx: idx,
				origin:    origin,
				detail:    fmt.Sprintf("apt history (%s %s: %s->%s)", st.Actor, st.StartDate, up.OldVersion, up.NewVersion),
			})
		}
	}

	chain, ok := findVersionChain(before.Version, after.Version, hops)
	if !ok {
		return "", "", false
	}
	// Report the primary origin of the proven chain.
	primary := chain[len(chain)-1].origin
	parts := make([]string, len(chain))
	for i, h := range chain {
		parts[i] = h.detail
	}
	return primary, strings.Join(parts, "; "), true
}

func findVersionChain(start, target string, hops []versionHop) ([]versionHop, bool) {
	type state struct {
		ver     string
		lastIdx int
		path    []versionHop
	}
	type visitKey struct {
		ver     string
		lastIdx int
	}
	queue := []state{{ver: start, lastIdx: -1}}
	visited := map[visitKey]bool{{ver: start, lastIdx: -1}: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, h := range hops {
			if h.from != cur.ver {
				continue
			}
			if h.stanzaIdx >= 0 && cur.lastIdx >= 0 && h.stanzaIdx < cur.lastIdx {
				continue
			}
			nextIdx := cur.lastIdx
			if h.stanzaIdx >= 0 {
				nextIdx = h.stanzaIdx
			}
			vk := visitKey{ver: h.to, lastIdx: nextIdx}
			if visited[vk] {
				continue
			}
			nextPath := append(slices.Clone(cur.path), h)
			if h.to == target {
				return nextPath, true
			}
			visited[vk] = true
			queue = append(queue, state{ver: h.to, lastIdx: nextIdx, path: nextPath})
		}
	}
	return nil, false
}

// proveSecurityUpdateAutoDep proves that a newly present automatic APT package
// was pulled in by an unattended-upgrades security update for a baseline
// package.
func (p *PackageProvenance) proveSecurityUpdateAutoDep(
	pkg contract.PackageEntry,
	baselinePkgs map[string]contract.PackageEntry,
) (string, bool) {
	if p == nil || pkg.Manager != contract.PackageManagerAPT || pkg.Mark != contract.PackageMarkAuto {
		return "", false
	}
	for _, st := range p.APTHistory {
		if st.Actor != APTActorUnattendedUpgrades {
			continue
		}
		matchedInstall := false
		for _, inst := range st.Installs {
			if aptPkgMatches(pkg.Name, inst.Name, inst.Arch) && inst.Automatic && inst.Version == pkg.Version {
				matchedInstall = true
				break
			}
		}
		if !matchedInstall {
			continue
		}
		// Find baseline packages upgraded in this exact security-update stanza.
		var upgradedBaseline []string
		for _, up := range st.Upgrades {
			if basePkg, ok := matchBaselineAPTPkg(up.Name, up.Arch, baselinePkgs); ok {
				upgradedBaseline = append(upgradedBaseline, basePkg.Name)
			}
		}
		upgradedBaseline = sortUniqueStrings(upgradedBaseline)
		if len(upgradedBaseline) == 0 {
			continue
		}
		if p.SecurityDepRequiredBy != nil {
			reqBy := p.SecurityDepRequiredBy[pkgKey(pkg.Manager, pkg.Name)]
			if len(reqBy) == 0 {
				reqBy = p.SecurityDepRequiredBy[pkg.Name]
			}
			var linked []string
			for _, r := range reqBy {
				if slices.Contains(upgradedBaseline, r) {
					linked = append(linked, r)
				}
			}
			linked = sortUniqueStrings(linked)
			if len(linked) == 0 {
				continue
			}
			return fmt.Sprintf("apt history (unattended-upgrades %s: auto dep of baseline %s)", st.StartDate, strings.Join(linked, ", ")), true
		}
		return fmt.Sprintf("apt history (unattended-upgrades %s: auto dep pulled with baseline %s)", st.StartDate, strings.Join(upgradedBaseline, ", ")), true
	}
	return "", false
}

func matchBaselineAPTPkg(aptName, aptArch string, baselinePkgs map[string]contract.PackageEntry) (contract.PackageEntry, bool) {
	if p, ok := baselinePkgs[pkgKey(contract.PackageManagerAPT, aptName)]; ok {
		return p, true
	}
	if aptArch != "" {
		if p, ok := baselinePkgs[pkgKey(contract.PackageManagerAPT, aptName+":"+aptArch)]; ok {
			return p, true
		}
	}
	return contract.PackageEntry{}, false
}
