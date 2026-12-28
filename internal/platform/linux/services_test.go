package linux_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	sshUnit   = "ssh.service"
	sshSocket = "ssh.socket"
)

func unitsOf(t *testing.T, r platform.CommandRunner, names ...string) *platform.Services {
	t.Helper()
	s, err := linux.NewServices(platform.HostReader{Runner: r, CheckTool: func(string) error { return nil }}, names...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readService(t *testing.T, s *platform.Services, key contract.StateKey) string {
	t.Helper()
	got, err := s.Read(t.Context(), key)
	if err != nil {
		t.Fatalf("Read %s: %v", key, err)
	}
	return got.Value
}

func TestServicesReadTheWordsOfSystemd(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		unit          platformtest.Unit
		boot, running string
	}{
		"on and running":     {platformtest.Unit{File: "enabled", Active: "active"}, platform.ServiceOn, platform.ServiceRunning},
		"off":                {platformtest.Unit{File: "disabled"}, platform.ServiceOff, platform.ServiceStopped},
		"masked":             {platformtest.Unit{File: "masked"}, platform.ServiceMasked, platform.ServiceStopped},
		"masked and running": {platformtest.Unit{File: "masked", Active: "active"}, platform.ServiceMasked, platform.ServiceRunning},
		"static":             {platformtest.Unit{File: "static"}, platform.ServiceStatic, platform.ServiceStopped},
		"only starts others": {platformtest.Unit{File: "indirect"}, platform.ServiceStatic, platform.ServiceStopped},
		"not installed":      {platformtest.Unit{}, platform.ServiceOff, platform.ServiceStopped},
		"failed":             {platformtest.Unit{File: "enabled", Active: "failed"}, platform.ServiceOn, platform.ServiceStopped},
		"starts":             {platformtest.Unit{File: "enabled", Active: "activating", Sub: "start-pre"}, platform.ServiceOn, platform.ServiceRunning},
		"ends at once":       {platformtest.Unit{File: "enabled", Active: "activating", Sub: "auto-restart"}, platform.ServiceOn, platform.ServiceStopped},
		"reads its files":    {platformtest.Unit{File: "enabled", Active: "reloading"}, platform.ServiceOn, platform.ServiceRunning},
	} {
		s := unitsOf(t, platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: tc.unit}), sshUnit)
		if got := readService(t, s, platform.ServiceBootKey(sshUnit)); got != tc.boot {
			t.Errorf("%s: boot = %q, want %q", name, got, tc.boot)
		}
		if got := readService(t, s, platform.ServiceRunningKey(sshUnit)); got != tc.running {
			t.Errorf("%s: running = %q, want %q", name, got, tc.running)
		}
	}
}

func TestServicesRefuseWhatSystemdDoesNotSay(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"nothing":    "",
		"other text": "something else\n",
		"no file":    "LoadState=loaded\nActiveState=active\n",
		"no state":   "LoadState=loaded\nUnitFileState=enabled\n",
	} {
		s := unitsOf(t, platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{Stdout: text}, nil
		}), sshUnit)
		if _, err := s.Read(t.Context(), platform.ServiceRunningKey(sshUnit)); !errors.Is(err, platform.ErrProviderCommandFailed) {
			t.Errorf("%s: Read = %v, want ErrProviderCommandFailed", name, err)
		}
	}
	s := unitsOf(t, platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
		return platform.ExecResult{ExitCode: 1, Stderr: "System has not been booted with systemd\n"}, nil
	}), sshUnit)
	if _, err := s.Read(t.Context(), platform.ServiceBootKey(sshUnit)); err == nil || !strings.Contains(err.Error(), "not been booted") {
		t.Errorf("Read without systemd = %v, want its reason", err)
	}
}

