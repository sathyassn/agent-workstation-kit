package darwin_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	demoLabel = "com.example.demo"
	demoPlist = "/Library/LaunchDaemons/com.example.demo.plist"
)

func definition(off bool) string {
	text := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>` + demoLabel + `</string>`
	if off {
		text += `<key>Disabled</key><true/>`
	}
	return text + `</dict></plist>`
}

// jobOf returns the services of a made-up Mac. An empty text is no definition.
func jobOf(t *testing.T, r platform.CommandRunner, text string) *platform.Services {
	t.Helper()
	root := t.TempDir()
	if text != "" {
		file := filepath.Join(root, demoPlist)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	host := platform.HostReader{Root: root, Runner: r, CheckTool: func(string) error { return nil }}
	s, err := darwin.NewServices(host, darwin.Daemon{Label: demoLabel, Plist: demoPlist})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func oneJob(j platformtest.Job) *platformtest.Launchctl {
	j.Plist = demoPlist
	return platformtest.NewLaunchctl(map[string]platformtest.Job{demoLabel: j})
}

func TestServicesReadWhatLaunchdSays(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		job  platformtest.Job
		text string
		want platform.ServiceState
	}{
		"nobody set it":       {platformtest.Job{Loaded: true, PID: 7}, definition(false), platform.ServiceState{Installed: true, Boot: platform.ServiceOn, Running: platform.ServiceRunning, PID: 7}},
		"off by definition":   {platformtest.Job{Off: true}, definition(true), platform.ServiceState{Installed: true, Boot: platform.ServiceOff, Running: platform.ServiceStopped}},
		"turned on":           {platformtest.Job{Off: true, Set: "enabled", Loaded: true}, definition(true), platform.ServiceState{Installed: true, Boot: platform.ServiceOn, Running: platform.ServiceRunning}},
		"turned off":          {platformtest.Job{Set: "disabled"}, definition(false), platform.ServiceState{Installed: true, Boot: platform.ServiceOff, Running: platform.ServiceStopped}},
		"earlier word for on": {platformtest.Job{Off: true, Set: "false"}, definition(true), platform.ServiceState{Installed: true, Boot: platform.ServiceOn, Running: platform.ServiceStopped}},
		"not installed":       {platformtest.Job{}, "", platform.ServiceState{Boot: platform.ServiceOff, Running: platform.ServiceStopped}},
		"file is gone":        {platformtest.Job{Loaded: true}, "", platform.ServiceState{Boot: platform.ServiceOff, Running: platform.ServiceRunning}},
	} {
		got, err := jobOf(t, oneJob(tc.job), tc.text).Look(t.Context(), demoLabel)
		if err != nil || got != tc.want {
			t.Errorf("%s: Look = %+v, %v, want %+v", name, got, err, tc.want)
		}
	}
}

func TestServicesReadABinaryDefinition(t *testing.T) {
	t.Parallel()
	jobs := oneJob(platformtest.Job{Off: true})
	r := runnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		if spec.Argv[0] == "/usr/bin/plutil" {
			if last := spec.Argv[len(spec.Argv)-1]; !strings.HasSuffix(last, demoPlist) {
				t.Errorf("plutil reads %q", last)
			}
			return platform.ExecResult{Stdout: definition(true)}, nil
		}
		return jobs.Run(ctx, spec)
	})
	got, err := jobOf(t, r, "bplist00 and more").Read(t.Context(), platform.ServiceBootKey(demoLabel))
	if err != nil || got.Value != platform.ServiceOff {
		t.Errorf("Read = %+v, %v, want off", got, err)
	}
}

type runnerFunc func(context.Context, platform.ExecSpec) (platform.ExecResult, error)

func (f runnerFunc) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

func TestServicesRefuseWhatLaunchdDoesNotSay(t *testing.T) {
	t.Parallel()
	jobs := oneJob(platformtest.Job{})
	for name, tc := range map[string]struct {
		verb string
		res  platform.ExecResult
	}{
		"print is refused":        {"print", platform.ExecResult{ExitCode: 1, Stderr: "Operation not permitted\n"}},
		"list is refused":         {"print-disabled", platform.ExecResult{ExitCode: 1}},
		"list is another text":    {"print-disabled", platform.ExecResult{Stdout: "something else\n"}},
		"list is without a word":  {"print-disabled", platform.ExecResult{}},
		"list ends with an error": {"print-disabled", platform.ExecResult{ExitCode: 5, Stdout: "disabled services = {\n}\n"}},
	} {
		s := jobOf(t, runnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if spec.Argv[1] == tc.verb {
				return tc.res, nil
			}
			return jobs.Run(ctx, spec)
		}), definition(false))
		if _, err := s.Snapshot(t.Context()); !errors.Is(err, platform.ErrProviderCommandFailed) {
			t.Errorf("%s: %v, want ErrProviderCommandFailed", name, err)
		}
	}
	if _, err := jobOf(t, jobs, "not a definition").Snapshot(t.Context()); !errors.Is(err, darwin.ErrInvalidPlist) {
		t.Errorf("damaged definition = %v, want ErrInvalidPlist", err)
	}
}

func TestServicesTurnAJobOnAndOff(t *testing.T) {
	t.Parallel()
	jobs := oneJob(platformtest.Job{Off: true, Slow: 3})
	s := jobOf(t, jobs, definition(true))
	boot, running := platform.ServiceBootKey(demoLabel), platform.ServiceRunningKey(demoLabel)
	before := jobs.State()
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// launchd refuses a job that is off, so the order of the settings matters.
	if err := s.Write(t.Context(), running, contract.State{Value: platform.ServiceRunning}); !errors.Is(err, darwin.ErrDaemonOff) {
		t.Fatalf("start of a job that is off = %v, want ErrDaemonOff", err)
	}
	for range 2 {
		if err := s.Write(t.Context(), boot, contract.State{Value: platform.ServiceOn}); err != nil {
			t.Fatal(err)
		}
		if err := s.Write(t.Context(), running, contract.State{Value: platform.ServiceRunning}); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"enable " + demoLabel, "bootstrap " + demoPlist}; !slices.Equal(jobs.Calls(), want) {
		t.Errorf("calls = %q, want %q", jobs.Calls(), want)
	}
	// bootout reports that it is still at work, and the job shows a little longer.
	if err := s.Restore(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	if got := jobs.State(); got != before {
		t.Errorf("state = %q, want %q", got, before)
	}
	calls := len(jobs.Calls())
	if err := s.Restore(t.Context(), snap); err != nil || len(jobs.Calls()) != calls {
		t.Errorf("the second restore changes something: %v, %q", err, jobs.Calls()[calls:])
	}
}

func TestServicesRefuseAWrongChange(t *testing.T) {
	t.Parallel()
	boot, running := platform.ServiceBootKey(demoLabel), platform.ServiceRunningKey(demoLabel)
	for name, tc := range map[string]struct {
		text  string
		key   contract.StateKey
		value string
		want  error
	}{
		"masked":               {definition(false), boot, platform.ServiceMasked, platform.ErrInvalidStateValue},
		"static":               {definition(false), boot, platform.ServiceStatic, platform.ErrInvalidStateValue},
		"empty":                {definition(false), running, "", platform.ErrInvalidStateValue},
		"on, not installed":    {"", boot, platform.ServiceOn, platform.ErrServiceMissing},
		"start, not installed": {"", running, platform.ServiceRunning, platform.ErrServiceMissing},
	} {
		jobs := oneJob(platformtest.Job{})
		if err := jobOf(t, jobs, tc.text).Write(t.Context(), tc.key, contract.State{Value: tc.value}); !errors.Is(err, tc.want) {
			t.Errorf("%s: Write = %v, want %v", name, err, tc.want)
		}
		if calls := jobs.Calls(); len(calls) != 0 {
			t.Errorf("%s: changed %q", name, calls)
		}
	}
	for _, path := range []string{"", "demo.plist", "/Library/../demo.plist", "/Library/a b.plist", "/Library/demo.conf"} {
		if _, err := darwin.NewServices(platform.HostReader{}, darwin.Daemon{Label: demoLabel, Plist: path}); !errors.Is(err, platform.ErrServiceName) {
			t.Errorf("definition %q = %v, want ErrServiceName", path, err)
		}
	}
}

func TestServicesNoticeALoadThatFails(t *testing.T) {
	t.Parallel()
	running := platform.ServiceRunningKey(demoLabel)
	jobs := oneJob(platformtest.Job{})
	jobs.Refuse("bootstrap " + demoPlist)
	if err := jobOf(t, jobs, definition(false)).Write(t.Context(), running, contract.State{Value: platform.ServiceRunning}); !errors.Is(err, platform.ErrProviderCommandFailed) {
		t.Errorf("refused load = %v, want ErrProviderCommandFailed", err)
	}
	// Somebody else loads the job at the same moment: it is loaded, as wanted.
	jobs = oneJob(platformtest.Job{})
	s := jobOf(t, runnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		if spec.Argv[1] == "bootstrap" {
			jobs.Set(demoLabel, platformtest.Job{Plist: demoPlist, Loaded: true})
		}
		return jobs.Run(ctx, spec)
	}), definition(false))
	if err := s.Write(t.Context(), running, contract.State{Value: platform.ServiceRunning}); err != nil {
		t.Errorf("load at the same moment = %v", err)
	}
}

func TestServicesReloadReadsTheDefinitionAgain(t *testing.T) {
	t.Parallel()
	jobs := oneJob(platformtest.Job{Loaded: true, Slow: 2})
	if err := jobOf(t, jobs, definition(false)).Reload(t.Context(), demoLabel); err != nil {
		t.Fatal(err)
	}
	if got := jobs.Job(demoLabel); !got.Loaded || got.Loads != 1 {
		t.Errorf("job = %+v, want it loaded again", got)
	}
	stopped := oneJob(platformtest.Job{})
	if err := jobOf(t, stopped, definition(false)).Reload(t.Context(), demoLabel); err != nil || len(stopped.Calls()) != 0 {
		t.Errorf("reload of a stopped job = %v, %q, want nothing", err, stopped.Calls())
	}
	// launchd could not load these again, so they stay as they are.
	for name, tc := range map[string]struct {
		job  platformtest.Job
		text string
		want error
	}{
		"off":     {platformtest.Job{Loaded: true, Set: "disabled"}, definition(false), darwin.ErrDaemonOff},
		"no file": {platformtest.Job{Loaded: true}, "", platform.ErrServiceMissing},
	} {
		jobs := oneJob(tc.job)
		if err := jobOf(t, jobs, tc.text).Reload(t.Context(), demoLabel); !errors.Is(err, tc.want) || len(jobs.Calls()) != 0 {
			t.Errorf("%s: Reload = %v, %q, want %v and no change", name, err, jobs.Calls(), tc.want)
		}
	}
}

// The real shell runs the line of RestartDaemon, with a made-up launchctl.
func TestRestartDaemonInTheRealShell(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		loaded, restart string
		want            int
		restarts        bool
	}{
		"loaded":        {"0", "0", 0, true},
		"restart fails": {"0", "1", 1, true},
		"not loaded":    {"113", "1", 0, false},
		"no answer":     {"1", "0", 1, false},
	} {
		dir := t.TempDir()
		tool, note := filepath.Join(dir, "launchctl"), filepath.Join(dir, "restarted")
		script := "#!/bin/sh\nif [ \"$1\" = print ]; then exit " + tc.loaded + "; fi\necho \"$@\" > " + note + "\nexit " + tc.restart + "\n"
		if err := os.WriteFile(tool, []byte(script), 0o700); err != nil { //nolint:gosec // the test runs it
			t.Fatal(err)
		}
		argv := darwin.RestartDaemon(demoLabel)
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
		if code != tc.want || (len(data) > 0) != tc.restarts {
			t.Errorf("%s: status %d, restart %q, want %d, %t", name, code, data, tc.want, tc.restarts)
		}
		if tc.restarts && string(data) != "kickstart -k system/"+demoLabel+"\n" {
			t.Errorf("%s: restart = %q", name, data)
		}
	}
}

func TestServicesNameTheCommandForAPerson(t *testing.T) {
	t.Parallel()
	s := jobOf(t, oneJob(platformtest.Job{}), "")
	boot, running := platform.ServiceBootKey(demoLabel), platform.ServiceRunningKey(demoLabel)
	for _, tc := range []struct {
		key         contract.StateKey
		value, want string
	}{
		{boot, platform.ServiceOn, "sudo /bin/launchctl enable system/com.example.demo"},
		{running, platform.ServiceRunning, "sudo /bin/launchctl bootstrap system " + demoPlist},
		{boot, platform.ServiceMasked, ""},
	} {
		if got := s.SetCommand(tc.key, contract.State{Value: tc.value}); got != tc.want {
			t.Errorf("SetCommand %s %q = %q, want %q", tc.key, tc.value, got, tc.want)
		}
	}
}
