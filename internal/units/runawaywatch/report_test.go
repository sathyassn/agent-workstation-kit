package runawaywatch

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func TestCheckSaysWhatIsWrong(t *testing.T) {
	t.Parallel()
	restart := func(t *testing.T, m *mac, change func(map[string]any)) {
		t.Helper()
		arguments, pid, _ := m.ctl.Running()
		m.report(t, arguments, pid, change)
	}
	for name, tc := range map[string]struct {
		breakIt         func(*testing.T, *mac, *Unit)
		runsNow, signIn bool
		want            string
	}{
		"healthy": {func(*testing.T, *mac, *Unit) {}, true, true, "it saw 120 programs, and 7 of them are of a kind it can stop"},
		"unloaded": {
			func(_ *testing.T, m *mac, _ *Unit) { m.ctl.Unload() }, false, true, "it was unloaded. To start it, run: " + applyCommand,
		},
		"signed out": {
			func(_ *testing.T, m *mac, _ *Unit) { m.ctl.SetSignedOut(true) }, false, true, "this account has no desktop session",
		},
		"ended": {
			func(_ *testing.T, m *mac, _ *Unit) { m.ctl.Crash() }, false, true, "macOS starts it again after 30 seconds",
		},
		"switched off": {
			func(_ *testing.T, m *mac, _ *Unit) { m.ctl.SetDisabled(true) }, true, false, "somebody switched it off",
		},
		"Python gone": {
			func(t *testing.T, m *mac, _ *Unit) { must(t, os.Remove(m.python)) }, true, false, "its Python is gone",
		},
		"program gone": {
			func(t *testing.T, _ *mac, u *Unit) { must(t, os.Remove(u.scriptPath())) }, true, false, "its program file is gone",
		},
		"report of another process": {
			func(t *testing.T, m *mac, _ *Unit) { restart(t, m, func(s map[string]any) { s["pid"] = 1 }) },
			false, true, "has not reported yet",
		},
		"old report": {
			func(t *testing.T, m *mac, _ *Unit) {
				restart(t, m, func(s map[string]any) { s["checked_at"] = testNow.Add(-time.Hour).Format(time.RFC3339) })
			},
			false, true, "has reported nothing since",
		},
		"test mode": {
			func(t *testing.T, m *mac, _ *Unit) { restart(t, m, func(s map[string]any) { s["mode"] = "dry_run" }) },
			false, true, "stops nothing",
		},
		"sees nothing": {
			func(t *testing.T, m *mac, _ *Unit) { restart(t, m, func(s map[string]any) { s["programs_seen"] = 0 }) },
			false, true, "cannot see any program",
		},
		"unknown report": {
			func(t *testing.T, m *mac, _ *Unit) { restart(t, m, func(s map[string]any) { s["schema"] = "other/9" }) },
			false, true, "has not reported yet",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMac(t)
			u := m.install(t)
			tc.breakIt(t, m, u)
			rep, err := u.Check(t.Context())
			must(t, err)
			if !rep.Installed || rep.RunsNow != tc.runsNow || rep.RunsAfterSignIn != tc.signIn {
				t.Errorf("installed %t, runs now %t, after a sign-in %t", rep.Installed, rep.RunsNow, rep.RunsAfterSignIn)
			}
			if !slices.ContainsFunc(rep.Checks, func(c contract.CheckResult) bool { return strings.Contains(c.Detail, tc.want) }) {
				t.Errorf("no check says %q: %+v", tc.want, rep.Checks)
			}
			st, err := u.Status(t.Context())
			must(t, err)
			if healthy := tc.runsNow && tc.signIn; st.Applied != healthy || (len(st.Drift) == 0) != healthy {
				t.Errorf("status %+v, healthy %t", st, healthy)
			}
		})
	}
}