// A state that no write can bring back stops the preview, and the snapshot still
// tells whether somebody changed it.
func TestServicesRefuseAStateTheyCannotPutBack(t *testing.T) {
	t.Parallel()
	for _, word := range []string{"enabled-runtime", "masked-runtime", "linked", "alias", "generated", "transient"} {
		tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: {File: word, Active: "active"}})
		s := unitsOf(t, tool, sshUnit)
		boot := platform.ServiceBootKey(sshUnit)
		if _, err := s.Read(t.Context(), boot); !errors.Is(err, platform.ErrServiceState) {
			t.Errorf("%s: Read = %v, want ErrServiceState", word, err)
		}
		if err := s.Write(t.Context(), boot, contract.State{Value: platform.ServiceOff}); !errors.Is(err, platform.ErrServiceState) {
			t.Errorf("%s: Write = %v, want ErrServiceState", word, err)
		}
		if got := readService(t, s, platform.ServiceRunningKey(sshUnit)); got != platform.ServiceRunning {
			t.Errorf("%s: running = %q", word, got)
		}
		snap, err := s.Snapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Restore(t.Context(), snap); err != nil {
			t.Errorf("%s: Restore of an unchanged unit = %v", word, err)
		}
		tool.Set(sshUnit, platformtest.Unit{File: "disabled", Active: "active"})
		if err := s.Restore(t.Context(), snap); !errors.Is(err, platform.ErrServiceState) {
			t.Errorf("%s: Restore of a changed unit = %v, want ErrServiceState", word, err)
		}
	}
}

func TestServicesWriteEachChange(t *testing.T) {
	t.Parallel()
	boot, running := platform.ServiceBootKey(sshUnit), platform.ServiceRunningKey(sshUnit)
	for name, tc := range map[string]struct {
		before platformtest.Unit
		key    contract.StateKey
		value  string
		calls  []string
	}{
		"on":                 {platformtest.Unit{File: "disabled"}, boot, platform.ServiceOn, []string{"enable ssh.service"}},
		"on already":         {platformtest.Unit{File: "enabled"}, boot, platform.ServiceOn, nil},
		"off":                {platformtest.Unit{File: "enabled"}, boot, platform.ServiceOff, []string{"disable ssh.service"}},
		"masked":             {platformtest.Unit{File: "enabled"}, boot, platform.ServiceMasked, []string{"mask ssh.service"}},
		"masked before":      {platformtest.Unit{}, boot, platform.ServiceMasked, []string{"mask ssh.service"}},
		"off, not installed": {platformtest.Unit{}, boot, platform.ServiceOff, nil},
		"running":            {platformtest.Unit{File: "disabled"}, running, platform.ServiceRunning, []string{"start ssh.service"}},
		"stopped":            {platformtest.Unit{File: "enabled", Active: "active"}, running, platform.ServiceStopped, []string{"stop ssh.service"}},
	} {
		tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: tc.before})
		s := unitsOf(t, tool, sshUnit)
		if err := s.Write(t.Context(), tc.key, contract.State{Value: tc.value}); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := readService(t, s, tc.key); got != tc.value {
			t.Errorf("%s: value = %q, want %q", name, got, tc.value)
		}
		if got := tool.Calls(); !slices.Equal(got, tc.calls) {
			t.Errorf("%s: calls = %q, want %q", name, got, tc.calls)
		}
	}
}

// What stood below a mask appears again, and is changed when it is not wanted.
func TestServicesUnmaskAndThenSwitch(t *testing.T) {
	t.Parallel()
	boot := platform.ServiceBootKey(sshUnit)
	for _, tc := range []struct {
		below, want string
		calls       []string
	}{
		{"enabled", platform.ServiceOn, []string{"mask ssh.service", "unmask ssh.service"}},
		{"enabled", platform.ServiceOff, []string{"mask ssh.service", "unmask ssh.service", "disable ssh.service"}},
		{"disabled", platform.ServiceOn, []string{"mask ssh.service", "unmask ssh.service", "enable ssh.service"}},
		{"static", platform.ServiceStatic, []string{"mask ssh.service", "unmask ssh.service"}},
	} {
		tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: {File: tc.below}})
		s := unitsOf(t, tool, sshUnit)
		for _, value := range []string{platform.ServiceMasked, tc.want} {
			if err := s.Write(t.Context(), boot, contract.State{Value: value}); err != nil {
				t.Fatalf("%s to %s: %v", tc.below, value, err)
			}
		}
		if got := tool.Calls(); !slices.Equal(got, tc.calls) {
			t.Errorf("%s to %s: calls = %q, want %q", tc.below, tc.want, got, tc.calls)
		}
	}
}

