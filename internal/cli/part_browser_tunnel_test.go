package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

const (
	hookFile  = browsertunnel.HookFilename
	hostsFile = browsertunnel.HostsFilename
	zshenv    = browsertunnel.ShellFilename
	sshConfig = browsertunnel.SSHFilename

	osLinuxName = "linux"

	ownZshenv    = "export EDITOR=vi\n"
	ownSSHConfig = "Host other\n  HostName other.example.test\n\nHost *\n  ServerAliveInterval 30\n"

	workstationOptions = "[browser_tunnel]\nalias = \"lab\"\ntimeout_seconds = 300\n"
	clientOptions      = "[browser_tunnel]\nworkstations = [\"lab=agent@example.org\", \"desk=desk.example.test\"]\n"
	bothOptions        = "[browser_tunnel]\nalias = \"lab\"\nworkstations = [\"desk=desk.example.test\"]\n"

	// standInProgram says what the hook asks wskit for, and what it gives on standard
	// input.
	standInProgram = "#!/bin/sh\nprintf '<%s>' \"$@\"\nif [ \"$2\" = hook ]; then printf 'stdin:'; /bin/cat; fi\n"
)

var (
	applyTunnel  = []string{"browser-tunnel", "apply", "--apply"}
	revertTunnel = []string{"browser-tunnel", "revert"}
	tunnelFiles  = []string{hookFile, zshenv, hostsFile, sshConfig}
)

// newTunnelHome is an account with files of a person, on Ubuntu or on a Mac.
func newTunnelHome(t *testing.T, system, options string) *recoveryHome {
	t.Helper()
	h := newRecoveryHome(t)
	for _, dir := range []string{"bin", ".ssh"} {
		if err := os.Mkdir(h.path(dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.write(t, "bin/wskit", standInProgram)
	h.write(t, zshenv, ownZshenv)
	h.write(t, sshConfig, ownSSHConfig)
	h.write(t, optionsFile, options)
	if err := errors.Join(os.Chmod(h.path("bin/wskit"), 0o700), os.Chmod(h.path(zshenv), 0o644)); err != nil { //nolint:gosec // a program, and a file as people have it
		t.Fatal(err)
	}
	h.tunnel = &tunnelHost{os: system, program: h.path("bin/wskit"), runtimeDir: h.path("run-user")}
	return h
}

// tunnelState is what the part can change, with the rights of each file.
func (h *recoveryHome) tunnelState(t *testing.T) map[string]string {
	t.Helper()
	state := map[string]string{}
	for _, name := range tunnelFiles {
		state[name] = h.read(t, name)
		if info, err := os.Lstat(h.path(name)); err == nil {
			state[name] = info.Mode().String() + " " + state[name]
		}
	}
	return state
}

func sameState(t *testing.T, when string, got, want map[string]string) {
	t.Helper()
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("%s, %s = %q, want %q", when, name, got[name], want[name])
		}
	}
}

func blockText(b contract.ManagedBlock) string { return block.Text(b) }

func TestBrowserTunnelWholeCircle(t *testing.T) {
	for name, tc := range map[string]struct {
		system, options string
		changes         []string // in the order of the files
		notes           []string
	}{
		"a workstation": {osLinuxName, workstationOptions, []string{hookFile, zshenv}, []string{"a program that opens a page prints a command instead"}},
		"a Mac":         {osMacOS, clientOptions, []string{hostsFile, sshConfig}, []string{"SSH connects lab to agent@example.org.", "SSH connects desk to desk.example.test."}},
		"both on Linux": {osLinuxName, bothOptions, tunnelFiles, []string{"SSH connects desk to desk.example.test."}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTunnelHome(t, tc.system, tc.options)
			before := h.tunnelState(t)
			var planned, undone []string
			for _, file := range tc.changes {
				if file == hookFile || file == hostsFile {
					planned, undone = append(planned, "create "+h.path(file)), append(undone, "remove    "+h.path(file))
				} else {
					planned, undone = append(planned, "replace "+h.path(file)), append(undone, "put back  "+h.path(file))
				}
			}
			h.unchanged(t, func() {
				for _, verb := range []string{"plan", "apply"} {
					says(t, h.ok(t, h.withOptions("browser-tunnel", verb)...), append(slices.Clone(planned), tc.notes...)...)
				}
				says(t, h.ok(t, "browser-tunnel", "status"), "not in place", "no changes recorded")
				says(t, h.ok(t, revertTunnel...), "Nothing to undo")
				h.fails(t, contract.ExitFailed, nil, h.withOptions("browser-tunnel", "verify")...)
				// Without options nobody knows what to set up.
				h.fails(t, contract.ExitRefused, []string{"does not know yet what to set up here", "[browser_tunnel]", "--config"}, applyTunnel...)
			})
			says(t, h.ok(t, h.withOptions(applyTunnel...)...), "Applied browser-tunnel", "wskit browser-tunnel revert")
			after := h.tunnelState(t)
			for _, file := range tunnelFiles {
				if changed := after[file] != before[file]; changed != slices.Contains(tc.changes, file) {
					t.Errorf("%s changed: %t", file, changed)
				}
			}
			h.unchanged(t, func() {
				for _, args := range [][]string{{"browser-tunnel", "verify"}, h.withOptions("browser-tunnel", "verify")} {
					says(t, h.ok(t, args...), "browser-tunnel: verified")
				}
				says(t, h.ok(t, "browser-tunnel", "status"), "browser-tunnel: in place", "can take the changes back")
			})
			// A second apply finds nothing to change, with and without the options.
			for _, args := range [][]string{applyTunnel, h.withOptions(applyTunnel...)} {
				says(t, h.ok(t, args...), "no file changes needed")
				sameState(t, "after a second apply", h.tunnelState(t), after)
			}
			h.unchanged(t, func() {
				says(t, h.ok(t, revertTunnel...), append([]string{"Undo all changes of browser-tunnel"}, undone...)...)
				h.fails(t, contract.ExitPersonMustAct, []string{"--apply needs --approve-plan"}, append(slices.Clone(revertTunnel), "--apply")...)
			})
			h.ok(t, h.approved(t, revertTunnel)...)
			sameState(t, "after the undo", h.tunnelState(t), before)
			says(t, h.ok(t, "browser-tunnel", "status"), "not in place", "no changes recorded")
			// The circle works again, this time with the command for the whole account.
			h.ok(t, h.withOptions(applyTunnel...)...)
			sameState(t, "after the next apply", h.tunnelState(t), after)
			h.ok(t, h.approved(t, undoArgs)...)
			sameState(t, "after the undo of the account", h.tunnelState(t), before)
		})
	}
}

