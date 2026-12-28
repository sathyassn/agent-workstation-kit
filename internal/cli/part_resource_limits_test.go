package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits/limitstest"
)

const limitsUnit = "resource-limits"

// limitsJourney returns the way of the part, and the machine of the last lab.
// change makes the machine different before the kit comes.
func limitsJourney(t *testing.T, change func(*limitstest.Machine) error) (journey, func() *limitstest.Machine) {
	t.Helper()
	var machine *limitstest.Machine
	j := journey{
		part: func(l *partsLab) managedPart {
			m, err := limitstest.New(l.root)
			if err != nil {
				t.Fatal(err)
			}
			if change != nil {
				if err := change(m); err != nil {
					t.Fatal(err)
				}
			}
			machine = m
			l.command = m.Answer
			options, err := m.Options()
			if err != nil {
				t.Fatal(err)
			}
			options.Dir = "/var/lib/agent-workstation-kit/parts/" + limitsUnit
			part := limitsPart(func() (*managed.Unit, error) { return resourcelimits.New(options) })
			part.settings = func(planner.Settings) map[contract.ConfigKey]string {
				return map[contract.ConfigKey]string{resourcelimits.KeyAgentAccount: limitstest.Account}
			}
			part.sel = planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
			return part
		},
		settings: func() string { return machine.Settings() },
	}
	return j, func() *limitstest.Machine { return machine }
}

func applyLimits(t *testing.T, change func(*limitstest.Machine) error) (*partsLab, *limitstest.Machine) {
	t.Helper()
	j, machine := limitsJourney(t, change)
	lab, _ := j.lab(t)
	lab.want(t, contract.ExitDone, "is applied and checked", limitsUnit, "apply", "--apply", "--approve-plan",
		lab.preview(t, limitsUnit, "apply").ApprovalPhrase)
	return lab, machine()
}

func TestLimitsFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	t.Run("whole way", func(t *testing.T) {
		t.Parallel()
		j, _ := limitsJourney(t, nil)
		j.config = "[resources]\nmemory_max_gib = 40\nzram_percent = 25\n"
		j.after = map[string]string{
			linux.SwappinessSysctlPath: string(resourcelimits.RenderSwappinessSysctl(100)),
			linux.ZramDropInPath:       string(resourcelimits.RenderZramGeneratorConf(25)),
			"/proc/sys/vm/swappiness":  "100\n",
		}
		j.undoSays = []string{linux.AgentWorkSlicePath + " is removed"}
		j.run(t)
	})
	t.Run("a tmpfs of a person", func(t *testing.T) {
		t.Parallel()
		j, _ := limitsJourney(t, func(m *limitstest.Machine) error { return m.Write("/etc/fstab", "tmpfs /tmp tmpfs rw 0 0\n") })
		j.after = map[string]string{"/etc/fstab": "tmpfs /tmp tmpfs rw 0 0\n"}
		j.undoSays = []string{linux.TmpCacheProfilePath + " is removed"}
		j.run(t)
	})
	// Each with a machine of its own, because the two run at the same time.
	for name, cut := range map[string]func(journey, *testing.T){"cut apply": journey.cutApply, "cut undo": journey.cutUndo} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, _ := limitsJourney(t, nil)
			cut(j, t)
		})
	}
}

// Programs start and the disk fills by themselves, so an approval still counts then.
func TestLimitsApprovalOutlivesWhatChangesByItself(t *testing.T) {
	t.Parallel()
	j, machine := limitsJourney(t, nil)
	lab, _ := j.lab(t)
	approval := lab.preview(t, limitsUnit, "apply").ApprovalPhrase
	machine().FillDisk(4)
	if err := machine().StartProgram(4242, "claude", "/user.slice/user-1001.slice/user@1001.service/app.slice/term.scope"); err != nil {
		t.Fatal(err)
	}
	lab.want(t, contract.ExitDone, "is applied and checked", limitsUnit, "apply", "--apply", "--approve-plan", approval)
	lab.want(t, contract.ExitDone, "Little free space: /", limitsUnit, "verify")
	lab.want(t, contract.ExitDone, "without the limits until they start again through the part agent-placement: claude (4242).", limitsUnit, "verify")
}

func TestLimitsPreviewSaysWhy(t *testing.T) {
	t.Parallel()
	j, _ := limitsJourney(t, nil)
	lab, _ := j.lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "[resources]\nreserve_cores = 4\n")
	notes := strings.Join(lab.preview(t, limitsUnit, "apply", "--config", file).Notes, "\n")
	for _, want := range []string{
		"All agent work of agent-01 together gets at most 54.7 GiB of 64.0 GiB memory",
		"It gets 12 of 16 processor cores", "From your options: resources.reserve_cores.",
		"stay without the limits until they start again", "`wskit resource-limits verify` names them",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the preview does not say %q:\n%s", want, notes)
		}
	}
	writeLabFile(t, file, "[resources]\nmemory_max_gib = 'much'\n")
	lab.want(t, contract.ExitRefused, "resources.memory_max_gib", limitsUnit, "apply", "--config", file)
}