// TestServicesCutAroundTheMask: the note says "masked" before the mask goes. A cut
// between the steps leaves a state that the recovery counts as the kit's own, and the
// take-back, a write of "masked", puts back the mask over the state that was below it.
func TestServicesCutAroundTheMask(t *testing.T) {
	t.Parallel()
	boot := platform.ServiceBootKey(sshUnit)
	write := func(s *platform.Services, value string) error {
		return s.Write(t.Context(), boot, contract.State{Value: value})
	}
	for name, tc := range map[string]struct {
		below, want string
		// die is the number of changes after which the machine goes away.
		die int
		// left is the state that the cut leaves, and note the note then.
		left, note string
	}{
		"before the switch, enabled below":  {"enabled", platform.ServiceOff, 1, platform.ServiceOn, platform.ServiceMasked},
		"before the switch, disabled below": {"disabled", platform.ServiceOn, 1, platform.ServiceOff, platform.ServiceMasked},
		"after the switch":                  {"enabled", platform.ServiceOff, 2, platform.ServiceOff, platform.ServiceOn},
	} {
		tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: {File: "masked", Under: tc.below}})
		s := unitsOf(t, tool, sshUnit)
		tool.DieAfter(tc.die)
		if err := write(s, tc.want); err == nil {
			t.Fatalf("%s: the write went through the cut", name)
		}
		tool.DieAfter(0)
		state, err := s.Read(t.Context(), boot)
		if err != nil || state.Value != tc.left || tool.Note(sshUnit) != tc.note {
			t.Fatalf("%s: the cut left %q (%v) and the note %q, want %q and %q", name, state.Value, err, tool.Note(sshUnit), tc.left, tc.note)
		}
		if tc.left != tc.want && !slices.Contains(s.IntermediateStates(boot, platform.ServiceMasked, tc.want), tc.left) {
			t.Errorf("%s: %q is not a state between masked and %s", name, tc.left, tc.want)
		}
		if err := write(s, platform.ServiceMasked); err != nil {
			t.Fatalf("%s: take-back: %v", name, err)
		}
		if u := tool.Unit(sshUnit); u.File != "masked" || u.Under != tc.below || tool.Note(sshUnit) != "" {
			t.Errorf("%s: after the take-back the unit is %+v with the note %q, want masked over %s", name, u, tool.Note(sshUnit), tc.below)
		}
	}
	// The undo is cut between the switch back and the mask.
	tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: {File: "masked", Under: "disabled"}})
	s := unitsOf(t, tool, sshUnit)
	if err := write(s, platform.ServiceOn); err != nil {
		t.Fatal(err)
	}
	tool.DieAfter(len(tool.Calls()) + 1)
	if err := write(s, platform.ServiceMasked); err == nil {
		t.Fatal("the undo went through the cut")
	}
	tool.DieAfter(0)
	if u := tool.Unit(sshUnit); u.File != "disabled" || !slices.Contains(s.IntermediateStates(boot, platform.ServiceOn, platform.ServiceMasked), platform.ServiceOff) {
		t.Fatalf("the cut of the undo left %+v, or off is not a state between", u)
	}
	if err := write(s, platform.ServiceMasked); err != nil {
		t.Fatal(err)
	}
	if u := tool.Unit(sshUnit); u.File != "masked" || u.Under != "disabled" || tool.Note(sshUnit) != "" {
		t.Errorf("after the undo again the unit is %+v with the note %q", u, tool.Note(sshUnit))
	}
	// Whether a unit runs now takes one step and has no state between.
	if got := s.IntermediateStates(platform.ServiceRunningKey(sshUnit), platform.ServiceStopped, platform.ServiceRunning); got != nil {
		t.Errorf("running has states between: %q", got)
	}
}

