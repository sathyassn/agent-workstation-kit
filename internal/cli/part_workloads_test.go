package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/workloads"
)

const labAccounts = "root:x:0:0::/root:/bin/bash\nadmin:x:1000:1000::/home/" + "admin:/bin/bash\nagent-01:x:1001:1001::/home/" + "agent-01:/bin/zsh\n"

// containerLab is a made-up Ubuntu that offers the packages of workloads.
type containerLab struct {
	*platformtest.Apt
	root string
}

func newContainerLab(installed ...string) *containerLab {
	state := platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}, Offered: map[string][]string{}}
	for _, name := range []string{"podman", "podman-docker", "podman-compose", "uidmap", "fuse-overlayfs", "slirp4netns", "chromium-browser", "xvfb"} {
		state.Offered[name] = []string{"1.0-1"}
	}
	for _, name := range installed {
		state.Installed[name] = "1.0-1"
	}
	return &containerLab{Apt: platformtest.NewApt(state)}
}

// change answers apt. The part gives no account numbers, so every other command is an error,
// also usermod.
func (c *containerLab) change(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	if c.Handles(spec.Argv) {
		return c.Change(ctx, spec) //nolint:wrapcheck // the stand-in is part of this test
	}
	return contract.CommandResult{}, fmt.Errorf("the part should not run %q", strings.Join(spec.Argv, " "))
}

func (c *containerLab) journey(ranges string) journey {
	return journey{
		part: func(l *partsLab) managedPart {
			c.root = l.root
			l.opts.homebrew = &homebrewHost{osName: platform.Linux} // these are the commands of Ubuntu
			p := workloadsWith(workloads.Machine{
				Host: platform.HostReader{Root: l.root, Runner: c, CheckTool: func(string) error { return nil }},
				Dir:  "/var/lib/agent-workstation-kit/parts/workloads",
			})
			p.sel = planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
			return p
		},
		before: map[string]string{
			"/etc/passwd": labAccounts, "/etc/group": "root:x:0:\nsudo:x:27:admin\ndocker:x:120:\nagent-01:x:1001:\n",
			"/etc/subuid": ranges, "/etc/subgid": ranges,
		},
		config:  "topology = 'separate'\n[accounts]\nsetup = 'admin'\nagent = 'agent-01'\n",
		command: c.change,
	}
}

func TestWorkloadsOnUbuntuFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	c := newContainerLab("uidmap")
	j := c.journey("admin:100000:65536\nagent-01:165536:65536\n")
	j.undoSays = []string{"An undo removes no program and no container. The kit installed these: podman, podman-docker, podman-compose, fuse-overlayfs"}
	j.run(t)
	for _, name := range []string{"podman", "podman-docker", "chromium-browser", "uidmap"} {
		if !strings.Contains(c.Installed(), name+" ") {
			t.Errorf("%s is not installed", name)
		}
	}
}

func TestWorkloadsOnUbuntuCutOff(t *testing.T) {
	t.Parallel()
	// Each way has its own Ubuntu. The two run at the same time, and what one installs
	// would change the plan of the other.
	for name, way := range map[string]func(journey, *testing.T){"apply": journey.cutApply, "undo": journey.cutUndo} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			way(newContainerLab("uidmap").journey("admin:100000:65536\nagent-01:165536:65536\n"), t)
		})
	}
}