// What the part writes does its work with the real shell and the real ssh.
func TestBrowserTunnelFilesWork(t *testing.T) {
	h := newTunnelHome(t, osLinuxName, bothOptions)
	h.ok(t, h.withOptions(applyTunnel...)...)
	run := func(env []string, argv ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...) //nolint:gosec // the files under test
		cmd.Env = append([]string{"HOME=" + h.home, "PATH=/usr/bin:/bin"}, env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%q: %v\n%s", argv, err, out)
		}
		return string(out)
	}
	const address = `https://auth.example.test/a?b=$(id)&c='d'%s\n-n`
	want := "<tunnel><hook><--host><lab><--time-limit><600>stdin:" + address + "\n"
	if got := run(nil, h.path(hookFile), address); got != want {
		t.Errorf("the hook starts %q, want %q", got, want)
	}
	for _, args := range [][]string{nil, {address, address}} {
		cmd := exec.CommandContext(t.Context(), h.path(hookFile), args...) //nolint:gosec // the file under test
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState.ExitCode() != 2 || string(out) != "wskit-browser-hook: give one address\n" {
			t.Errorf("the hook with %d addresses: %v, %q", len(args), err, out)
		}
	}
	if got := run(nil, h.path(hookFile), "fetch", "HANDLE"); got != "<tunnel><fetch><--><HANDLE>" {
		t.Errorf("the fetch starts %q", got)
	}
	show := []string{"/bin/sh", "-c", `. "$HOME/.zshenv"; printf %s "${BROWSER:-none}"`}
	if got := run([]string{"SSH_CONNECTION=somewhere"}, show...); got != h.path(hookFile) {
		t.Errorf("BROWSER over SSH = %q", got)
	}
	if got := run(nil, show...); got != "none" {
		t.Errorf("BROWSER without SSH = %q", got)
	}
	// ssh looks for the file in the real home folder, so the test names it whole.
	h.write(t, "ssh-config", strings.Replace(h.read(t, sshConfig), "Include config.d", "Include "+h.path(".ssh/config.d"), 1))
	for alias, name := range map[string]string{"desk": "desk.example.test", "other": "other.example.test", "elsewhere": "elsewhere"} {
		out := run(nil, browsertunnel.SSHProgram, "-G", "-F", h.path("ssh-config"), alias)
		if !strings.Contains(out, "\nhostname "+name+"\n") || !strings.Contains(out, "\nserveraliveinterval 30\n") {
			t.Errorf("ssh connects %s to another place than %s:\n%.400s", alias, name, out)
		}
	}
}