func TestServicesRefuseAWrongChange(t *testing.T) {
	t.Parallel()
	boot, running := platform.ServiceBootKey(sshUnit), platform.ServiceRunningKey(sshUnit)
	for name, tc := range map[string]struct {
		before platformtest.Unit
		key    contract.StateKey
		value  string
		want   error
	}{
		"empty value":          {platformtest.Unit{File: "enabled"}, boot, "", platform.ErrInvalidStateValue},
		"word of systemd":      {platformtest.Unit{File: "enabled"}, boot, "enabled", platform.ErrInvalidStateValue},
		"running as boot":      {platformtest.Unit{File: "enabled"}, boot, platform.ServiceRunning, platform.ErrInvalidStateValue},
		"on as running":        {platformtest.Unit{File: "enabled"}, running, platform.ServiceOn, platform.ErrInvalidStateValue},
		"another unit":         {platformtest.Unit{File: "enabled"}, platform.ServiceBootKey("cron.service"), platform.ServiceOn, platform.ErrStateKeyNotFound},
		"no kind":              {platformtest.Unit{File: "enabled"}, sshUnit, platform.ServiceOn, platform.ErrStateKeyNotFound},
		"on, not installed":    {platformtest.Unit{}, boot, platform.ServiceOn, platform.ErrServiceMissing},
		"start, not installed": {platformtest.Unit{}, running, platform.ServiceRunning, platform.ErrServiceMissing},
		"static on":            {platformtest.Unit{File: "static"}, boot, platform.ServiceOn, platform.ErrServiceState},
		"on to static":         {platformtest.Unit{File: "enabled"}, boot, platform.ServiceStatic, platform.ErrServiceState},
	} {
		tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: tc.before})
		if err := unitsOf(t, tool, sshUnit).Write(t.Context(), tc.key, contract.State{Value: tc.value}); !errors.Is(err, tc.want) {
			t.Errorf("%s: Write = %v, want %v", name, err, tc.want)
		}
		if calls := tool.Calls(); len(calls) != 0 {
			t.Errorf("%s: changed %q", name, calls)
		}
	}
	for _, name := range []string{"", "-rf", "a b.service", "../x.service", "a*.service"} {
		if _, err := linux.NewServices(platform.HostReader{}, name); !errors.Is(err, platform.ErrServiceName) {
			t.Errorf("name %q = %v, want ErrServiceName", name, err)
		}
	}
	if _, err := linux.NewServices(platform.HostReader{}, sshUnit, sshUnit); !errors.Is(err, platform.ErrServiceName) {
		t.Errorf("a unit twice = %v, want ErrServiceName", err)
	}
	if _, err := linux.NewServices(platform.HostReader{}); !errors.Is(err, platform.ErrServiceName) {
		t.Errorf("no unit = %v, want ErrServiceName", err)
	}
}

// Only the next look counts, not the status of the tool.
func TestServicesNoticeAChangeWithoutEffect(t *testing.T) {
	t.Parallel()
	tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: {File: "enabled"}})
	tool.Ignore("start " + sshUnit)
	tool.Refuse("mask " + sshUnit)
	s := unitsOf(t, tool, sshUnit)
	if err := s.Write(t.Context(), platform.ServiceRunningKey(sshUnit), contract.State{Value: platform.ServiceRunning}); !errors.Is(err, platform.ErrServiceNotChanged) {
		t.Errorf("start without effect = %v, want ErrServiceNotChanged", err)
	}
	if err := s.Write(t.Context(), platform.ServiceBootKey(sshUnit), contract.State{Value: platform.ServiceMasked}); !errors.Is(err, platform.ErrProviderCommandFailed) {
		t.Errorf("refused mask = %v, want ErrProviderCommandFailed", err)
	}
}

// Below the mask stands something that cannot be switched, or the switch fails:
// the mask comes back.
func TestServicesKeepTheMaskWhenTheSwitchFails(t *testing.T) {
	t.Parallel()
	for name, below := range map[string]string{"refused": "disabled", "static": "static", "not installed": ""} {
		tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: {File: "masked", Under: below}})
		tool.Refuse("enable " + sshUnit)
		s := unitsOf(t, tool, sshUnit)
		if err := s.Write(t.Context(), platform.ServiceBootKey(sshUnit), contract.State{Value: platform.ServiceOn}); err == nil {
			t.Errorf("%s: Write succeeded", name)
		}
		if got := tool.Unit(sshUnit); got.File != "masked" {
			t.Errorf("%s: the unit is %+v, want it masked again", name, got)
		}
	}
}