func TestCheckBeforeTheInstall(t *testing.T) {
	t.Parallel()
	u := newMac(t).unit(t, Limits{})
	rep, err := u.Check(t.Context())
	must(t, err)
	if rep.Installed || rep.RunsNow || rep.RunsAfterSignIn || rep.Healthy() {
		t.Fatalf("report without an install: %+v", rep)
	}
	if !strings.Contains(rep.Checks[0].Detail, applyCommand) {
		t.Errorf("the check does not say how to install: %q", rep.Checks[0].Detail)
	}
	st, err := u.Status(t.Context())
	must(t, err)
	if st.Applied || len(st.Drift) != 0 {
		t.Errorf("status without an install: %+v", st)
	}
}

func TestCheckSeesOtherLimits(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	m.install(t)
	rep, err := m.unit(t, Limits{ProgramMemory: gib(9)}).Check(t.Context())
	must(t, err)
	if rep.Healthy() || !strings.Contains(rep.Checks[0].Detail, "differs from this version of wskit or from your limits") {
		t.Fatalf("report with other limits: %+v", rep)
	}
}

func writeLog(t *testing.T, u *Unit, lines ...string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(u.LogPath()), 0o700))
	must(t, os.WriteFile(u.LogPath(), []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

func logLine(at, rest string) string {
	return `{"schema":"` + logSchema + `","timestamp":"` + at + `",` + rest + `}`
}

func TestEntriesInPlainWords(t *testing.T) {
	t.Parallel()
	u := newMac(t).unit(t, Limits{})
	writeLog(t, u,
		logLine("2026-12-20T07:00:00Z", `"mode":"enforce","comm":"node","pid":41,"signals":["SIGTERM"],"reason":"single_pid_rss_cap_exceeded (6.50GiB > 6.00GiB for 2 ticks)","metrics":{"rss_mib":6656,"cap_gib":6}`),
		"not a record",
		logLine("2026-12-20T08:00:00Z", `"mode":"warning","comm":"","signals":[],"reason":"disk_free_space_low (/: 20.40GiB < 25.00GiB)","metrics":{"free_gib":20.4,"floor_gib":25}`),
		"",
		logLine("2026-12-20T09:00:00Z", `"mode":"enforce","comm":"cargo","pid":42,"signals":["SIGTERM","SIGKILL"],"reason":"something_new (x)","metrics":{}`),
		logLine("2026-12-20T09:30:00Z", `"mode":"dry_run","comm":"git","pid":43,"signals":["SIGTERM"],"reason":"fork_storm_detected (x)","metrics":{"group_pids":300,"limit":256}`),
	)
	entries, unreadable, err := u.Entries()
	must(t, err)
	if unreadable != 1 || len(entries) != 4 {
		t.Fatalf("%d entries and %d unreadable lines, want 4 and 1", len(entries), unreadable)
	}
	for i, want := range []string{
		"git (process 43) would be stopped (test mode). Its group had 300 programs; the limit is 256.",
		"cargo (process 42) stopped by force. Reason given by the watch: something_new (x)",
		"Warning: Only 20.4 GiB of disk space is free; the floor is 25 GiB. Nothing was stopped or deleted.",
		"node (process 41) stopped. It used 6.5 GiB of memory; the limit is 6 GiB.",
	} {
		// The line starts with the local time, which differs between computers.
		text := entries[i].Text()
		if !strings.HasSuffix(text, "  "+want) || !strings.HasPrefix(text, entries[i].Time.Local().Format(timeLayout)) {
			t.Errorf("entry %d = %q, want %q", i, text, want)
		}
	}
}

func TestMemoryStopFindsTheTestAboveTheProgram(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.unit(t, Limits{})
	const waited = `"reason":"macos_memory_pressure_critical","metrics":{"rss_mib":3072,"heavy_job_waited_sec":60}`
	writeLog(t, u,
		logLine("2026-12-20T07:00:00Z", `"mode":"enforce","dimension":"memory","comm":"clang","pid":41,"parents":[40,39],"signals":["SIGTERM"],`+waited),
		logLine("2026-12-20T07:00:00Z", `"mode":"enforce","dimension":"cpu","comm":"node","pid":51,"parents":[50],"signals":["SIGTERM"],"reason":"runaway_cpu_loop (x)","metrics":{}`),
		logLine("2026-12-20T07:00:00Z", `"mode":"dry_run","dimension":"memory","comm":"node","pid":61,"parents":[60],"signals":["SIGTERM"],`+waited),
		logLine("2026-12-20T07:00:00Z", `"mode":"enforce","dimension":"memory","comm":"node","pid":71,"parents":[70],"signals":[],`+waited),
	)
	start := time.Date(2026, 12, 20, 7, 0, 0, 500, time.UTC)
	for pid, stopped := range map[int]bool{39: true, 41: true, 50: false, 60: false, 70: false, 99: false} {
		why, err := MemoryStop(m.home, pid, start)
		must(t, err)
		if (why != "") != stopped {
			t.Errorf("process %d: %q, want stopped %t", pid, why, stopped)
		}
	}
	why, err := MemoryStop(m.home, 39, start)
	must(t, err)
	const want = "the runaway watch stopped clang (process 41): The Mac was critically short of memory, and this was the largest watched program (3 GiB). " +
		"It belonged to a heavy job, and the shortage had lasted 60 seconds."
	if why != want {
		t.Errorf("%q, want %q", why, want)
	}
	if why, err := MemoryStop(m.home, 39, start.Add(time.Minute)); err != nil || why != "" {
		t.Errorf("a stop before the test: %q, %v", why, err)
	}
	if Running(m.home, testNow) {
		t.Error("a watch that never reported counts as running")
	}
}

func TestEntriesWithoutALog(t *testing.T) {
	t.Parallel()
	entries, unreadable, err := newMac(t).unit(t, Limits{}).Entries()
	if err != nil || len(entries) != 0 || unreadable != 0 {
		t.Fatalf("entries %v, unreadable %d, %v", entries, unreadable, err)
	}
}

func TestEntriesReadOnlyTheEndOfALargeLog(t *testing.T) {
	t.Parallel()
	u := newMac(t).unit(t, Limits{})
	line := logLine("2026-12-20T07:00:00Z", `"mode":"enforce","comm":"node","pid":1,"signals":["SIGTERM"],"reason":"x","metrics":{}`)
	last := logLine("2026-12-20T08:00:00Z", `"mode":"enforce","comm":"last","pid":2,"signals":["SIGTERM"],"reason":"x","metrics":{}`)
	writeLog(t, u, append(slices.Repeat([]string{line}, 2*maxLogRead/len(line)), last)...)
	entries, unreadable, err := u.Entries()
	must(t, err)
	if unreadable != 0 {
		t.Errorf("the cut first line counts as unreadable: %d", unreadable)
	}
	if entries[0].Program != "last" || len(entries) > maxLogRead/len(line)+1 {
		t.Fatalf("%d entries, the newest from %q", len(entries), entries[0].Program)
	}
}

// Every reason that the program can give on a Mac has a sentence here.
func TestEveryMacReasonHasASentence(t *testing.T) {
	t.Parallel()
	u := newMac(t).unit(t, Limits{})
	found := 0
	reasons := regexp.MustCompile(`(?:f"|reason = ")([a-z]+_[a-z0-9_]+)(?: \(| ?")`)
	for _, m := range reasons.FindAllStringSubmatch(string(u.script), -1) {
		code := m[1]
		// These two exist only on Linux, or with the "stop" action that the
		// installed watch does not use.
		if strings.HasPrefix(code, "linux_") || code == "disk_free_space_critical" {
			continue
		}
		found++
		if why := (logRecord{Reason: code + " (x)"}).why(); strings.HasPrefix(why, "Reason given by the watch") {
			t.Errorf("reason %s has no sentence", code)
		}
	}
	if found < 11 {
		t.Fatalf("found %d reasons in the program, want at least 11", found)
	}
}