// A last line without its end stays a line of its own, and the undo gives the file back
// byte for byte. When the person wrote more since, their line only got its end.
func TestBrowserTunnelKeepsAnOpenLastLine(t *testing.T) {
	const shell, ssh, later = "export EDITOR=vi", "Host other\n  HostName other.example.test", "# later\n"
	setUp := func(t *testing.T) (*recoveryHome, map[string]string) {
		t.Helper()
		h := newTunnelHome(t, osLinuxName, bothOptions)
		h.write(t, zshenv, shell)
		h.write(t, sshConfig, ssh)
		before := h.tunnelState(t)
		h.ok(t, h.withOptions(applyTunnel...)...)
		for file, want := range map[string]string{
			zshenv: shell + "\n" + blockText(browsertunnel.HookBlock()), sshConfig: ssh + "\n" + blockText(browsertunnel.IncludeBlock()),
		} {
			if got := h.read(t, file); got != want {
				t.Errorf("%s = %q, want %q", file, got, want)
			}
		}
		says(t, h.ok(t, "browser-tunnel", "verify"), "browser-tunnel: verified")
		says(t, h.ok(t, applyTunnel...), "no file changes needed")
		return h, before
	}
	t.Run("nothing written since", func(t *testing.T) {
		h, before := setUp(t)
		h.ok(t, h.approved(t, revertTunnel)...)
		sameState(t, "after the undo", h.tunnelState(t), before)
	})
	t.Run("more written since", func(t *testing.T) {
		h, _ := setUp(t)
		h.write(t, zshenv, h.read(t, zshenv)+later)
		h.write(t, sshConfig, h.read(t, sshConfig)+later)
		h.ok(t, h.approved(t, revertTunnel)...)
		for file, want := range map[string]string{zshenv: shell + "\n" + later, sshConfig: ssh + "\n" + later} {
			if got := h.read(t, file); got != want {
				t.Errorf("%s after the undo = %q, want %q", file, got, want)
			}
		}
	})
}

// SSH takes the first value that it finds, so an entry of the person with a pattern can
// lead a workstation elsewhere. The real ssh says so before anything is written.
func TestBrowserTunnelAsksSSHWhereItConnects(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		want   []string // empty when nothing is in the way
	}{
		"another address for all":          {"Host *\n  HostName mine.example.test\n", []string{"for lab, another entry of yours gives SSH the address \"mine.example.test\" and not example.org"}},
		"another address by a pattern":     {"Host lab*\n  HostName %h.example.net\n", []string{"the address \"lab.example.net\" and not example.org", "leave lab out of workstations"}},
		"another address by a match":       {"Match host lab\n  HostName mine.example.test\n", []string{"the address \"mine.example.test\""}},
		"another account":                  {"Host l?b\n  User ada\n", []string{"gives SSH the account \"ada\" and not agent"}},
		"another account for one of two":   {"Host desk*\n  User ada\n", nil}, // no account was asked for desk
		"settings that go with every host": {"Host *\n  User agent\n  Port 2222\n  ServerAliveInterval 30\n", nil},
		"a pattern without it":             {"Host * !lab !desk\n  HostName mine.example.test\n", nil},
		"settings that ssh cannot read":    {"Host *\n  NoSuchOption yes\n", []string{"ssh cannot say where it would connect for lab", "ssh -G lab"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTunnelHome(t, osMacOS, clientOptions)
			h.write(t, sshConfig, tc.config)
			if len(tc.want) == 0 {
				h.ok(t, h.withOptions(applyTunnel...)...)
				says(t, h.ok(t, "browser-tunnel", "verify"), "browser-tunnel: verified")
				return
			}
			h.unchanged(t, func() {
				says(t, h.ok(t, h.withOptions("browser-tunnel", "apply")...), tc.want...)
				h.fails(t, contract.ExitRefused, tc.want, h.withOptions(applyTunnel...)...)
			})
		})
	}
}

// Verify finds a later entry in front of the block. One behind it changes nothing.
func TestBrowserTunnelFindsALaterEntry(t *testing.T) {
	h := newTunnelHome(t, osMacOS, clientOptions)
	h.ok(t, h.withOptions(applyTunnel...)...)
	wrote := h.read(t, sshConfig)
	h.write(t, sshConfig, wrote+"Host *\n  HostName mine.example.test\n")
	says(t, h.ok(t, "browser-tunnel", "verify"), "browser-tunnel: verified")
	h.write(t, sshConfig, "Host lab*\n  HostName mine.example.test\n"+wrote)
	says(t, h.fails(t, contract.ExitFailed, nil, "browser-tunnel", "verify").stdout, "the address \"mine.example.test\" and not example.org")
}

