package linux

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	dpkgTool      = "/usr/bin/dpkg"
	dpkgQueryTool = "/usr/bin/dpkg-query"
	aptMarkTool   = "/usr/bin/apt-mark"
	systemctlTool = "/usr/bin/systemctl"
	ufwTool       = "/usr/sbin/ufw"

	etcGroupPath = "/etc/group"

	// firstPersonUID is the first user ID that Ubuntu gives to a person;
	// nobodyUID is the account without rights.
	firstPersonUID = 1000
	nobodyUID      = 65534

	unitStateEnabled = "enabled"
	unitStateMasked  = "masked"
)

func hostStateFiles() []string {
	return []string{
		"/etc/hostname", "/etc/hosts", "/etc/machine-info", "/etc/sudoers", "/etc/ssh/sshd_config",
		etcFstabPath, "/etc/default/ufw", "/etc/apt/sources.list", "/etc/sysctl.conf",
		"/etc/avahi/avahi-daemon.conf", "/etc/subuid", "/etc/subgid", ZramGeneratorConfPath,
	}
}

func hostStateFolders() []string {
	return []string{
		"/etc/sudoers.d", "/etc/ssh/sshd_config.d", "/etc/apt/sources.list.d", "/etc/apt/apt.conf.d",
		"/etc/apt/preferences.d", "/etc/sysctl.d", "/etc/profile.d", "/etc/polkit-1/rules.d",
		etcSystemdSystem, "/etc/systemd/user", "/etc/systemd/oomd.conf.d", "/etc/systemd/logind.conf.d",
	}
}

// ReadHostState reads the state of this Ubuntu machine that the baseline
// records. It leaves out what changes by itself: running services, units that
// systemd generates and modification times.
func ReadHostState(ctx context.Context, r platform.HostReader) (contract.StateView, error) {
	var v contract.StateView
	var err error
	if v.Hostname, err = readNames(ctx, r); err != nil {
		return contract.StateView{}, err
	}
	if v.Accounts, v.Groups, err = readAccounts(r); err != nil {
		return contract.StateView{}, err
	}
	if v.Services, err = readUnits(ctx, r); err != nil {
		return contract.StateView{}, err
	}
	for _, s := range v.Services {
		switch s.Name {
		case "ssh.service", "ssh.socket", "sshd.service":
			v.SSH.Enabled = v.SSH.Enabled || s.Enabled
		}
	}
	if v.Firewall, err = readUFW(ctx, r); err != nil {
		return contract.StateView{}, err
	}
	if v.Packages, err = readPackages(ctx, r); err != nil {
		return contract.StateView{}, err
	}
	files := hostStateFiles()
	for _, a := range v.Accounts {
		if a.UID >= firstPersonUID && a.UID != nobodyUID && a.Home != "" {
			files = append(files, filepath.Join(a.Home, ".ssh", "authorized_keys"))
		}
	}
	if v.Files, err = r.Files(ctx, files, hostStateFolders()); err != nil {
		return contract.StateView{}, fmt.Errorf("read system files: %w", err)
	}
	return v, nil
}

func readNames(ctx context.Context, r platform.HostReader) (contract.HostnameView, error) {
	static, err := r.Tool(ctx, defaultHostnamectlBin, hostnamectlFlagStatic)
	if err != nil {
		return contract.HostnameView{}, fmt.Errorf("read the host name: %w", err)
	}
	pretty, err := r.Tool(ctx, defaultHostnamectlBin, hostnamectlFlagPretty)
	if err != nil {
		return contract.HostnameView{}, fmt.Errorf("read the host name: %w", err)
	}
	return contract.HostnameView{Static: strings.TrimSpace(static), Pretty: strings.TrimSpace(pretty)}, nil
}

