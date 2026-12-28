package darwin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	dsclTool        = "/usr/bin/dscl"
	launchctlTool   = "/bin/launchctl"
	pkgutilTool     = "/usr/sbin/pkgutil"
	appFirewallTool = "/usr/libexec/ApplicationFirewall/socketfilterfw"

	launchDaemonsDir = "/Library/LaunchDaemons"
	launchAgentsDir  = "/Library/LaunchAgents"
	plistSuffix      = ".plist"
	remoteLoginLabel = "com.openssh.sshd"

	usersNode      = "/Users"
	groupsNode     = "/Groups"
	primaryGroupID = "PrimaryGroupID"
	uniqueID       = "UniqueID"
	homeFolder     = "NFSHomeDirectory"
	userShell      = "UserShell"

	// wordEnabled is what macOS tools print for a thing that is on.
	wordEnabled = "enabled"

	// firstPersonUID is the first user ID that macOS gives to a person.
	firstPersonUID = 500
	// unsignedID turns the negative ID that dscl prints for accounts such as
	// nobody into the ID that the system uses.
	unsignedID = 1 << 32
)

// launchOverride is one line of `launchctl print-disabled system`. Earlier
// macOS releases print true for disabled and false for enabled.
var launchOverride = regexp.MustCompile(`(?m)^\s*"([^"\s]+)" => (enabled|disabled|true|false)\s*$`)

func hostStateFiles() []string {
	return []string{
		"/private/etc/hosts", "/private/etc/sudoers", "/private/etc/ssh/sshd_config",
		"/private/etc/pam.d/sudo_local", "/private/etc/pf.conf", "/private/etc/fstab",
		"/private/etc/synthetic.conf", "/private/etc/shells", "/private/etc/paths",
		"/private/etc/zprofile", "/private/etc/zshrc",
	}
}

func hostStateFolders() []string {
	return []string{"/private/etc/sudoers.d", "/private/etc/ssh/sshd_config.d", "/private/etc/paths.d"}
}

// ReadHostState reads the state of this Mac that the baseline records. It
// leaves out what changes by itself: running jobs and modification times.
func ReadHostState(ctx context.Context, r platform.HostReader) (contract.StateView, error) {
	var v contract.StateView
	var err error
	if v.Hostname, err = readNames(ctx, r); err != nil {
		return contract.StateView{}, err
	}
	if v.Accounts, v.Groups, err = readAccounts(ctx, r); err != nil {
		return contract.StateView{}, err
	}
	overrides, err := readLaunchOverrides(ctx, r)
	if err != nil {
		return contract.StateView{}, err
	}
	if v.Services, err = readLaunchJobs(r, overrides); err != nil {
		return contract.StateView{}, err
	}
	v.SSH.Enabled = overrides[remoteLoginLabel]
	if v.Firewall, err = readAppFirewall(ctx, r); err != nil {
		return contract.StateView{}, err
	}
	receipts, err := readPackageReceipts(ctx, r)
	if err != nil {
		return contract.StateView{}, err
	}
	brew, err := readHomebrew(r)
	if err != nil {
		return contract.StateView{}, err
	}
	v.Packages = append(receipts, brew...)
	files := hostStateFiles()
	for _, a := range v.Accounts {
		if a.UID >= firstPersonUID && a.UID < unsignedID/2 && a.Home != "" {
			files = append(files, filepath.Join(a.Home, ".ssh", "authorized_keys"))
		}
	}
	if v.Files, err = r.Files(ctx, files, hostStateFolders()); err != nil {
		return contract.StateView{}, fmt.Errorf("read system files: %w", err)
	}
	return v, nil
}

func readNames(ctx context.Context, r platform.HostReader) (contract.HostnameView, error) {
	// This call refuses a replaced scutil. The provider below does not check.
	if _, err := r.RunTool(ctx, defaultScutilBin, scutilGetFlag, scutilKeyComputer); err != nil {
		return contract.HostnameView{}, fmt.Errorf("read the computer name: %w", err)
	}
	names := &HostnameProvider{Runner: r.CommandRunner()}
	var v contract.HostnameView
	for _, item := range []struct {
		key  contract.StateKey
		into *string
	}{
		{platform.HostnameKeyStatic, &v.Static},
		{platform.HostnameKeyPretty, &v.Pretty},
		{platform.HostnameKeyLocal, &v.LocalName},
	} {
		state, err := names.Read(ctx, item.key)
		if err != nil && !errors.Is(err, platform.ErrStateNotSet) {
			return contract.HostnameView{}, err
		}
		*item.into = state.Value
	}
	return v, nil
}

// dsclColumn returns one attribute of every local record below path. dscl
// prints the record name first; the value can hold spaces.
func dsclColumn(ctx context.Context, r platform.HostReader, path, attribute string) (map[string]string, error) {
	out, err := r.Tool(ctx, dsclTool, ".", "-list", path, attribute)
	if err != nil {
		return nil, fmt.Errorf("read %s of %s: %w", attribute, path, err)
	}
	values := map[string]string{}
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		values[name] = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), name))
	}
	return values, nil
}