// A person who reads the whole folder reads the file of the kit first, with the old
// address until the next apply.
func TestBrowserTunnelTakesANewAddressWithAnIncludeOfTheFolder(t *testing.T) {
	h := newTunnelHome(t, osMacOS, clientOptions)
	h.write(t, sshConfig, "Include "+h.path(".ssh/config.d")+"/*\n")
	h.ok(t, h.withOptions(applyTunnel...)...)
	h.write(t, optionsFile, "[browser_tunnel]\nworkstations = [\"lab=ada@example.net\"]\n")
	h.ok(t, h.withOptions(applyTunnel...)...)
	says(t, h.ok(t, "browser-tunnel", "verify"), "browser-tunnel: verified")
}

// An account without any of the files has none again after the undo.
func TestBrowserTunnelInANewAccount(t *testing.T) {
	h := newTunnelHome(t, osLinuxName, bothOptions)
	if err := errors.Join(os.Remove(h.path(zshenv)), os.RemoveAll(h.path(".ssh"))); err != nil {
		t.Fatal(err)
	}
	h.ok(t, h.withOptions(applyTunnel...)...)
	if h.read(t, zshenv) != blockText(browsertunnel.HookBlock()) || h.read(t, sshConfig) != blockText(browsertunnel.IncludeBlock()) {
		t.Errorf("%q and %q", h.read(t, zshenv), h.read(t, sshConfig))
	}
	for name, want := range map[string]fs.FileMode{".ssh": 0o700, ".ssh/config.d": 0o700, sshConfig: 0o600, hostsFile: 0o600, hookFile: 0o700} {
		if info, err := os.Stat(h.path(name)); err != nil || info.Mode().Perm() != want {
			t.Errorf("rights of %s: %v, %v, want %04o", name, info, err, want)
		}
	}
	h.ok(t, h.approved(t, revertTunnel)...)
	for _, name := range tunnelFiles {
		if got := h.read(t, name); got != "(absent)" {
			t.Errorf("%s after the undo = %q", name, got)
		}
	}
	// The preview says that the folders stay.
	if entries, err := os.ReadDir(h.path(".ssh/config.d")); err != nil || len(entries) != 0 {
		t.Errorf("the folder of the entries after the undo: %v, %v", entries, err)
	}
	says(t, h.ok(t, h.withOptions("browser-tunnel", "plan")...), "An undo does not take back: folders that this part made")
}

// Other options change the files, also when one half goes, and the undo goes back
// before all of them.
func TestBrowserTunnelTakesOtherOptions(t *testing.T) {
	h := newTunnelHome(t, osLinuxName, bothOptions)
	before := h.tunnelState(t)
	h.ok(t, h.withOptions(applyTunnel...)...)
	h.write(t, optionsFile, "[browser_tunnel]\nworkstations = [\"desk=ada@example.net\"]\n")
	says(t, h.ok(t, h.withOptions("browser-tunnel", "plan")...), "remove "+h.path(hookFile), "replace "+h.path(zshenv), "replace "+h.path(hostsFile))
	h.ok(t, h.withOptions(applyTunnel...)...)
	now := h.tunnelState(t)
	if now[hookFile] != "(absent)" || now[zshenv] != before[zshenv] || !strings.Contains(now[hostsFile], "    User ada\n") {
		t.Errorf("after the other options: %q", now)
	}
	says(t, h.ok(t, "browser-tunnel", "verify"), "browser-tunnel: verified")
	says(t, h.ok(t, applyTunnel...), "no file changes needed")
	// An empty list takes the rest away. Nothing is left that a verify could confirm.
	h.write(t, optionsFile, "[browser_tunnel]\nworkstations = []\n")
	h.ok(t, h.withOptions(applyTunnel...)...)
	sameState(t, "without both halves", h.tunnelState(t), before)
	// What a person puts there afterwards is theirs, although the journal knows the path.
	h.write(t, optionsFile, bothOptions)
	for file, text := range map[string]string{hookFile: "#!/bin/sh\n", hostsFile: "Host mine\n"} {
		h.write(t, file, text)
		h.unchanged(t, func() {
			h.fails(t, contract.ExitRefused, []string{h.path(file) + " exists and wskit did not write it"}, h.withOptions(applyTunnel...)...)
		})
		if err := os.Remove(h.path(file)); err != nil {
			t.Fatal(err)
		}
	}
	h.write(t, zshenv, ownZshenv+blockText(browsertunnel.HookBlock()))
	h.unchanged(t, func() {
		h.fails(t, contract.ExitRefused, []string{h.path(zshenv) + " holds a block"}, h.withOptions(applyTunnel...)...)
	})
	h.write(t, zshenv, ownZshenv)
	if err := os.Chmod(h.path(zshenv), 0o644); err != nil { //nolint:gosec // as it was
		t.Fatal(err)
	}
	h.write(t, optionsFile, workstationOptions)
	h.ok(t, h.withOptions(applyTunnel...)...)
	h.ok(t, h.approved(t, revertTunnel)...)
	sameState(t, "after the undo", h.tunnelState(t), before)
}