// What a person settles first stops the preview, and the machine stays as it is.
func TestLimitsWaitForAPerson(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*limitstest.Machine) error
		want   string
	}{
		"own limits of the account": {func(m *limitstest.Machine) error {
			return m.Write(limitstest.Home+"/.config/systemd/user.control/agent-work.slice.d/50-MemoryMax.conf", "[Slice]\n")
		}, "would win over the limits of the kit"},
		"a file of an earlier setup": {func(m *limitstest.Machine) error {
			return m.Write(linux.AgentWorkSlicePath, "[Slice]\nMemoryMax=1G\n")
		}, linux.AgentWorkSlicePath},
		"no such account": {func(m *limitstest.Machine) error {
			return m.Write("/etc/passwd", "root:x:0:0:root:/root:/bin/bash\n")
		}, "account not found"},
		"too little memory": {func(m *limitstest.Machine) error {
			return m.Write("/proc/meminfo", "MemTotal:       8000000 kB\n")
		}, "too small"},
	} {
		j, _ := limitsJourney(t, tc.change)
		lab, _ := j.lab(t)
		before := j.machine(t, lab)
		if doc := lab.preview(t, limitsUnit, "apply"); doc.ApprovalPhrase != "" || !strings.Contains(strings.Join(doc.BlockedBy, "\n"), tc.want) {
			t.Errorf("%s: approval %q, blocked by %q", name, doc.ApprovalPhrase, doc.BlockedBy)
		}
		assertMachine(t, "after a preview with "+name, j.machine(t, lab), before)
	}
}

func TestLimitsInEffect(t *testing.T) {
	t.Parallel()
	lab, m := applyLimits(t, nil)
	verify := func(code contract.ExitCode, text string) {
		t.Helper()
		lab.want(t, code, text, limitsUnit, "verify")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := m.Settings(); !strings.Contains(got, "enabled=true active=true") || !strings.Contains(got, "CPUWeight:50") {
		t.Errorf("after the apply: %s", got)
	}
	verify(contract.ExitDone, "/tmp moves to the disk with the next restart")

	// The restart that the preview announces changes nothing for the kit.
	must(m.Restart())
	lab.want(t, contract.ExitDone, "Nothing to change.", limitsUnit, "apply")

	must(m.StartProgram(4242, "claude", "/user.slice/user-1001.slice/user@1001.service/app.slice/term.scope"))
	verify(contract.ExitDone, "claude (4242)")

	m.SignOut()
	verify(contract.ExitDone, "has no session now")
	must(m.Restart())

	own := limitstest.Home + "/.config/systemd/user/agent.slice.d"
	must(m.Write(own+"/own.conf", "[Slice]\nCPUWeight=900\n"))
	verify(contract.ExitFailed, own)
	must(os.RemoveAll(filepath.Join(m.Root, own)))

	// Somebody makes the group bigger: the file and the limit in effect differ.
	must(m.Write(linux.AgentWorkSlicePath, "[Slice]\nMemoryMax=1024K\n"))
	must(m.Restart())
	verify(contract.ExitFailed, "MemoryMax is 1048576, not")
	lab.want(t, contract.ExitDriftFound, linux.AgentWorkSlicePath, limitsUnit, "status")
	lab.want(t, contract.ExitRefused, "somebody changed", limitsUnit, "revert")
}

func TestLimitsWithoutTheOOMService(t *testing.T) {
	t.Parallel()
	lab, _ := applyLimits(t, (*limitstest.Machine).WithoutOOMD)
	data, err := os.ReadFile(filepath.Join(lab.root, linux.AgentWorkSlicePath))
	if err != nil || strings.Contains(string(data), "ManagedOOM") {
		t.Errorf("without the service the group is %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(lab.root, linux.OOMDUserServiceDropInPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file for a service that is not there: %v", err)
	}
}

func TestTheAccountOfTheAgents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		config, caller, want string
		topology             contract.Topology
	}{
		{"", "lab", "lab", contract.TopologySingle},
		{"", "root", "", contract.TopologySingle},
		{"", "", "", contract.TopologySingle},
		{"", "lab", "agent", contract.TopologySeparate},
		{"[accounts]\nsetup = 'ada'\n", "lab", "ada", contract.TopologySingle},
		{"topology = 'separate'\n[accounts]\nagent = 'robot'\n", "lab", "robot", contract.TopologySeparate},
	} {
		file := ""
		if tc.config != "" {
			file = filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, tc.config)
		}
		got, err := agentAccount(file, tc.topology, func(string) string { return tc.caller })
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%q as %q, %s = %q, %v, want %q", tc.config, tc.caller, tc.topology, got, err, tc.want)
		}
	}
	// Without sudo, as in setup of an account, the account that asks runs the agents.
	for env, want := range map[[2]string]string{{"", "lab"}: "lab", {"", "root"}: "", {"ada", "lab"}: "ada", {"root", "lab"}: ""} {
		got, err := agentAccount("", contract.TopologySingle, func(k string) string {
			return map[string]string{"SUDO_USER": env[0], "USER": env[1]}[k]
		})
		if got != want || (err == nil) != (want != "") {
			t.Errorf("SUDO_USER %q, USER %q = %q, %v, want %q", env[0], env[1], got, err, want)
		}
	}
	if part := resourceLimitsPart(); part.root.New == nil {
		t.Error("the part is not connected")
	}
	// On a Mac the part has nothing to do, so it needs no account, also when nobody named
	// one and neither SUDO_USER nor USER is set.
	for system, fails := range map[string]bool{platform.Darwin: false, platform.Linux: true} {
		part := withAgentAccount(RootPart{Inputs: func(context.Context, string) (contract.Inputs, error) {
			in := contract.Inputs{Topology: contract.TopologySingle, Config: map[contract.ConfigKey]string{}}
			in.Platform.OS = system
			return in, nil
		}}, func(string) string { return "" })
		in, err := part.Inputs(t.Context(), "")
		if (err != nil) != fails || in.Config[resourcelimits.KeyAgentAccount] != "" {
			t.Errorf("%s without an account: %v, %q", system, err, in.Config[resourcelimits.KeyAgentAccount])
		}
	}
}