func accountID(text string) (int, error) {
	id, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("account number %q: %w", text, err)
	}
	if id < 0 {
		id += unsignedID
	}
	return id, nil
}

func readAccounts(ctx context.Context, r platform.HostReader) ([]contract.AccountEntry, []contract.GroupEntry, error) {
	columns := map[string]map[string]string{}
	for _, c := range []struct{ path, attribute string }{
		{usersNode, uniqueID},
		{usersNode, primaryGroupID},
		{usersNode, homeFolder},
		{usersNode, userShell},
		{groupsNode, primaryGroupID},
		{groupsNode, "GroupMembership"},
	} {
		values, err := dsclColumn(ctx, r, c.path, c.attribute)
		if err != nil {
			return nil, nil, err
		}
		columns[c.path+" "+c.attribute] = values
	}
	if len(columns["/Users UniqueID"]) == 0 {
		return nil, nil, fmt.Errorf("%w: dscl lists no account", platform.ErrProviderCommandFailed)
	}

	memberOf := map[string][]string{}
	groups := make([]contract.GroupEntry, 0, len(columns["/Groups PrimaryGroupID"]))
	for name, text := range columns["/Groups PrimaryGroupID"] {
		gid, err := accountID(text)
		if err != nil {
			return nil, nil, fmt.Errorf("group %s: %w", name, err)
		}
		members := strings.Fields(columns["/Groups GroupMembership"][name])
		for _, m := range members {
			memberOf[m] = append(memberOf[m], name)
		}
		groups = append(groups, contract.GroupEntry{Name: name, GID: gid, Members: members})
	}
	accounts := make([]contract.AccountEntry, 0, len(columns["/Users UniqueID"]))
	for name, text := range columns["/Users UniqueID"] {
		uid, err := accountID(text)
		if err != nil {
			return nil, nil, fmt.Errorf("account %s: %w", name, err)
		}
		gid := 0
		if text := columns["/Users PrimaryGroupID"][name]; text != "" {
			if gid, err = accountID(text); err != nil {
				return nil, nil, fmt.Errorf("account %s: %w", name, err)
			}
		}
		home := columns["/Users NFSHomeDirectory"][name]
		if home != "" {
			home = filepath.Clean(home)
		}
		if !filepath.IsAbs(home) {
			home = ""
		}
		accounts = append(accounts, contract.AccountEntry{
			Name: name, UID: uid, GID: gid, Home: home,
			Shell: columns["/Users UserShell"][name], Groups: memberOf[name],
		})
	}
	return accounts, groups, nil
}

// readLaunchOverrides returns the jobs that somebody turned on or off, with
// true for on.
func readLaunchOverrides(ctx context.Context, r platform.HostReader) (map[string]bool, error) {
	out, err := r.Tool(ctx, launchctlTool, "print-disabled", "system")
	if err != nil {
		return nil, fmt.Errorf("read the launchd settings: %w", err)
	}
	on := map[string]bool{}
	for _, m := range launchOverride.FindAllStringSubmatch(out, -1) {
		on[m[1]] = m[2] == wordEnabled || m[2] == "false"
	}
	return on, nil
}

// readLaunchJobs lists the installed launchd jobs and every other job that
// somebody turned on or off. A job counts as on unless it was turned off.
// Running stays false, because launchd starts and stops jobs by itself.
func readLaunchJobs(r platform.HostReader, overrides map[string]bool) ([]contract.ServiceEntry, error) {
	jobs := map[string]contract.ServiceEntry{}
	for label, on := range overrides {
		jobs[label] = contract.ServiceEntry{Manager: contract.ServiceManagerLaunchd, Name: label, Enabled: on}
	}
	for _, dir := range []struct{ path, prefix string }{
		{launchDaemonsDir, ""},
		{launchAgentsDir, "LaunchAgents/"},
	} {
		names, err := r.Names(dir.path)
		if err != nil {
			return nil, fmt.Errorf("read launchd jobs: %w", err)
		}
		for _, file := range names {
			label, ok := strings.CutSuffix(file, plistSuffix)
			if !ok || label == "" || strings.ContainsAny(label, " \t\r\n") {
				continue
			}
			entry, ok, err := r.File(filepath.Join(dir.path, file))
			if err != nil {
				return nil, fmt.Errorf("read launchd job: %w", err)
			}
			if !ok {
				continue
			}
			on, set := overrides[label]
			jobs[dir.prefix+label] = contract.ServiceEntry{
				Manager: contract.ServiceManagerLaunchd, Name: dir.prefix + label,
				Enabled: on || !set, UnitDigest: entry.Digest,
			}
		}
	}
	out := make([]contract.ServiceEntry, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, job)
	}
	return out, nil
}

