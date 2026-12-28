package runawaywatch

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func TestLimitsAreShownWithTheirReason(t *testing.T) {
	t.Parallel()
	u := newMac(t).unit(t, Limits{ProgramMemory: gib(7.5), FreeMemoryFloor: gib(0)})
	want := map[string]struct {
		value     string
		isDefault bool
	}{
		string(ConfigRole):            {"worker", true},
		string(ConfigProgramMemory):   {"7.5", false},
		string(ConfigFreeMemoryFloor): {"0", false},
		string(ConfigFreeDiskFloor):   {"25", true},
	}
	settings := u.Settings()
	if len(settings) != len(want) {
		t.Fatalf("%d settings, want %d", len(settings), len(want))
	}
	text := u.LimitsText()
	for _, s := range settings {
		w := want[string(s.Key)]
		if s.Value != w.value || s.Default != w.isDefault || s.Reason == "" {
			t.Errorf("%s = %+v, want %+v and a reason", s.Key, s, w)
		}
		if !strings.Contains(text, string(s.Key)+" = "+s.Value) || !strings.Contains(text, s.Reason) {
			t.Errorf("the text does not show %s with its reason", s.Key)
		}
	}
	for _, line := range []string{
		"never deletes anything", "every program of another account", "everything inside the Orca app", "WindowServer", "Finder",
		"node", "Python", "pytest", "0 turns this off",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("the text lacks %q", line)
		}
	}
}

func TestRoleSelectsTheMemoryLimit(t *testing.T) {
	t.Parallel()
	for role, want := range map[Role]float64{"": 6, RoleWorker: 6, RoleDesktop: 4} {
		l, err := Limits{Role: role}.resolve(64)
		if err != nil || l.programMemory != want {
			t.Errorf("role %q: %v GiB, %v; want %v", role, l.programMemory, err, want)
		}
	}
}

// The free-memory floor follows the installed memory. The started watch must
// get the number that the preview shows.
func TestFreeMemoryFloorFitsTheMac(t *testing.T) {
	t.Parallel()
	const rule = "The default is one eighth of the Mac's memory, at most 4 GiB. "
	for _, tc := range []struct {
		name   string
		sysctl platform.ExecResult
		want   string
		reason string
	}{
		{"8 GB", platform.ExecResult{Stdout: "8589934592\n"}, "1", rule + "This Mac has 8 GiB of memory."},
		{"16 GB", platform.ExecResult{Stdout: "17179869184\n"}, "2", rule + "This Mac has 16 GiB of memory."},
		{"18 GB", platform.ExecResult{Stdout: "19327352832\n"}, "2.25", rule + "This Mac has 18 GiB of memory."},
		{"32 GB", platform.ExecResult{Stdout: "34359738368\n"}, "4", rule + "This Mac has 32 GiB of memory."},
		{"64 GB", platform.ExecResult{Stdout: "68719476736\n"}, "4", rule + "This Mac has 64 GiB of memory."},
		{"sysctl fails", platform.ExecResult{ExitCode: 1, Stdout: "8589934592\n"}, "4", rule + "The memory of this Mac could not be read, so 4 GiB is used."},
		{"no number", platform.ExecResult{Stdout: "unknown\n"}, "4", rule + "The memory of this Mac could not be read, so 4 GiB is used."},
		{"zero", platform.ExecResult{Stdout: "0\n"}, "4", rule + "The memory of this Mac could not be read, so 4 GiB is used."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newMac(t)
			m.ctl.Other(func([]string) (platform.ExecResult, bool) { return tc.sysctl, true })
			u := m.install(t)
			text := u.LimitsText()
			for _, want := range []string{string(ConfigFreeMemoryFloor) + " = " + tc.want + " (default). ", tc.reason} {
				if !strings.Contains(text, want) {
					t.Errorf("the preview lacks %q:\n%s", want, text)
				}
			}
			arguments, _, _ := m.ctl.Running()
			i := slices.Index(arguments, "--free-memory-floor-gib")
			if i < 0 || arguments[i+1] != tc.want {
				t.Errorf("the watch got %q, want a floor of %s", arguments, tc.want)
			}
			if got := u.Warnings(); len(got) != 0 {
				t.Errorf("the default itself gets a warning: %q", got)
			}

			own := m.unit(t, Limits{FreeMemoryFloor: gib(3)})
			if !strings.Contains(own.LimitsText(), string(ConfigFreeMemoryFloor)+" = 3 (yours). ") {
				t.Errorf("the configured floor does not count:\n%s", own.LimitsText())
			}
		})
	}
}

func TestLargeFloorIsPointedOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		installed int
		floor     *float64
		want      bool
	}{
		{16, nil, false},
		{16, gib(4), true},
		{64, gib(4), false},
		{16, gib(2), false},
		{16, gib(0), false},
		{64, gib(20), true},
	} {
		m := newMac(t)
		m.setMemory(tc.installed)
		got := m.unit(t, Limits{FreeMemoryFloor: tc.floor}).Warnings()
		if (len(got) > 0) != tc.want {
			t.Errorf("%d GiB with floor %v: warnings %q, want one: %t", tc.installed, tc.floor, got, tc.want)
		}
	}
}

// The preview states limits that have no setting. They must be the ones the
// program uses.
func TestFixedRulesMatchTheProgram(t *testing.T) {
	t.Parallel()
	u := newMac(t).unit(t, Limits{})
	rules := strings.Join(fixedRules(), "\n") + u.LimitsText()
	for field, tc := range map[string]struct{ value, text string }{
		"macos_swap_rise_gib":        {"1.0", "more than 1 GiB of memory to disk"},
		"macos_swap_rise_window_sec": {"30.0", "within 30 seconds"},
		"macos_swap_total_gib":       {"8.0", "more than 8 GiB in total"},
		"host_pressure_min_rss_gib":  {"1.0", "watched program of 1 GiB or more"},
		"host_pressure_cooldown_sec": {"30.0", "one every 30 seconds at most"},
		"cpu_runaway_pct":            {"380.0", "more than 380 percent"},
		"cpu_runaway_seconds":        {"1200.0", "for 20 minutes"},
		"fork_max_tasks":             {"256", "more than 256 programs"},
		"disk_write_gib_per_60s":     {"10.0", "more than 10 GiB in a minute"},
		"disk_write_mib_per_sec":     {"500.0", "more than 500 MiB a second"},
		"disk_write_sustained_sec":   {"15.0", "for 15 seconds"},
		"disk_drop_free_ceiling_gib": {"40.0", "less than 40 GiB is free"},
		"disk_drop_gib_per_min":      {"5.0", "more than 5 GiB vanishes in a minute"},
		"disk_warning_repeat_sec":    {"3600.0", "at most once an hour"},
		"rss_sustained_ticks":        {"2", "twice in a row"},
		"heavy_job_extra_sec":        {"60.0", "is left alone for the first 60 seconds"},
	} {
		m := regexp.MustCompile(`(?m)^    ` + field + `: \w+ = ([0-9.]+)$`).FindStringSubmatch(string(u.script))
		if m == nil || m[1] != tc.value {
			t.Errorf("%s in the program is %v, the text assumes %s", field, m, tc.value)
		}
		if !strings.Contains(rules, tc.text) {
			t.Errorf("no rule says %q", tc.text)
		}
	}
	if !strings.Contains(string(u.script), "default=3.0,\n        help=\"Grace period") {
		t.Error("the program no longer waits 3 seconds before it ends a program by force")
	}
}

func TestProgramListsComeFromTheProgram(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"no list":    "x = 1\n",
		"not closed": "\nELIGIBLE_WORKER_PATTERNS: tuple[str, ...] = (\n    \"node\",",
		"empty":      "\nELIGIBLE_WORKER_PATTERNS: tuple[str, ...] = (\n)\n",
	} {
		if _, _, err := watchedPrograms([]byte(script)); !errors.Is(err, ErrProgram) {
			t.Errorf("%s: %v, want ErrProgram", name, err)
		}
	}
}