// readAccounts reads the local accounts and groups from their files.
func readAccounts(r platform.HostReader) ([]contract.AccountEntry, []contract.GroupEntry, error) {
	groupText, err := r.Text(etcGroupPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read groups: %w", err)
	}
	memberOf := map[string][]string{}
	var groups []contract.GroupEntry
	for line := range strings.Lines(groupText) {
		f := strings.Split(strings.TrimSpace(line), ":")
		if len(f) != 4 || f[0] == "" {
			continue
		}
		gid, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, nil, fmt.Errorf("group %s: number %q: %w", f[0], f[2], err)
		}
		members := strings.FieldsFunc(f[3], func(c rune) bool { return c == ',' })
		for _, m := range members {
			memberOf[m] = append(memberOf[m], f[0])
		}
		groups = append(groups, contract.GroupEntry{Name: f[0], GID: gid, Members: members})
	}
	passwdText, err := r.Text(etcPasswdPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read accounts: %w", err)
	}
	var accounts []contract.AccountEntry
	for line := range strings.Lines(passwdText) {
		f := strings.Split(strings.TrimSpace(line), ":")
		if len(f) != 7 || f[0] == "" {
			continue
		}
		uid, uidErr := strconv.Atoi(f[2])
		gid, gidErr := strconv.Atoi(f[3])
		if uidErr != nil || gidErr != nil {
			return nil, nil, fmt.Errorf("account %s: the numbers %q and %q are not valid", f[0], f[2], f[3])
		}
		home := ""
		if filepath.IsAbs(f[5]) {
			home = filepath.Clean(f[5])
		}
		accounts = append(accounts, contract.AccountEntry{
			Name: f[0], UID: uid, GID: gid, Home: home, Shell: f[6], Groups: memberOf[f[0]],
		})
	}
	if len(accounts) == 0 {
		return nil, nil, fmt.Errorf("%w: %s lists no account", platform.ErrProviderCommandFailed, etcPasswdPath)
	}
	return accounts, groups, nil
}

// readUnits lists the installed systemd units. Running stays false, because
// systemd starts and stops them by itself.
func readUnits(ctx context.Context, r platform.HostReader) ([]contract.ServiceEntry, error) {
	out, err := r.Tool(ctx, systemctlTool, "list-unit-files", "--type=service,socket,timer", "--no-legend", "--no-pager", "--plain")
	if err != nil {
		return nil, fmt.Errorf("read services: %w", err)
	}
	var services []contract.ServiceEntry
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 2 || f[1] == "generated" || f[1] == "transient" {
			continue
		}
		services = append(services, contract.ServiceEntry{
			Manager: contract.ServiceManagerSystemd, Name: f[0],
			Enabled: strings.HasPrefix(f[1], unitStateEnabled), Masked: strings.HasPrefix(f[1], unitStateMasked),
		})
	}
	return services, nil
}

// readUFW reads the firewall. A machine without ufw has no provider.
func readUFW(ctx context.Context, r platform.HostReader) (contract.FirewallView, error) {
	if _, ok, err := r.File(ufwTool); err != nil || !ok {
		if err != nil {
			return contract.FirewallView{}, fmt.Errorf("read the firewall: %w", err)
		}
		return contract.FirewallView{}, nil
	}
	out, err := r.Tool(ctx, ufwTool, "status", "verbose")
	if err != nil {
		return contract.FirewallView{}, fmt.Errorf("read the firewall: %w", err)
	}
	v := contract.FirewallView{Provider: contract.ProviderUFW}
	known, inRules := false, false
	for line := range strings.Lines(out) {
		text := strings.Join(strings.Fields(line), " ")
		switch {
		case text == "":
		case strings.HasPrefix(text, "Status: "):
			known = true
			v.Enabled = text == "Status: active"
		case strings.HasPrefix(text, "Default: "):
			for _, item := range strings.Split(strings.TrimPrefix(text, "Default: "), ", ") {
				policy, direction, _ := strings.Cut(item, " ")
				switch direction {
				case "(incoming)":
					v.DefaultIncoming = policy
				case "(outgoing)":
					v.DefaultOutgoing = policy
				case "(routed)":
					v.DefaultForward = policy
				}
			}
		case strings.HasPrefix(text, "-- "):
			inRules = true
		case inRules:
			v.Rules = append(v.Rules, contract.FirewallRule{Spec: text})
		}
	}
	if !known {
		return contract.FirewallView{}, fmt.Errorf("%w: the firewall state is not readable", platform.ErrProviderCommandFailed)
	}
	return v, nil
}

// readPackages lists the installed packages.
func readPackages(ctx context.Context, r platform.HostReader) ([]contract.PackageEntry, error) {
	entries, err := dpkgList(ctx, r)
	if err != nil {
		return nil, err
	}
	autoText, err := r.Tool(ctx, aptMarkTool, "showauto")
	if err != nil {
		return nil, fmt.Errorf("read packages: %w", err)
	}
	auto := map[string]bool{}
	for _, name := range strings.Fields(autoText) {
		auto[name] = true
	}
	var packages []contract.PackageEntry
	for _, e := range entries {
		if e.status != dpkgInstalled {
			continue
		}
		mark := contract.PackageMarkManual
		if auto[e.name] {
			mark = contract.PackageMarkAuto
		}
		packages = append(packages, contract.PackageEntry{
			Manager: contract.PackageManagerAPT, Name: e.name, Version: e.version, Mark: mark,
		})
	}
	return packages, nil
}