// The lines of a person around the blocks stay through a second apply and an undo.
func TestBrowserTunnelKeepsAPersonsLines(t *testing.T) {
	h := newTunnelHome(t, osLinuxName, bothOptions)
	h.ok(t, h.withOptions(applyTunnel...)...)
	const laterShell, laterSSH = "export PAGER=less\n", "Host third\n  HostName third.example.test\n"
	h.write(t, zshenv, h.read(t, zshenv)+laterShell)
	h.write(t, sshConfig, "# mine\n"+h.read(t, sshConfig)+laterSSH)
	h.unchanged(t, func() { says(t, h.ok(t, "browser-tunnel", "verify"), "browser-tunnel: verified") })
	says(t, h.ok(t, applyTunnel...), "no file changes needed")
	h.unchanged(t, func() {
		says(t, h.ok(t, revertTunnel...), "take out  "+h.path(zshenv), "take out  "+h.path(sshConfig), "remove    "+h.path(hookFile), "remove    "+h.path(hostsFile))
	})
	h.ok(t, h.approved(t, revertTunnel)...)
	for name, want := range map[string]string{
		zshenv: ownZshenv + laterShell, sshConfig: "# mine\n" + ownSSHConfig + laterSSH, hookFile: "(absent)", hostsFile: "(absent)",
	} {
		if got := h.read(t, name); got != want {
			t.Errorf("%s after the undo = %q, want %q", name, got, want)
		}
	}
}

// An edit of what the part wrote is neither written over nor removed, and every
// command names the file.
func TestBrowserTunnelRefusesItsEditedFiles(t *testing.T) {
	for file, edit := range map[string]func(string) string{
		hookFile:  func(s string) string { return strings.Replace(s, "'lab'", "'evil'", 1) },
		hostsFile: func(s string) string { return strings.Replace(s, "desk.example.test", "evil.example.test", 1) },
		zshenv:    func(s string) string { return strings.Replace(s, "$HOME/.local", "/elsewhere", 1) },
		sshConfig: func(s string) string { return strings.Replace(s, "Match all", "Host desk", 1) },
	} {
		refused := func(t *testing.T, h *recoveryHome) {
			t.Helper()
			h.unchanged(t, func() {
				for _, args := range [][]string{applyTunnel, h.withOptions(applyTunnel...)} {
					h.fails(t, contract.ExitDriftFound, []string{"browser-tunnel was not applied, and wskit changed nothing", h.path(file)}, args...)
				}
				if h.read(t, file) == "(absent)" && (file == hookFile || file == hostsFile) {
					says(t, h.ok(t, revertTunnel...), "no change "+h.path(file)+" (already as before)")
				} else {
					h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(file)}, revertTunnel...)
				}
				says(t, h.fails(t, contract.ExitFailed, nil, "browser-tunnel", "verify").stdout, h.path(file))
				says(t, h.ok(t, "browser-tunnel", "status"), "browser-tunnel: not in place", h.path(file))
				wantHealth(t, h.asked(t, contract.UnitBrowserTunnel), health.Changed, h.path(file))
			})
		}
		t.Run(file+" edited", func(t *testing.T) {
			h := newTunnelHome(t, osLinuxName, bothOptions)
			before := h.tunnelState(t)
			h.ok(t, h.withOptions(applyTunnel...)...)
			wrote := h.read(t, file)
			if edit(wrote) == wrote {
				t.Fatalf("the edit changes nothing in %q", wrote)
			}
			h.write(t, file, edit(wrote))
			refused(t, h)
			h.write(t, file, wrote)
			h.ok(t, h.approved(t, revertTunnel)...)
			sameState(t, "after the undo", h.tunnelState(t), before)
		})
		t.Run(file+" removed", func(t *testing.T) {
			h := newTunnelHome(t, osLinuxName, bothOptions)
			h.ok(t, h.withOptions(applyTunnel...)...)
			if err := os.Remove(h.path(file)); err != nil {
				t.Fatal(err)
			}
			refused(t, h)
		})
	}
}

