package workloads_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
	"github.com/sathyassn/agent-workstation-kit/internal/units/workloads"
)

func write(t *testing.T, name, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o700); err != nil { //nolint:gosec // some stand for programs
		t.Fatal(err)
	}
}

func inputs(system string, topology contract.Topology, agent string) contract.Inputs {
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: system}, Topology: topology, Config: map[contract.ConfigKey]string{}}
	if agent != "" {
		in.Config[accounts.ConfigKeyAgent] = agent
	}
	return in
}

func TestOptions(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		in   contract.Inputs
		want error
	}{
		"separate accounts need a name":  {inputs(platform.Linux, contract.TopologySeparate, ""), accounts.ErrInvalidConfig},
		"and a usable one":               {inputs(platform.Linux, contract.TopologySeparate, "--help"), accounts.ErrInvalidConfig},
		"a name":                         {inputs(platform.Linux, contract.TopologySeparate, "agent-01"), nil},
		"one account needs none":         {inputs(platform.Linux, contract.TopologySingle, ""), nil},
		"on a Mac nothing is asked here": {inputs("macos", contract.TopologySeparate, ""), nil},
	} {
		if err := workloads.CheckOptions(tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// plan is the preview on a made-up Ubuntu with the packages of the part.
func plan(t *testing.T, in contract.Inputs, ranges string) (contract.Plan, string, error) {
	t.Helper()
	return planBeside(t, in, ranges, "", "")
}

// planBeside is plan on a machine with more accounts and groups.
func planBeside(t *testing.T, in contract.Inputs, ranges, people, groups string) (contract.Plan, string, error) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "/etc/passwd"), "root:x:0:0::/root:/bin/bash\nagent-01:x:1001:1001::/srv/agent-01:/bin/zsh\n"+people)
	write(t, filepath.Join(root, "/etc/group"), "root:x:0:\nagent-01:x:1001:\n"+groups)
	write(t, filepath.Join(root, "/etc/subuid"), ranges)
	write(t, filepath.Join(root, "/etc/subgid"), ranges)
	apt := platformtest.NewApt(platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}})
	u, err := workloads.New(workloads.Machine{
		Host: platform.HostReader{Root: root, Runner: apt, CheckTool: func(string) error { return nil }}, Dir: "/var/lib/lab",
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := u.Plan(t.Context(), in)
	if err != nil {
		return p, "", err
	}
	return p, notes(t, u, p), nil
}

func notes(t *testing.T, u *managed.Unit, p contract.Plan) string {
	t.Helper()
	lines, err := u.PlanNotes(p)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func TestTheNumbersOfAnAccount(t *testing.T) {
	t.Parallel()
	separate := func(agent string) contract.Inputs {
		return inputs(platform.Linux, contract.TopologySeparate, agent)
	}
	for name, tc := range map[string]struct {
		in     contract.Inputs
		ranges string
		says   string
	}{
		"there by name":       {in: separate("agent-01"), ranges: "agent-01:100000:65536\n", says: ranged},
		"there by number":     {in: separate("agent-01"), ranges: "# mine\n\n1001:100000:65536\n", says: ranged},
		"no account is named": {in: inputs(platform.Linux, contract.TopologySingle, ""), says: "Name it in accounts.agent"},
	} {
		p, shown, err := plan(t, tc.in, tc.ranges)
		if err != nil || len(p.BlockedBy) != 0 {
			t.Errorf("%s: %v, blocked by %q", name, err, p.BlockedBy)
		}
		// No row is presented as the only range of the login.
		if !strings.Contains(shown, tc.says) || strings.Contains(shown, "usermod") || strings.Contains(shown, ":65536") {
			t.Errorf("%s: the preview says\n%s", name, shown)
		}
	}
	// wskit gives no account numbers. The preview stops and says what an administrator sets.
	for name, ranges := range map[string]string{
		"none on this machine": "",
		"too few":              "agent-01:100000:10\n",
		"of another account":   "alice:900000:65536\nbob:100000:65536\n",
	} {
		p, shown, err := plan(t, separate("agent-01"), ranges)
		blocked := strings.Join(p.BlockedBy, "\n")
		if err != nil || !strings.Contains(blocked, "agent-01 has no range of 65536 numbers for its containers in /etc/subuid and /etc/subgid.") ||
			!strings.Contains(blocked, "as docs/workloads.md says") || strings.Contains(blocked+shown, "usermod") ||
			strings.Contains(shown, noRights) || strings.Contains(shown, "podman run") {
			t.Errorf("%s: %v, blocked by %q, the preview says\n%s", name, err, p.BlockedBy, shown)
		}
	}
	if p, _, err := plan(t, separate("agent-02"), ""); err != nil || !strings.Contains(strings.Join(p.BlockedBy, ""), "There is no account agent-02. An administrator makes it in the settings of the system, as docs/accounts.md says") {
		t.Errorf("an unknown account: %v, blocked by %q", err, p.BlockedBy)
	}
	// A row that wskit cannot read blocks, also a row of another account.
	for _, broken := range []string{"agent-01:100000\n", "agent-01:many:65536\n", "agent-01:100000:65536\nbob:-5:10\n"} {
		p, _, err := plan(t, separate("agent-01"), broken)
		if err != nil || !strings.Contains(strings.Join(p.BlockedBy, "\n"), "which wskit cannot read") {
			t.Errorf("%q: %v, blocked by %q", broken, err, p.BlockedBy)
		}
	}
}

// Point 5 of the outside read: the range of the agent account is compared with every other row
// of the same file, by name and by number. An overlap or numbers above the limit block.
func TestRangesOfTheAgentAccountAreItsOwn(t *testing.T) {
	t.Parallel()
	in := inputs(platform.Linux, contract.TopologySeparate, "agent-01")
	for name, tc := range map[string]struct{ ranges, blocks string }{
		"its own":            {"agent-01:200000:65536\nbob:300000:65536\n", ""},
		"by name, shared":    {"agent-01:200000:65536\nbob:250000:65536\n", "that the line bob:250000:65536 gives to another account too"},
		"by number, shared":  {"1001:200000:65536\nbob:200000:10\n", "that the line bob:200000:10 gives to another account too"},
		"above the limit":    {"agent-01:4294967290:65536\n", "which the system does not allow"},
		"touching, not more": {"agent-01:200000:65536\nbob:265536:65536\n", ""},
		// Round D, point 4: the limits hold before the sum, so it cannot wrap.
		"a first that wraps":          {"agent-01:9223372036854775000:65536\n", "which the system does not allow"},
		"a count that wraps":          {"agent-01:200000:9223372036854775000\n", "which the system does not allow"},
		"another row that wraps":      {"agent-01:200000:65536\nbob:9223372036854775000:65536\n", "which the system does not allow"},
		"by name and by number, both": {"agent-01:200000:65536\n1001:250000:65536\n", "and again in the line 1001:250000:65536"},
		"the same row twice":          {"agent-01:200000:65536\nagent-01:200000:65536\n", "and again in the line agent-01:200000:65536"},
	} {
		p, _, err := plan(t, in, tc.ranges)
		blocked := strings.Join(p.BlockedBy, "\n")
		if err != nil || (tc.blocks == "" && blocked != "") || !strings.Contains(blocked, tc.blocks) {
			t.Errorf("%s: %v, blocked by %q, want %q", name, err, p.BlockedBy, tc.blocks)
		}
	}
}

const (
	// fitting and noRights say what the part checked: the ranges, and the group docker in the
	// account files of the machine.
	fitting  = "A fitting range for agent-01 is in /etc/subuid and in /etc/subgid."
	noRights = "The account files of this machine show no docker membership for agent-01."
	// ranged is both, one note after the other, as the preview shows them.
	ranged = fitting + "\n  " + noRights
	// carol has a number where Ubuntu puts the ranges of the containers.
	carol, carolsGroup = "carol:x:120000:130000::/srv/carol:/bin/bash\n", "carol:x:130000:\n"
)

// With a number of the machine, a program in a container can work as that account.
func TestContainersGetNoNumbersOfTheMachine(t *testing.T) {
	t.Parallel()
	in := inputs(platform.Linux, contract.TopologySeparate, "agent-01")
	for name, tc := range map[string]struct{ line, users, groups string }{
		"from root on":                  {"agent-01:0:65536", "the account root", "the group root"},
		"a short range beside the rest": {"agent-01:0:1000", "the account root", "the group root"},
		"by the number of the account":  {"1001:0:65536", "the account root", "the group root"},
		"of nobody we know":             {"agent-01:40000:10", "the machine (all below 100000)", "the machine (all below 100000)"},
		"up to a high one":              {"agent-01:99999:65536", "the account carol", "the group carol"},
		"of somebody above":             {"agent-01:110000:65536", "the account carol", "the group carol"},
	} {
		p, shown, err := planBeside(t, in, "agent-01:200000:65536\n"+tc.line+"\n", carol, carolsGroup)
		if err != nil {
			t.Fatal(err)
		}
		blocked := strings.Join(p.BlockedBy, "\n")
		for _, want := range []string{
			"/etc/subuid gives agent-01 numbers of " + tc.users + " for its containers", "/etc/subgid gives agent-01 numbers of " + tc.groups + " for its containers",
			"Take the line " + tc.line + " out of that file first",
		} {
			if !strings.Contains(blocked, want) {
				t.Errorf("%s: blocked by %q, want %q", name, blocked, want)
			}
		}
		if strings.Contains(shown, noRights) || strings.Contains(shown, "podman run") {
			t.Errorf("%s: the preview promises too much:\n%s", name, shown)
		}
	}
	for name, tc := range map[string]struct{ ranges, says string }{
		"a range of its own":      {"agent-01:200000:65536\nbob:0:65536\n", ranged},
		"a range without numbers": {"agent-01:0:0\nagent-01:200000:65536\n", ranged},
	} {
		if p, shown, err := planBeside(t, in, tc.ranges, carol, carolsGroup); err != nil || len(p.BlockedBy) != 0 || !strings.Contains(shown, tc.says) || strings.Contains(shown, ":65536") {
			t.Errorf("%s: %v, blocked by %q, the preview says\n%s", name, err, p.BlockedBy, shown)
		}
	}
}

func TestAnAdministratorOnAMac(t *testing.T) {
	t.Parallel()
	p, _, err := plan(t, inputs("macos", contract.TopologySeparate, "agent-01"), "")
	if err != nil || p.Outcome == nil || *p.Outcome != contract.OutcomeSkipped {
		t.Errorf("plan = %+v, %v", p, err)
	}
}

// The home folder can have characters that mean something in the file, and Homebrew
// can be the one of a Mac with Intel.
func TestTheStartFileOnAMac(t *testing.T) {
	t.Parallel()
	root, home := t.TempDir(), filepath.Join(t.TempDir(), "a & b")
	for _, tool := range []string{"colima", "docker"} {
		write(t, filepath.Join(root, "/usr/local/bin", tool), "a program\n")
	}
	u := workloads.NewOnMac(home, platform.HostReader{Root: root})
	p, err := u.Plan(t.Context(), contract.Inputs{})
	if err != nil || len(p.BlockedBy) != 0 {
		t.Fatalf("plan = %+v, %v", p, err)
	}
	lines, err := u.Notes(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"colima start --activate=false", "docker context use colima", "can read and change files in the home folder"} {
		if !strings.Contains(strings.Join(lines, "\n"), want) {
			t.Errorf("the notes do not say %q: %q", want, lines)
		}
	}
	data, err := workloads.StartFile(home, "/usr/local/bin")
	if err != nil || !strings.Contains(string(data), "a &amp; b/Library/Logs/") || !strings.Contains(string(data), "<string>/usr/local/bin/colima</string>") {
		t.Errorf("%v:\n%s", err, data)
	}
	// launchd cuts an argument at a line break that is written as a number.
	if data, err := workloads.StartFile(`/a "b"`, "/usr/local/bin"); err != nil || strings.Contains(string(data), "&#") {
		t.Errorf("%v:\n%s", err, data)
	}
	if _, err := workloads.StartFile("/one\ntwo", "/usr/local/bin"); !errors.Is(err, darwin.ErrPlistText) {
		t.Errorf("a folder with a line break: %v", err)
	}
}

func TestMacWorkloadsVerifyFailsWithBrewColimaStartFile(t *testing.T) {
	t.Parallel()
	root, home := t.TempDir(), t.TempDir()
	for _, tool := range []string{"colima", "docker"} {
		write(t, filepath.Join(root, "/opt/homebrew/bin", tool), "a program\n")
	}
	data, err := workloads.StartFile(home, "/opt/homebrew/bin")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, workloads.StartFilename), string(data))
	write(t, filepath.Join(home, "Library/LaunchAgents/homebrew.mxcl.colima.plist"), "<plist/>\n")
	u := workloads.NewOnMac(home, platform.HostReader{Root: root})
	p, err := u.Plan(t.Context(), contract.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := u.Verify(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != contract.OutcomeFailed {
		t.Fatalf("outcome = %q, want %q (checks: %+v)", res.Outcome, contract.OutcomeFailed, res.Checks)
	}
	if !strings.Contains(strings.Join(p.BlockedBy, "\n"), "brew services stop colima") {
		t.Fatalf("blocked = %q", p.BlockedBy)
	}
}