// wskit gives no account numbers. Without a range, the preview stops, names the files and the
// page, and runs nothing. After an administrator adds the range by hand, the apply goes through
// and leaves the range as it is.
func TestWorkloadsWaitsForTheNumbersOfTheAgent(t *testing.T) {
	t.Parallel()
	c := newContainerLab()
	lab, id := c.journey("admin:100000:65536\n").lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "topology = 'separate'\n[accounts]\nsetup = 'admin'\nagent = 'agent-01'\n")
	doc := lab.preview(t, id.String(), "apply", "--config", file)
	blocked := strings.Join(doc.BlockedBy, "\n")
	if doc.ApprovalPhrase != "" || !strings.Contains(blocked, "agent-01 has no range of 65536 numbers for its containers in /etc/subuid and /etc/subgid.") ||
		!strings.Contains(blocked, "docs/workloads.md") || strings.Contains(blocked+strings.Join(doc.Notes, "\n"), "usermod") || len(c.Changes()) != 0 {
		t.Errorf("the preview without a range: %+v, changes = %q", doc, c.Changes())
	}
	// The preview left both files as they were.
	for _, name := range []string{"/etc/subuid", "/etc/subgid"} {
		if data, err := os.ReadFile(filepath.Join(lab.root, name)); err != nil || string(data) != "admin:100000:65536\n" { //nolint:gosec // below the test's own folder
			t.Errorf("after the preview %s = %q, %v", name, data, err)
		}
	}
	// The administrator adds the range by hand, as docs/workloads.md says.
	const ranges = "admin:100000:65536\nagent-01:165536:65536\n"
	for _, name := range []string{"/etc/subuid", "/etc/subgid"} {
		writeLabFile(t, filepath.Join(lab.root, name), ranges)
	}
	doc = lab.preview(t, id.String(), "apply", "--config", file)
	lab.want(t, contract.ExitDone, "is applied and checked", id.String(), "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.want(t, contract.ExitDone, "Nothing to change.", id.String(), "apply")
	for _, name := range []string{"/etc/subuid", "/etc/subgid"} {
		if data, err := os.ReadFile(filepath.Join(lab.root, name)); err != nil || string(data) != ranges { //nolint:gosec // below the test's own folder
			t.Errorf("%s = %q, %v", name, data, err)
		}
	}
}

// The installation begins with everything that dpkg left open, and an SSH server would
// start with it.
func TestWorkloadsDoesNotFinishAnSSHServer(t *testing.T) {
	t.Parallel()
	c := newContainerLab("openssh-server")
	c.Interrupt("openssh-server")
	j := c.journey("agent-01:100000:65536\n")
	lab, id := j.lab(t)
	doc := lab.preview(t, append([]string{id.String(), "apply"}, j.withConfig(t)...)...)
	if doc.ApprovalPhrase != "" || !strings.Contains(strings.Join(doc.BlockedBy, "\n"), "The installation of openssh-server is not finished") || len(c.Changes()) != 0 {
		t.Errorf("the preview does not stop: %+v, changes = %q", doc, c.Changes())
	}
}

func TestWorkloadsBesideAnotherDocker(t *testing.T) {
	t.Parallel()
	c := newContainerLab("docker-ce-cli")
	j := c.journey("agent-01:100000:65536\n")
	lab, id := j.lab(t)
	doc := lab.preview(t, append([]string{id.String(), "apply"}, j.withConfig(t)...)...)
	if shown := strings.Join(doc.Notes, "\n"); !strings.Contains(shown, "docker-ce-cli is installed and has a command docker, so podman-docker is left out") {
		t.Errorf("the preview says:\n%s", shown)
	}
	lab.want(t, contract.ExitDone, "is applied and checked", id.String(), "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	if strings.Contains(c.Installed(), "podman-docker") {
		t.Error("podman-docker is installed beside another docker")
	}
	lab.want(t, contract.ExitDone, "verified", id.String(), "verify")
}

func TestWorkloadsRefusesTheGroupDocker(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ file, from, to, first string }{
		"as a member":       {"/etc/group", "docker:x:120:", "docker:x:120:agent-01", "gpasswd --delete agent-01 docker"},
		"as its main group": {"/etc/passwd", "agent-01:x:1001:1001:", "agent-01:x:1001:120:", "usermod --gid GROUP agent-01"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j := newContainerLab().journey("agent-01:100000:65536\n")
			j.before[tc.file] = strings.Replace(j.before[tc.file], tc.from, tc.to, 1)
			lab, id := j.lab(t)
			doc := lab.preview(t, append([]string{id.String(), "apply"}, j.withConfig(t)...)...)
			blocked := strings.Join(doc.BlockedBy, "\n")
			for _, want := range []string{"agent-01 is in the group docker, and that leads to administrator rights", tc.first} {
				if !strings.Contains(blocked, want) {
					t.Errorf("blocked = %q, want %q", blocked, want)
				}
			}
		})
	}
}

var (
	applyWorkloads  = []string{"workloads", "apply", "--apply"}
	revertWorkloads = []string{"workloads", "revert"}
)