// What is in the way is named, and nothing is changed.
func TestBrowserTunnelIsBlocked(t *testing.T) {
	hookBlock, include := blockText(browsertunnel.HookBlock()), blockText(browsertunnel.IncludeBlock())
	for name, tc := range map[string]struct {
		system, options string
		file, text      string
		want            []string
	}{
		"a hook of somebody else":    {osLinuxName, workstationOptions, hookFile, "#!/bin/sh\n", []string{hookFile + " exists and wskit did not write it"}},
		"entries of somebody else":   {osMacOS, clientOptions, hostsFile, "Host lab\n", []string{hostsFile + " exists and wskit did not write it"}},
		"the same block in zshenv":   {osLinuxName, workstationOptions, zshenv, hookBlock, []string{zshenv + " holds a block", "wskit did not write it"}},
		"another block in zshenv":    {osLinuxName, workstationOptions, zshenv, strings.Replace(hookBlock, "BROWSER", "TOKEN", 1), []string{zshenv + " holds a block", "wskit did not write it"}},
		"the same block for ssh":     {osMacOS, clientOptions, sshConfig, include, []string{sshConfig + " holds a block", "wskit did not write it"}},
		"half a block":               {osMacOS, clientOptions, sshConfig, strings.SplitAfter(include, "\n")[0], []string{sshConfig, "markers"}},
		"an entry of the person":     {osMacOS, clientOptions, sshConfig, "Host x lab\n  HostName mine.example.test\n", []string{"has an entry of yours for lab in line 1", "Leave lab out of workstations"}},
		"an entry with =":            {osMacOS, clientOptions, sshConfig, "\nhost=\"desk\"\n", []string{"has an entry of yours for desk in line 2"}},
		"no option":                  {osLinuxName, "", "", "", []string{"does not know yet what to set up here"}},
		"an unknown option":          {osLinuxName, "[browser_tunnel]\nhost = \"lab\"\n", "", "", []string{"unknown TOML keys"}},
		"a damaged file":             {osLinuxName, "[browser_tunnel\nalias", "", "", []string{"decode TOML"}},
		"a name for a shell":         {osLinuxName, "[browser_tunnel]\nalias = \"lab; id\"\n", "", "", []string{"browser_tunnel.alias"}},
		"a time limit without a job": {osMacOS, "[browser_tunnel]\ntimeout_seconds = 60\n", "", "", []string{"goes with browser_tunnel.alias", "--time-limit"}},
		"a time limit too long":      {osLinuxName, "[browser_tunnel]\nalias = \"lab\"\ntimeout_seconds = 3601\n", "", "", []string{"from 30 to 3600"}},
		"a number as an address":     {osMacOS, "[browser_tunnel]\nworkstations = [\"lab=2130706433\"]\n", "", "", []string{"must be a DNS name"}},
		"an option in an address":    {osMacOS, "[browser_tunnel]\nworkstations = [\"lab=-oProxyCommand=id\"]\n", "", "", []string{"must be a DNS name"}},
		"a workstation twice":        {osMacOS, "[browser_tunnel]\nworkstations = [\"lab=a.test\", \"lab=b.test\"]\n", "", "", []string{"lab is there twice"}},
		"a hook on a Mac":            {osMacOS, workstationOptions, "", "", []string{"only for a workstation with Ubuntu"}},
		"agents with their own account": {
			osLinuxName, "topology = \"separate\"\n" + workstationOptions, "", "", []string{"the agents have an account of their own"},
		},
		"a machine for agents": {osLinuxName, "purpose = \"agent-host\"\n" + workstationOptions, "", "", []string{"the agents have an account of their own"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTunnelHome(t, tc.system, tc.options)
			if tc.file != "" {
				if err := os.MkdirAll(filepath.Dir(h.path(tc.file)), 0o700); err != nil {
					t.Fatal(err)
				}
				h.write(t, tc.file, tc.text)
			}
			h.unchanged(t, func() {
				message := h.fails(t, contract.ExitRefused, tc.want, h.withOptions(applyTunnel...)...).stderr
				if strings.Contains(message, "TOKEN") {
					t.Errorf("the message shows what is in the file:\n%s", message)
				}
			})
		})
	}
	t.Run("no options file", func(t *testing.T) {
		h := newTunnelHome(t, osLinuxName, workstationOptions)
		h.unchanged(t, func() {
			h.fails(t, contract.ExitFailed, []string{"missing.toml"}, append(slices.Clone(applyTunnel), "--config", h.path("missing.toml"))...)
		})
	})
	for _, file := range []string{zshenv, sshConfig} {
		t.Run("a link at "+file, func(t *testing.T) {
			h := newTunnelHome(t, osLinuxName, bothOptions)
			if err := errors.Join(os.Rename(h.path(file), h.path("dotfiles")), os.Symlink(h.path("dotfiles"), h.path(file))); err != nil {
				t.Fatal(err)
			}
			h.unchanged(t, func() {
				h.fails(t, contract.ExitRefused, []string{h.path(file) + " is a link"}, h.withOptions(applyTunnel...)...)
			})
		})
	}
	t.Run("as root", func(t *testing.T) {
		h := newTunnelHome(t, osLinuxName, workstationOptions)
		opts := h.options(h.table.Spawn())
		opts.geteuid = func() int { return 0 }
		h.unchanged(t, func() {
			if r := runCLIWithOpts(opts, h.withOptions(applyTunnel...)...); ExitCodeFor(r.err) != contract.ExitRefused || !strings.Contains(r.stderr, "not as root") {
				t.Errorf("%v\n%s", r.err, r.stderr)
			}
		})
	})
}

