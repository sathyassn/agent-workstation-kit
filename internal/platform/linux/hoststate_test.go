package linux_test

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

const (
	unitFilesCommand = "/usr/bin/systemctl list-unit-files --type=service,socket,timer --no-legend --no-pager --plain"
	packagesCommand  = "/usr/bin/dpkg-query -W -f=${db:Status-Status}\t${Package}\t${Architecture}\t${Version}\n"
	firewallCommand  = "/usr/sbin/ufw status verbose"
)

// ubuntuAnswers is what the tools of a made-up Ubuntu machine print, by
// command line.
func ubuntuAnswers() map[string]string {
	return map[string]string{
		"/usr/bin/hostnamectl --static": "lab-host\n",
		"/usr/bin/hostnamectl --pretty": "Lab Host\n",
		unitFilesCommand: "ssh.service enabled enabled\n" +
			"ssh.socket disabled enabled\n" +
			"cups.service masked enabled\n" +
			"getty@.service enabled enabled\n" +
			"example.service static -\n" +
			"snap.service generated -\n" +
			"run-one.service transient -\n" +
			"apt-daily.timer enabled enabled\n",
		firewallCommand: "Status: active\n" +
			"Logging: on (low)\n" +
			"Default: deny (incoming), allow (outgoing), disabled (routed)\n" +
			"New profiles: skip\n\n" +
			"To                         Action      From\n" +
			"--                         ------      ----\n" +
			"22/tcp                     ALLOW IN    Anywhere\n",
		"/usr/bin/dpkg --print-architecture": "amd64\n",
		"/usr/bin/apt-mark showauto":         "libone\nlibtwo:i386\n",
		packagesCommand: "installed\tcurl\tamd64\t8.5.0-1\n" +
			"installed\tlibone\tall\t1.0\n" +
			"installed\tlibtwo\ti386\t2.0\n" +
			"config-files\tremoved\tamd64\t3.0\n",
	}
}

// ubuntuHome is the home folder of the one person of the made-up machine.
// ubuntuNoPerson is the folder of an account that no person uses.
const (
	ubuntuHome     = "/home/admin"
	ubuntuNoPerson = "/home/lab"
)

func madeUpUbuntu(t *testing.T, answers map[string]string) platform.HostReader {
	t.Helper()
	root := t.TempDir()
	for path, text := range map[string]string{
		"/etc/passwd": "root:x:0:0:root:/root:/bin/bash\n" +
			"admin:x:1000:1000:Admin,,,:" + ubuntuHome + ":/bin/bash\n" +
			"daemon-user:x:990:990::" + ubuntuNoPerson + ":/usr/sbin/nologin\n" +
			"nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n",
		"/etc/group":                             "root:x:0:\nsudo:x:27:admin\nadm:x:4:syslog,admin\n",
		"/etc/hosts":                             "localhost\n",
		"/etc/sudoers.d/admin":                   "rule\n",
		"/etc/systemd/system/example.service":    "unit\n",
		ubuntuHome + "/.ssh/authorized_keys":     "key\n",
		ubuntuNoPerson + "/.ssh/authorized_keys": "not a person\n",
		"/usr/sbin/ufw":                          "program\n",
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		writeFile(t, full, text)
	}
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		line := strings.Join(argv, " ")
		out, ok := answers[line]
		if !ok {
			return platform.ExecResult{}, fmt.Errorf("unexpected command %q", line)
		}
		return platform.ExecResult{Stdout: out}, nil
	})
	return platform.HostReader{Root: root, Runner: runner, CheckTool: func(string) error { return nil }}
}