func TestServicesRestoreFromAnyState(t *testing.T) {
	t.Parallel()
	// The socket cannot start while the service runs, and a masked unit cannot
	// start at all: the order of the steps matters.
	befores := []map[string]platformtest.Unit{
		{sshSocket: {File: "enabled", Active: "active"}, sshUnit: {File: "disabled"}},
		{sshSocket: {File: "disabled"}, sshUnit: {File: "enabled", Active: "active"}},
		{sshSocket: {File: "masked", Under: "enabled"}, sshUnit: {File: "enabled", Active: "active"}},
		{sshSocket: {File: "disabled"}, sshUnit: {File: "masked", Under: "disabled", Active: "active"}},
	}
	for i, before := range befores {
		for j, after := range befores {
			tool := platformtest.NewSystemctl(before)
			s := unitsOf(t, tool, sshSocket, sshUnit)
			state := tool.State()
			snap, err := s.Snapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for name, u := range after {
				tool.Set(name, u)
			}
			// A masked unit that must run cannot be started without its mask.
			if i == 3 && j != 3 {
				tool.Set(sshUnit, platformtest.Unit{File: "disabled"})
			}
			if err := s.Restore(t.Context(), snap); err != nil {
				t.Errorf("%d to %d: Restore: %v", j, i, err)
			}
			if got := tool.State(); got != state {
				t.Errorf("%d to %d: state = %q, want %q", j, i, got, state)
			}
			calls := len(tool.Calls())
			if err := s.Restore(t.Context(), snap); err != nil || len(tool.Calls()) != calls {
				t.Errorf("%d to %d: the second restore changes something: %v, %q", j, i, err, tool.Calls()[calls:])
			}
		}
	}
}

// One unit that cannot go back does not keep the others from it.
func TestServicesRestoreGoesOnAfterAFailure(t *testing.T) {
	t.Parallel()
	tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshSocket: {File: "enabled"}, sshUnit: {File: "enabled", Active: "active"}})
	s := unitsOf(t, tool, sshSocket, sshUnit)
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tool.Set(sshSocket, platformtest.Unit{File: "disabled"})
	tool.Set(sshUnit, platformtest.Unit{File: "disabled"})
	tool.Refuse("enable " + sshSocket)
	if err := s.Restore(t.Context(), snap); !errors.Is(err, platform.ErrProviderCommandFailed) {
		t.Errorf("Restore = %v, want ErrProviderCommandFailed", err)
	}
	if got := tool.Unit(sshUnit); got.File != "enabled" || got.Active != "active" {
		t.Errorf("the other unit = %+v, want it back", got)
	}
}

func TestServicesSnapshotIsChecked(t *testing.T) {
	t.Parallel()
	tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: {File: "enabled", Active: "active"}})
	s := unitsOf(t, tool, sshUnit)
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	values, err := s.SavedValues(snap.Data)
	if err != nil || values[platform.ServiceBootKey(sshUnit)] != platform.ServiceOn || values[platform.ServiceRunningKey(sshUnit)] != platform.ServiceRunning {
		t.Errorf("SavedValues = %v, %v", values, err)
	}
	for name, text := range map[string]string{
		"empty":        ``,
		"version":      `{"version":2,"services":[]}`,
		"more":         `{"version":1,"services":[],"other":1}`,
		"another unit": `{"version":1,"services":[{"name":"cron.service","boot":"on","running":"running"}]}`,
		"twice":        `{"version":1,"services":[{"name":"ssh.service","boot":"on","running":"running"},{"name":"ssh.service","boot":"off","running":"stopped"}]}`,
		"no value":     `{"version":1,"services":[{"name":"ssh.service","boot":"","running":"running"}]}`,
		"other value":  `{"version":1,"services":[{"name":"ssh.service","boot":"on","running":"perhaps"}]}`,
	} {
		if err := s.Restore(t.Context(), contract.Snapshot{Provider: s.Name(), Data: []byte(text)}); !errors.Is(err, platform.ErrCorruptSnapshot) {
			t.Errorf("%s: Restore = %v, want ErrCorruptSnapshot", name, err)
		}
	}
	snap.Provider = contract.ProviderLaunchd
	if err := s.Restore(t.Context(), snap); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Errorf("Restore of another provider = %v, want ErrSnapshotProviderMismatch", err)
	}
	if calls := tool.Calls(); len(calls) != 0 {
		t.Errorf("changed %q", calls)
	}
}