// A part without options has nothing to do, so setup goes on.
func TestBrowserTunnelWithoutOptionsIsSkipped(t *testing.T) {
	h := newTunnelHome(t, osLinuxName, "")
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "browser-tunnel", "explain", "--json")))
	out := []byte(h.ok(t, h.withOptions("browser-tunnel", "plan", "--json")...))
	validateJSON(t, compileSchema(t, "plan"), out)
	var plan contract.Plan
	if err := json.Unmarshal(out, &plan); err != nil || plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped || len(plan.Changes) != 0 {
		t.Errorf("%v\n%s", err, out)
	}
	run := func(want string) {
		t.Helper()
		self := h.table.Spawn()
		defer h.table.Kill(self)
		opts := h.options(self)
		opts.setup = &setupHooks{account: "lab"}
		if r := runCLIWithOpts(opts, "setup", "--unit", "shell,browser-tunnel", "--config", h.path(optionsFile)); r.err != nil || !strings.Contains(r.stdout, want) {
			t.Errorf("setup: %v, want %q\n%s%s", r.err, want, r.stdout, r.stderr)
		}
	}
	run("browser-tunnel: not available")
	h.write(t, optionsFile, workstationOptions)
	run("browser-tunnel: not applied")
}

func TestBrowserTunnelJSON(t *testing.T) {
	h := newTunnelHome(t, osMacOS, clientOptions)
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, h.withOptions("browser-tunnel", "plan", "--json")...)))
	h.ok(t, h.withOptions(applyTunnel...)...)
	validateJSON(t, compileSchema(t, "status"), []byte(h.ok(t, "browser-tunnel", "status", "--json")))
	wantHealth(t, h.asked(t, contract.UnitBrowserTunnel), health.InPlace)
}