func TestReadHostStateOfUbuntu(t *testing.T) {
	t.Parallel()
	v, err := linux.ReadHostState(t.Context(), madeUpUbuntu(t, ubuntuAnswers()))
	if err != nil {
		t.Fatal(err)
	}
	if want := (contract.HostnameView{Static: "lab-host", Pretty: "Lab Host"}); v.Hostname != want {
		t.Errorf("names = %+v, want %+v", v.Hostname, want)
	}
	if len(v.Accounts) != 4 || len(v.Groups) != 3 {
		t.Fatalf("accounts = %+v, groups = %+v", v.Accounts, v.Groups)
	}
	if a := v.Accounts[1]; a.Name != "admin" || a.UID != 1000 || a.Home != ubuntuHome || a.Shell != "/bin/bash" || !slices.Equal(a.Groups, []string{"sudo", "adm"}) {
		t.Errorf("admin = %+v", a)
	}

	services := map[string]string{}
	for _, s := range v.Services {
		services[s.Name] = fmt.Sprintf("on=%t masked=%t running=%t", s.Enabled, s.Masked, s.Running)
	}
	if want := map[string]string{
		"ssh.service":     "on=true masked=false running=false",
		"ssh.socket":      "on=false masked=false running=false",
		"cups.service":    "on=false masked=true running=false",
		"getty@.service":  "on=true masked=false running=false",
		"example.service": "on=false masked=false running=false",
		"apt-daily.timer": "on=true masked=false running=false",
	}; !maps.Equal(services, want) {
		t.Errorf("services = %v, want %v", services, want)
	}
	if !v.SSH.Enabled {
		t.Error("remote login is on, but the state says off")
	}

	wantFirewall := contract.FirewallView{
		Provider: contract.ProviderUFW, Enabled: true,
		DefaultIncoming: "deny", DefaultOutgoing: "allow", DefaultForward: "disabled",
		Rules: []contract.FirewallRule{{Spec: "22/tcp ALLOW IN Anywhere"}},
	}
	if !reflect.DeepEqual(v.Firewall, wantFirewall) {
		t.Errorf("firewall = %+v, want %+v", v.Firewall, wantFirewall)
	}

	wantPackages := []contract.PackageEntry{
		{Manager: contract.PackageManagerAPT, Name: "curl", Version: "8.5.0-1", Mark: contract.PackageMarkManual},
		{Manager: contract.PackageManagerAPT, Name: "libone", Version: "1.0", Mark: contract.PackageMarkAuto},
		{Manager: contract.PackageManagerAPT, Name: "libtwo:i386", Version: "2.0", Mark: contract.PackageMarkAuto},
	}
	if !slices.Equal(v.Packages, wantPackages) {
		t.Errorf("packages = %+v, want %+v", v.Packages, wantPackages)
	}

	var files []string
	for _, f := range v.Files {
		files = append(files, f.Path)
	}
	if want := []string{
		"/etc/hosts", "/etc/sudoers.d/admin", "/etc/systemd/system/example.service", ubuntuHome + "/.ssh/authorized_keys",
	}; !slices.Equal(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
	if _, err := baseline.StateDigest(v); err != nil {
		t.Errorf("the baseline refuses the state: %v", err)
	}
}

func TestReadHostStateOfUbuntuWithoutFirewall(t *testing.T) {
	t.Parallel()
	answers := ubuntuAnswers()
	delete(answers, firewallCommand)
	r := madeUpUbuntu(t, answers)
	if err := os.Remove(filepath.Join(r.Root, "usr/sbin/ufw")); err != nil {
		t.Fatal(err)
	}
	v, err := linux.ReadHostState(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if v.Firewall.Provider != "" || v.Firewall.Enabled {
		t.Errorf("firewall = %+v, want none", v.Firewall)
	}
}

func TestReadHostStateOfUbuntuRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(map[string]string){
		"no firewall state": func(a map[string]string) { a[firewallCommand] = "?\n" },
		"no package":        func(a map[string]string) { a[packagesCommand] = "" },
		"no services":       func(a map[string]string) { delete(a, unitFilesCommand) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			answers := ubuntuAnswers()
			change(answers)
			if _, err := linux.ReadHostState(t.Context(), madeUpUbuntu(t, answers)); err == nil {
				t.Fatal("no error")
			}
		})
	}
	t.Run("no account", func(t *testing.T) {
		t.Parallel()
		r := madeUpUbuntu(t, ubuntuAnswers())
		if err := os.Remove(filepath.Join(r.Root, "etc/passwd")); err != nil {
			t.Fatal(err)
		}
		if _, err := linux.ReadHostState(t.Context(), r); !errors.Is(err, platform.ErrProviderCommandFailed) {
			t.Fatalf("err = %v, want ErrProviderCommandFailed", err)
		}
	})
}