// Inside a run of the engine every command belongs to the run.
func TestServicesUseTheRunnerOfTheEngine(t *testing.T) {
	t.Parallel()
	outside := platformtest.NewSystemctl(nil)
	inside := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: {File: "disabled"}})
	s := unitsOf(t, outside, sshUnit)
	ctx := platform.WithCommandRunner(t.Context(), inside)
	if err := s.Write(ctx, platform.ServiceBootKey(sshUnit), contract.State{Value: platform.ServiceOn}); err != nil {
		t.Fatal(err)
	}
	if inside.Unit(sshUnit).File != "enabled" || len(outside.Calls()) != 0 {
		t.Errorf("inside = %q, outside = %q", inside.Calls(), outside.Calls())
	}
}

func TestServicesReloadOnlyWhatRuns(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		unit platformtest.Unit
		want int
	}{
		"running":       {platformtest.Unit{File: "enabled", Active: "active"}, 1},
		"stopped":       {platformtest.Unit{File: "enabled"}, 0},
		"masked":        {platformtest.Unit{File: "masked"}, 0},
		"not installed": {platformtest.Unit{}, 0},
	} {
		tool := platformtest.NewSystemctl(map[string]platformtest.Unit{sshUnit: tc.unit})
		if err := unitsOf(t, tool, sshUnit).Reload(t.Context(), sshUnit); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := tool.Unit(sshUnit).Reloads; got != tc.want {
			t.Errorf("%s: reloads = %d, want %d", name, got, tc.want)
		}
	}
}

// The real shell runs the line of ReloadService, with a made-up systemctl.
func TestReloadServiceInTheRealShell(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		active, reload string
		want           int
		reloads        bool
	}{
		"running":       {"0", "0", 0, true},
		"reload fails":  {"0", "1", 1, true},
		"stopped":       {"3", "1", 0, false},
		"not installed": {"4", "1", 0, false},
		"no answer":     {"1", "0", 1, false},
	} {
		dir := t.TempDir()
		tool, note := filepath.Join(dir, "systemctl"), filepath.Join(dir, "reloaded")
		script := "#!/bin/sh\nif [ \"$1\" = is-active ]; then exit " + tc.active + "; fi\necho \"$@\" > " + note + "\nexit " + tc.reload + "\n"
		if err := os.WriteFile(tool, []byte(script), 0o700); err != nil { //nolint:gosec // the test runs it
			t.Fatal(err)
		}
		argv := linux.ReloadService(sshUnit)
		argv[4] = tool
		err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).Run() //nolint:gosec // a fixed line of the package
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(note) //nolint:gosec // below the test's own folder
		if code != tc.want || (len(data) > 0) != tc.reloads {
			t.Errorf("%s: status %d, reload %q, want %d, %t", name, code, data, tc.want, tc.reloads)
		}
		if tc.reloads && string(data) != "--no-ask-password try-reload-or-restart ssh.service\n" {
			t.Errorf("%s: reload = %q", name, data)
		}
	}
}

func TestServicesNameTheCommandForAPerson(t *testing.T) {
	t.Parallel()
	s := unitsOf(t, platformtest.NewSystemctl(nil), sshUnit)
	boot, running := platform.ServiceBootKey(sshUnit), platform.ServiceRunningKey(sshUnit)
	for _, tc := range []struct {
		key         contract.StateKey
		value, want string
	}{
		{boot, platform.ServiceOn, "sudo /usr/bin/systemctl unmask ssh.service && sudo /usr/bin/systemctl enable ssh.service"},
		{boot, platform.ServiceMasked, "sudo /usr/bin/systemctl mask ssh.service"},
		{running, platform.ServiceStopped, "sudo /usr/bin/systemctl stop ssh.service"},
		{running, platform.ServiceOn, ""},
		{boot, "ssh.service; reboot", ""},
		{"other", platform.ServiceOn, ""},
	} {
		if got := s.SetCommand(tc.key, contract.State{Value: tc.value}); got != tc.want {
			t.Errorf("SetCommand %s %q = %q, want %q", tc.key, tc.value, got, tc.want)
		}
	}
}