// The hook starts wskit by its path. Verify says when it is gone, and an undo works
// all the same.
func TestBrowserTunnelNamesAMissingProgram(t *testing.T) {
	h := newTunnelHome(t, osLinuxName, workstationOptions)
	before := h.tunnelState(t)
	h.ok(t, h.withOptions(applyTunnel...)...)
	if err := os.Remove(h.path("bin/wskit")); err != nil {
		t.Fatal(err)
	}
	says(t, h.fails(t, contract.ExitFailed, nil, "browser-tunnel", "verify").stdout, h.path("bin/wskit"), "is not there or cannot run")
	// Another copy of wskit asks, such as the one of the administrator. That alone is
	// no difference.
	h.write(t, "bin/wskit", standInProgram)
	if err := os.Chmod(h.path("bin/wskit"), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	h.tunnel.program = "/opt/agent-workstation-kit/bin/wskit"
	says(t, h.ok(t, "browser-tunnel", "verify"), "browser-tunnel: verified")
	h.ok(t, h.approved(t, revertTunnel)...)
	sameState(t, "after the undo", h.tunnelState(t), before)
}

var errTunnelCut = errors.New("cut off")

// cutUnit dies after a number of changes, as when the power goes.
type cutUnit struct {
	*browsertunnel.Unit
	after int
}

func (u cutUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	return u.Unit.Apply(ctx, &cutTx{Tx: tx, left: u.after}, p) //nolint:wrapcheck // a stand-in
}

type cutTx struct {
	contract.Tx
	left int
}

func (t *cutTx) done(err error) error {
	if t.left--; err == nil && t.left == 0 {
		panic(errTunnelCut)
	}
	return err
}

func (t *cutTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	return t.done(t.Tx.WriteFile(ctx, path, data, perm, owner))
}

func (t *cutTx) EnsureBlock(ctx context.Context, path string, b contract.ManagedBlock) error {
	return t.done(t.Tx.EnsureBlock(ctx, path, b))
}

func (t *cutTx) RemoveBlock(ctx context.Context, path string, id contract.BlockID) error {
	return t.done(t.Tx.RemoveBlock(ctx, path, id))
}

func (t *cutTx) Remove(ctx context.Context, path string) error { return t.done(t.Tx.Remove(ctx, path)) }

// cutTunnel runs the apply and dies after the given number of changes.
func (h *recoveryHome) cutTunnel(t *testing.T, after int) {
	t.Helper()
	self := h.table.Spawn()
	defer h.table.Kill(self)
	part := browserTunnelPart().part
	open := part.open
	part.open = func(opts Options, home string) (contract.Unit, error) {
		u, err := open(opts, home)
		if err != nil {
			return nil, err
		}
		unit, ok := u.(*browsertunnel.Unit)
		if !ok {
			t.Fatalf("the part opens %T", u)
		}
		return cutUnit{unit, after}, nil
	}
	cmd := &cobra.Command{Use: "apply"}
	cmd.SetContext(t.Context())
	r, err := newPartRun(h.options(self), &sharedFlags{apply: true, config: h.path(optionsFile)}, part, contract.VerbApply)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != errTunnelCut { //nolint:errorlint // the exact value this test panics with
			t.Fatalf("the apply ended with %v and not after change %d", r, after)
		}
	}()
	err = runPartApply(cmd, r)
	t.Fatalf("the apply came to its end: %v", err)
}

// After a cut at any change nothing is written, every command names the open run, and
// the way back leads to the state before.
func TestBrowserTunnelCutAfterEachChange(t *testing.T) {
	for title, tc := range map[string]struct {
		first, options string
		changes        int
	}{
		"while it is set up":     {"", bothOptions, 4},
		"while a half goes away": {bothOptions, "[browser_tunnel]\nalias = \"lab\"\n", 2},
	} {
		for after := 1; after <= tc.changes; after++ {
			// The hook refuses a home folder with a comma or a blank, so the name has none.
			t.Run(title+" after change "+strconv.Itoa(after), func(t *testing.T) {
				h := newTunnelHome(t, osLinuxName, tc.first)
				start := h.tunnelState(t)
				if tc.first != "" {
					h.ok(t, h.withOptions(applyTunnel...)...)
				}
				before := h.tunnelState(t)
				h.write(t, optionsFile, tc.options)
				h.cutTunnel(t, after)
				changed := 0
				for name, state := range h.tunnelState(t) {
					if state != before[name] {
						changed++
					}
				}
				if changed != after {
					t.Fatalf("%d files differ after the cut, want %d", changed, after)
				}
				h.unchanged(t, func() {
					for _, args := range [][]string{applyTunnel, h.withOptions(applyTunnel...), revertTunnel} {
						h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume"}, args...)
					}
					h.fails(t, contract.ExitRefused, []string{"of browser-tunnel was interrupted"}, putBackArgs...)
					wantHealth(t, h.asked(t, contract.UnitBrowserTunnel), health.Unknown, "interrupted run")
				})
				h.putBackTunnel(t)
				sameState(t, "after the way back", h.tunnelState(t), before)
				h.ok(t, h.withOptions(applyTunnel...)...)
				says(t, h.ok(t, "browser-tunnel", "verify"), "browser-tunnel: verified")
				h.ok(t, h.approved(t, revertTunnel)...)
				sameState(t, "after the undo", h.tunnelState(t), start)
			})
		}
	}
}

// putBackTunnel returns the files of the interrupted run from its saved copies.
func (h *recoveryHome) putBackTunnel(t *testing.T) {
	t.Helper()
	self := h.table.Spawn()
	defer h.table.Kill(self)
	opts := h.options(self)
	journals, err := recoverySelection{opts: opts, part: contract.UnitBrowserTunnel}.journals()
	if err != nil || len(journals) != 1 {
		t.Fatalf("journals = %v, %v, want one", journals, err)
	}
	eng, err := newUserEngine(t.Context(), opts, journals[0])
	if err != nil {
		t.Fatal(err)
	}
	p, err := eng.PlanPutBack(t.Context())
	if err == nil {
		_, err = eng.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
	}
	if err != nil {
		t.Fatalf("the way back: %v", err)
	}
}
