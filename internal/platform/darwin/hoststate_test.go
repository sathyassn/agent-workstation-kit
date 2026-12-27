package darwin_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

const pkgPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>install-time</key><integer>%d</integer><key>pkg-version</key><string>%s</string><key>pkgid</key><string>%s</string></dict></plist>
`

// macHome is the home folder of the one person of the made-up Mac. macNoHome is
// a folder beside it that belongs to no account.
const (
	macHome   = "/Users/admin"
	macNoHome = "/Users/lab"
)

// macAnswers is what the tools of a made-up Mac print, by command line.
func macAnswers() map[string]string {
	return map[string]string{
		"/usr/sbin/scutil --get ComputerName":  "Lab Mac\n",
		"/usr/sbin/scutil --get LocalHostName": "lab-mac\n",

		"/usr/bin/dscl . -list /Users UniqueID":          "nobody     -2\nroot       0\nadmin      501\n",
		"/usr/bin/dscl . -list /Users PrimaryGroupID":    "nobody     -2\nroot       0\nadmin      20\n",
		"/usr/bin/dscl . -list /Users NFSHomeDirectory":  "nobody     /var/empty\nroot       /var/root\nadmin      " + macHome + "\n",
		"/usr/bin/dscl . -list /Users UserShell":         "nobody     /usr/bin/false\nroot       /bin/sh\nadmin      /bin/zsh\n",
		"/usr/bin/dscl . -list /Groups PrimaryGroupID":   "admin      80\nstaff      20\nwheel      0\n",
		"/usr/bin/dscl . -list /Groups GroupMembership":  "admin      root admin\nstaff      root\nwheel      root\n",
		"/bin/launchctl print-disabled system":           "\n\tdisabled services = {\n\t\t\"com.openssh.sshd\" => enabled\n\t\t\"com.example.off\" => disabled\n\t\t\"com.example.old\" => true\n\t}\n",
		"/usr/sbin/pkgutil --regexp --pkg-info-plist .*": fmt.Sprintf(pkgPlist, 1, "1.2", "com.example.one") + fmt.Sprintf(pkgPlist, 2, "", "com.example.two"),

		"/usr/libexec/ApplicationFirewall/socketfilterfw --getglobalstate": "Firewall is enabled. (State = 1)\n",
		"/usr/libexec/ApplicationFirewall/socketfilterfw --getstealthmode": "Firewall stealth mode is off\n",
		"/usr/libexec/ApplicationFirewall/socketfilterfw --getblockall":    "Firewall has block all state set to disabled.\n",
	}
}

func madeUpMac(t *testing.T, answers map[string]string) platform.HostReader {
	t.Helper()
	root := t.TempDir()
	for path, text := range map[string]string{
		"/private/etc/hosts":                                    "localhost\n",
		"/private/etc/sudoers.d/admin":                          "rule\n",
		macHome + "/.ssh/authorized_keys":                       "key\n",
		"/Library/LaunchDaemons/com.example.off.plist":          "off\n",
		"/Library/LaunchDaemons/com.example.on.plist":           "on\n",
		"/Library/LaunchDaemons/notes.txt":                      "notes\n",
		"/Library/LaunchAgents/com.example.on.plist":            "agent\n",
		"/opt/homebrew/Cellar/asked/1.0/INSTALL_RECEIPT.json":   `{"installed_on_request":true}`,
		"/opt/homebrew/Cellar/needed/2.0/INSTALL_RECEIPT.json":  `{"installed_on_request":false}`,
		"/opt/homebrew/Cellar/needed/2.1/INSTALL_RECEIPT.json":  `{"installed_on_request":false}`,
		"/opt/homebrew/Cellar/unknown/3.0/INSTALL_RECEIPT.json": `not JSON`,
		"/opt/homebrew/Caskroom/app/4.0/app.txt":                "app\n",
		"/usr/local/Cellar/asked/0.9/INSTALL_RECEIPT.json":      `{"installed_on_request":true}`,
		"/private/etc/ssh/sshd_config.d/100-macos.conf":         "conf\n",
		"/private/var/root/.ssh/authorized_keys":                "the account root is not a person\n",
		macNoHome + "/.ssh/authorized_keys/not-a-key":           "folder\n",
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		writeFile(t, full, text)
	}
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		line := strings.Join(argv, " ")
		if line == "/usr/sbin/scutil --get HostName" {
			return platform.ExecResult{ExitCode: 1, Stderr: "HostName: not set\n"}, nil
		}
		out, ok := answers[line]
		if !ok {
			return platform.ExecResult{}, fmt.Errorf("unexpected command %q", line)
		}
		return platform.ExecResult{Stdout: out}, nil
	})
	return platform.HostReader{Root: root, Runner: runner, CheckTool: func(string) error { return nil }}
}

func byName[T any](items []T, name func(T) string) map[string]T {
	out := map[string]T{}
	for _, item := range items {
		out[name(item)] = item
	}
	return out
}

func TestReadHostStateOfAMac(t *testing.T) {
	t.Parallel()
	r := madeUpMac(t, macAnswers())
	v, err := darwin.ReadHostState(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if want := (contract.HostnameView{Pretty: "Lab Mac", LocalName: "lab-mac"}); v.Hostname != want {
		t.Errorf("names = %+v, want %+v", v.Hostname, want)
	}

	accounts := byName(v.Accounts, func(a contract.AccountEntry) string { return a.Name })
	if a := accounts["admin"]; a.UID != 501 || a.GID != 20 || a.Home != macHome || a.Shell != "/bin/zsh" || !slices.Equal(a.Groups, []string{"admin"}) {
		t.Errorf("admin = %+v", a)
	}
	if a := accounts["nobody"]; a.UID != 4294967294 || a.GID != 4294967294 {
		t.Errorf("nobody = %+v, want the number that the system uses", a)
	}
	groups := byName(v.Groups, func(g contract.GroupEntry) string { return g.Name })
	if g := groups["admin"]; g.GID != 80 || !slices.Equal(g.Members, []string{"root", "admin"}) {
		t.Errorf("group admin = %+v", g)
	}

	if !v.SSH.Enabled {
		t.Error("remote login is on, but the state says off")
	}
	services := byName(v.Services, func(s contract.ServiceEntry) string { return s.Name })
	for name, want := range map[string]struct{ enabled, file bool }{
		"com.openssh.sshd":            {true, false},
		"com.example.off":             {false, true},
		"com.example.old":             {false, false},
		"com.example.on":              {true, true},
		"LaunchAgents/com.example.on": {true, true},
	} {
		s, ok := services[name]
		if !ok || s.Enabled != want.enabled || (s.UnitDigest != "") != want.file || s.Running {
			t.Errorf("service %s = %+v (listed %t), want %+v", name, s, ok, want)
		}
	}
	if len(services) != 5 {
		t.Errorf("services = %v", v.Services)
	}

	wantFirewall := contract.FirewallView{
		Provider: contract.ProviderAppFirewall, Enabled: true,
		Rules: []contract.FirewallRule{{Spec: "Firewall stealth mode is off"}, {Spec: "Firewall has block all state set to disabled."}},
	}
	if !reflect.DeepEqual(v.Firewall, wantFirewall) {
		t.Errorf("firewall = %+v, want %+v", v.Firewall, wantFirewall)
	}

	packages := byName(v.Packages, func(p contract.PackageEntry) string { return string(p.Manager) + " " + p.Name })
	for name, want := range map[string]struct {
		version string
		mark    contract.PackageMark
	}{
		"pkg com.example.one":          {"1.2", contract.PackageMarkManual},
		"pkg com.example.two":          {"unknown", contract.PackageMarkManual},
		"brew asked":                   {"1.0", contract.PackageMarkManual},
		"brew needed":                  {"2.0 2.1", contract.PackageMarkAuto},
		"brew unknown":                 {"3.0", contract.PackageMarkManual},
		"brew cask/app":                {"4.0", contract.PackageMarkManual},
		"brew /usr/local/Cellar/asked": {"0.9", contract.PackageMarkManual},
	} {
		if p, ok := packages[name]; !ok || p.Version != want.version || p.Mark != want.mark || p.InstalledAt != nil {
			t.Errorf("package %s = %+v (listed %t), want %+v", name, p, ok, want)
		}
	}
	if len(packages) != 7 {
		t.Errorf("packages = %v", v.Packages)
	}

	var files []string
	for _, f := range v.Files {
		files = append(files, f.Path)
	}
	if want := []string{
		macHome + "/.ssh/authorized_keys", "/private/etc/hosts",
		"/private/etc/ssh/sshd_config.d/100-macos.conf", "/private/etc/sudoers.d/admin",
	}; !slices.Equal(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
}

// An administrator approves the digest of the state in one process, and another
// process compares it later.
// The answers are those of a new macOS 26.5.2 on 25 December 2026. com.apple.access_ssh
// has no members there and holds the group admin.
func TestWhoIsInAGroup(t *testing.T) {
	t.Parallel()
	answers := map[string]platform.ExecResult{
		"kit com.apple.access_ssh":   {Stdout: "yes kit is a member of com.apple.access_ssh\n"},
		"alice com.apple.access_ssh": {Stdout: "no alice is NOT a member of com.apple.access_ssh\n", ExitCode: 67},
		"kit admin":                  {Stdout: "yes kit is a member of admin\n"},
		// These two are made up: no clear answer.
		"alice admin": {ExitCode: 67},
		"bob admin":   {Stdout: "no bob is NOT a member of admin\n"},
	}
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) != 8 || strings.Join(argv[:4], " ") != "/usr/sbin/dseditgroup -o checkmember -m" || argv[5] != "-n" || argv[6] != "." {
			t.Errorf("the command is %q", argv)
		}
		return answers[argv[4]+" "+argv[7]], nil
	})
	found := darwin.NewAccounts(platform.HostReader{Runner: runner, CheckTool: func(string) error { return nil }})
	for _, tc := range []struct {
		user, group string
		in, known   bool
	}{
		{"kit", "com.apple.access_ssh", true, true},
		{"alice", "com.apple.access_ssh", false, true},
		{"kit", "admin", true, true},
		{"alice", "admin", false, false},
		{"bob", "admin", false, false},
	} {
		if in, known, err := found.InGroup(t.Context(), tc.group, tc.user); in != tc.in || known != tc.known || err != nil {
			t.Errorf("%s in %s = %t, %t, %v", tc.user, tc.group, in, known, err)
		}
	}
}

func TestReadHostStateOfAMacIsStable(t *testing.T) {
	t.Parallel()
	answers := macAnswers()
	r := madeUpMac(t, answers)
	var digests []contract.Digest
	for range 3 {
		v, err := darwin.ReadHostState(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := baseline.StateDigest(v)
		if err != nil {
			t.Fatalf("the baseline refuses the state: %v", err)
		}
		digests = append(digests, digest)
	}
	if digests[0] != digests[1] || digests[1] != digests[2] {
		t.Errorf("three reads of one state give %v", digests)
	}
	answers["/usr/sbin/scutil --get ComputerName"] = "Another Mac\n"
	v, err := darwin.ReadHostState(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if digest, err := baseline.StateDigest(v); err != nil || digest == digests[0] {
		t.Errorf("another name does not change the digest (%v)", err)
	}
}

func TestReadHostStateOfAMacRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(map[string]string){
		"no account": func(a map[string]string) { a["/usr/bin/dscl . -list /Users UniqueID"] = "" },
		"no number":  func(a map[string]string) { a["/usr/bin/dscl . -list /Users UniqueID"] = "admin x\n" },
		"no firewall": func(a map[string]string) {
			a["/usr/libexec/ApplicationFirewall/socketfilterfw --getglobalstate"] = "?\n"
		},
		"no launchd":       func(a map[string]string) { delete(a, "/bin/launchctl print-disabled system") },
		"broken packages":  func(a map[string]string) { a["/usr/sbin/pkgutil --regexp --pkg-info-plist .*"] = "<?xml broken" },
		"no computer name": func(a map[string]string) { delete(a, "/usr/sbin/scutil --get ComputerName") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			answers := macAnswers()
			change(answers)
			if v, err := darwin.ReadHostState(t.Context(), madeUpMac(t, answers)); err == nil {
				t.Fatalf("no error; accounts %v, firewall %+v", v.Accounts, v.Firewall)
			}
		})
	}
}

func TestReadHostStateOfAMacChecksItsTools(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{
		"/usr/sbin/scutil", "/usr/bin/dscl", "/bin/launchctl", "/usr/sbin/pkgutil",
		"/usr/libexec/ApplicationFirewall/socketfilterfw",
	} {
		r := madeUpMac(t, macAnswers())
		r.CheckTool = func(path string) error {
			if path == tool {
				return platform.ErrUntrustedBinary
			}
			return nil
		}
		if _, err := darwin.ReadHostState(t.Context(), r); !errors.Is(err, platform.ErrUntrustedBinary) {
			t.Errorf("%s was replaced: %v, want ErrUntrustedBinary", tool, err)
		}
	}
}