func readAppFirewall(ctx context.Context, r platform.HostReader) (contract.FirewallView, error) {
	v := contract.FirewallView{Provider: contract.ProviderAppFirewall}
	state, err := r.Tool(ctx, appFirewallTool, "--getglobalstate")
	if err != nil {
		return contract.FirewallView{}, fmt.Errorf("read the firewall: %w", err)
	}
	switch {
	case strings.Contains(state, "State = 0"):
	case strings.Contains(state, "State = "):
		v.Enabled = true
	default:
		return contract.FirewallView{}, fmt.Errorf("%w: the firewall state is not readable", platform.ErrProviderCommandFailed)
	}
	for _, flag := range []string{"--getstealthmode", "--getblockall"} {
		out, err := r.Tool(ctx, appFirewallTool, flag)
		if err != nil {
			return contract.FirewallView{}, fmt.Errorf("read the firewall: %w", err)
		}
		for line := range strings.Lines(out) {
			if line = strings.TrimSpace(line); line != "" {
				v.Rules = append(v.Rules, contract.FirewallRule{Spec: line})
			}
		}
	}
	return v, nil
}

// readPackageReceipts lists the installer packages. pkgutil prints one XML
// document for each of them.
func readPackageReceipts(ctx context.Context, r platform.HostReader) ([]contract.PackageEntry, error) {
	res, err := r.RunTool(ctx, pkgutilTool, "--regexp", "--pkg-info-plist", ".*")
	if err != nil {
		return nil, fmt.Errorf("read installer packages: %w", err)
	}
	if res.ExitCode != 0 {
		if strings.Contains(res.Stderr+res.Stdout, "No receipt") {
			return nil, nil
		}
		return nil, fmt.Errorf("read installer packages: %w: pkgutil ended with %d", platform.ErrProviderCommandFailed, res.ExitCode)
	}
	const header = "<?xml"
	var out []contract.PackageEntry
	for i, part := range strings.Split(res.Stdout, header) {
		if i == 0 || strings.TrimSpace(part) == "" {
			continue
		}
		dict, err := parsePlistXML([]byte(header + part))
		if err != nil {
			return nil, fmt.Errorf("read installer packages: %w", err)
		}
		id, _ := dict["pkgid"].(string)
		version, _ := dict["pkg-version"].(string)
		if id == "" || strings.ContainsAny(id, " \t\r\n") {
			continue
		}
		if version == "" {
			version = unknownVersion
		}
		out = append(out, contract.PackageEntry{
			Manager: contract.PackageManagerPkg, Name: id, Version: version, Mark: contract.PackageMarkManual,
		})
	}
	return out, nil
}

const unknownVersion = "unknown"

// readHomebrew reads the folders of Homebrew, because brew refuses to run as
// root. A formula is an automatic one only when its receipt says so.
func readHomebrew(r platform.HostReader) ([]contract.PackageEntry, error) {
	var out []contract.PackageEntry
	seen := map[string]bool{}
	for _, prefix := range brewPrefixes() {
		for _, kind := range []struct{ dir, prefix string }{{brewCellar, ""}, {brewCaskroom, caskEntryMark}} {
			dir := filepath.Join(prefix, kind.dir)
			names, err := r.Names(dir)
			if err != nil {
				return nil, fmt.Errorf("read Homebrew: %w", err)
			}
			for _, name := range names {
				if strings.HasPrefix(name, ".") || strings.ContainsAny(name, " \t\r\n") {
					continue
				}
				entry, ok, err := brewPackage(r, filepath.Join(dir, name))
				if err != nil {
					return nil, fmt.Errorf("read Homebrew: %w", err)
				}
				if !ok {
					continue
				}
				entry.Name = kind.prefix + name
				if seen[entry.Name] {
					entry.Name = filepath.Join(dir, name)
				}
				seen[entry.Name] = true
				out = append(out, entry)
			}
		}
	}
	return out, nil
}

func brewPackage(r platform.HostReader, dir string) (contract.PackageEntry, bool, error) {
	names, err := r.Names(dir)
	if err != nil {
		return contract.PackageEntry{}, false, fmt.Errorf("list the versions: %w", err)
	}
	versions := slices.DeleteFunc(names, func(n string) bool {
		return strings.HasPrefix(n, ".") || strings.ContainsAny(n, "\r\n")
	})
	if len(versions) == 0 {
		return contract.PackageEntry{}, false, nil
	}
	mark := contract.PackageMarkAuto
	for _, version := range versions {
		text, err := r.Text(filepath.Join(dir, version, "INSTALL_RECEIPT.json"))
		if err != nil {
			return contract.PackageEntry{}, false, fmt.Errorf("read the receipt: %w", err)
		}
		var receipt struct {
			OnRequest *bool `json:"installed_on_request"`
		}
		if json.Unmarshal([]byte(text), &receipt) != nil || receipt.OnRequest == nil || *receipt.OnRequest {
			mark = contract.PackageMarkManual
		}
	}
	return contract.PackageEntry{
		Manager: contract.PackageManagerBrew, Version: strings.Join(versions, " "), Mark: mark,
	}, true, nil
}