// newColimaHome is an account on a Mac with Colima and docker from Homebrew.
func newColimaHome(t *testing.T, tools ...string) *brewHome {
	t.Helper()
	h := newBrewHome(t)
	for _, tool := range tools {
		if err := os.WriteFile(filepath.Join(h.brew.Root, "opt/homebrew/bin", tool), []byte("a program\n"), 0o700); err != nil { //nolint:gosec // a made-up program
			t.Fatal(err)
		}
	}
	return h
}

func TestWorkloadsOnAMacWholeCircle(t *testing.T) {
	h := newColimaHome(t, "colima", "docker")
	h.unchanged(t, func() {
		says(t, h.ok(t, "workloads", "apply"), "create "+h.path(workloads.StartFilename),
			"Colima starts at the next sign-in of this account", "docker context use colima",
			"An undo does not take back: the virtual machine of Colima with its containers")
		says(t, h.ok(t, "workloads", "status"), "not in place")
		says(t, h.ok(t, revertWorkloads...), "Nothing to undo")
	})
	says(t, h.ok(t, applyWorkloads...), "Applied workloads", "wskit workloads revert")
	job := h.read(t, workloads.StartFilename)
	says(t, job, "<string>/opt/homebrew/bin/colima</string>", "<string>--foreground</string>", "<string>--activate=false</string>",
		"<string>"+h.path("Library/Logs/wskit.workloads.colima.log")+"</string>")
	if plutil, err := exec.LookPath("/usr/bin/plutil"); err == nil {
		if out, err := exec.CommandContext(t.Context(), plutil, "-lint", h.path(workloads.StartFilename)).CombinedOutput(); err != nil { //nolint:gosec // the tool of the system
			t.Errorf("macOS cannot read the file: %v, %s", err, out)
		}
	}
	says(t, h.ok(t, applyWorkloads...), "no file changes needed")
	h.unchanged(t, func() {
		says(t, h.ok(t, "workloads", "verify"), "workloads: verified")
		says(t, h.ok(t, revertWorkloads...), "remove    "+h.path(workloads.StartFilename))
	})
	h.ok(t, h.approved(t, revertWorkloads)...)
	if got := h.read(t, workloads.StartFilename); got != "(absent)" {
		t.Errorf("after the undo: %q", got)
	}
	if runs := h.brew.Changes(); len(runs) != 0 {
		t.Errorf("the part ran %q", runs)
	}
}

func TestWorkloadsOnAMacIsBlocked(t *testing.T) {
	const byBrew = "Library/LaunchAgents/homebrew.mxcl.colima.plist"
	for name, tc := range map[string]struct {
		tools []string
		file  string
		says  string
	}{
		"without Colima":          {tools: []string{"docker"}, says: "colima is missing"},
		"without docker":          {tools: []string{"colima"}, says: "docker is missing. The account that owns Homebrew installs it with `wskit packages-user apply`"},
		"started by Homebrew":     {tools: []string{"colima", "docker"}, file: byBrew, says: "brew services stop colima"},
		"with a file of somebody": {tools: []string{"colima", "docker"}, file: workloads.StartFilename, says: "exists and wskit did not write it"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newColimaHome(t, tc.tools...)
			if tc.file != "" {
				if err := os.MkdirAll(filepath.Dir(h.path(tc.file)), 0o700); err != nil {
					t.Fatal(err)
				}
				h.write(t, tc.file, "mine\n")
			}
			h.unchanged(t, func() {
				out := h.ok(t, "workloads", "apply")
				says(t, out, "blocked: ", tc.says)
				if strings.Contains(out, "Colima starts at the next sign-in") {
					t.Errorf("the preview promises a start that does not come:\n%s", out)
				}
				h.fails(t, contract.ExitRefused, []string{tc.says}, applyWorkloads...)
			})
		})
	}
}

// Both systems have the same commands, so the manual is the same everywhere.
func TestWorkloadsHasTheSameCommandsOnBothSystems(t *testing.T) {
	h := newBrewHome(t)
	mac := h.ok(t, "workloads", "--help") + h.ok(t, "workloads", "apply", "--help")
	h.homebrew.osName = "linux"
	if ubuntu := h.ok(t, "workloads", "--help") + h.ok(t, "workloads", "apply", "--help"); ubuntu != mac {
		t.Errorf("on Ubuntu:\n%s\non a Mac:\n%s", ubuntu, mac)
	}
	if workloadsOfAccount(Options{homebrew: h.homebrew}) {
		t.Error("on Ubuntu workloads is a part of an account")
	}
}
