package darwin_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	uaLabel = "wskit.made-up"
	uaUID   = 501
)

// uaPlist is a start file with arguments. They need no escaping here.
func uaPlist(arguments []string) ([]byte, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("<key>Label</key>\n<string>" + uaLabel + "</string>\n<key>ProgramArguments</key>\n<array>\n")
	for _, a := range arguments {
		b.WriteString("<string>" + a + "</string>\n")
	}
	b.WriteString("</array>\n</dict>\n</plist>\n")
	return []byte(b.String()), nil
}

func newUserAgent(t *testing.T) (*darwin.UserAgent, *platformtest.UserLaunchctl) {
	t.Helper()
	dir := t.TempDir()
	copies := filepath.Join(dir, "copies")
	if err := os.Mkdir(copies, 0o700); err != nil {
		t.Fatal(err)
	}
	ctl := platformtest.NewUserLaunchctl(uaUID, uaLabel)
	return &darwin.UserAgent{
		Runner: ctl, UID: uaUID, Label: uaLabel,
		Definition: filepath.Join(dir, uaLabel+".plist"), CopyDir: copies, Render: uaPlist,
		UnloadWait: time.Second, Poll: time.Millisecond,
	}, ctl
}

func writeDefinition(t *testing.T, a *darwin.UserAgent, arguments []string) {
	t.Helper()
	data, err := uaPlist(arguments)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.Definition, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUserAgentLoadsAndUnloads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, ctl := newUserAgent(t)
	key := darwin.UserAgentKey(uaLabel)
	want := []string{"/made/up/python", "-I", "/made/up/watch.py"}
	writeDefinition(t, a, want)

	if got, err := a.Read(ctx, key); err != nil || got != darwin.UserAgentAbsent() {
		t.Fatalf("state before the load = %+v, %v", got, err)
	}
	if err := a.Write(ctx, key, darwin.UserAgentLoaded(want)); err != nil {
		t.Fatal(err)
	}
	arguments, first, path := ctl.Running()
	if !slices.Equal(arguments, want) || path != a.Definition {
		t.Fatalf("running %q from %s, want %q from the definition", arguments, path, want)
	}
	job, err := a.Job(ctx)
	if err != nil || !job.Loaded || job.PID != first || !slices.Equal(job.Arguments, want) {
		t.Fatalf("job = %+v, %v; want process %d", job, err, first)
	}

	// The same state again restarts the program, because its files may differ.
	if err := a.Write(ctx, key, darwin.UserAgentLoaded(want)); err != nil {
		t.Fatal(err)
	}
	if _, second, _ := ctl.Running(); second == first {
		t.Fatal("a second write did not restart the program")
	}

	if err := a.Write(ctx, key, darwin.UserAgentAbsent()); err != nil {
		t.Fatal(err)
	}
	if arguments, _, _ := ctl.Running(); arguments != nil {
		t.Fatalf("still running %q after the unload", arguments)
	}
	// Nothing is loaded, so a second unload runs nothing.
	before := len(ctl.Changes())
	if err := a.Write(ctx, key, darwin.UserAgentAbsent()); err != nil || len(ctl.Changes()) != before {
		t.Fatalf("a second unload changed something: %v", err)
	}
}

func TestUserAgentRestorePutsTheEarlierProgramBack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, ctl := newUserAgent(t)
	key := darwin.UserAgentKey(uaLabel)
	old, updated := []string{"/made/up/old"}, []string{"/made/up/new", "--flag"}

	writeDefinition(t, a, old)
	if err := a.Write(ctx, key, darwin.UserAgentLoaded(old)); err != nil {
		t.Fatal(err)
	}
	before, err := a.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, pid, _ := ctl.Running()
	if err := a.Restore(ctx, before); err != nil {
		t.Fatal(err)
	}
	if _, now, _ := ctl.Running(); now != pid {
		t.Fatal("restoring the current state restarted the program")
	}

	// The engine restores states before files, so the definition still holds
	// the new arguments when the old ones must run again.
	writeDefinition(t, a, updated)
	if err := a.Write(ctx, key, darwin.UserAgentLoaded(updated)); err != nil {
		t.Fatal(err)
	}
	if err := a.Restore(ctx, before); err != nil {
		t.Fatal(err)
	}
	arguments, _, path := ctl.Running()
	if !slices.Equal(arguments, old) || filepath.Dir(path) != a.CopyDir {
		t.Fatalf("running %q from %s, want %q from a private copy", arguments, path, old)
	}
	after, err := a.Snapshot(ctx)
	if err != nil || string(after.Data) != string(before.Data) {
		t.Fatalf("snapshot after the restore = %s, %v; want %s", after.Data, err, before.Data)
	}
}

func TestUserAgentFailedLoadKeepsTheEarlierProgram(t *testing.T) {
	t.Parallel()
	a, ctl := newUserAgent(t)
	key := darwin.UserAgentKey(uaLabel)
	old, updated := []string{"/made/up/old"}, []string{"/made/up/new"}
	writeDefinition(t, a, old)
	if err := a.Write(t.Context(), key, darwin.UserAgentLoaded(old)); err != nil {
		t.Fatal(err)
	}
	writeDefinition(t, a, updated)
	ctl.FailBootstraps(1)
	if err := a.Write(t.Context(), key, darwin.UserAgentLoaded(updated)); !errors.Is(err, darwin.ErrUserAgent) {
		t.Fatalf("a failed load: %v", err)
	}
	if arguments, _, _ := ctl.Running(); !slices.Equal(arguments, old) {
		t.Fatalf("running %q, want the earlier %q", arguments, old)
	}
	ctl.FailBootstraps(2)
	if err := a.Write(t.Context(), key, darwin.UserAgentLoaded(updated)); err == nil || !strings.Contains(err.Error(), "the earlier agent does not run either") {
		t.Fatalf("two failed loads: %v", err)
	}
}

// After an interrupted run a person reads the saved state from its snapshot and
// gets a command for it.
func TestUserAgentSavedStateAndCommand(t *testing.T) {
	t.Parallel()
	a, _ := newUserAgent(t)
	key := darwin.UserAgentKey(uaLabel)
	const unload = "launchctl bootout gui/501/" + uaLabel
	for want, command := range map[contract.State]string{
		darwin.UserAgentAbsent():                         unload,
		darwin.UserAgentLoaded([]string{"/made/up/old"}): unload + "; launchctl bootstrap gui/501 '" + a.Definition + "'",

		{Value: "[]"}: "",
	} {
		if got := a.SetCommand(key, want); got != command {
			t.Errorf("command for %q = %q, want %q", want.Value, got, command)
		}
	}
	if got := a.SetCommand(darwin.UserAgentKey("wskit.other"), darwin.UserAgentAbsent()); got != "" {
		t.Errorf("command for another agent = %q", got)
	}
	s, err := a.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	saved, err := a.SavedValues(s.Data)
	if err != nil || len(saved) != 1 || saved[key] != darwin.UserAgentAbsent().Value {
		t.Fatalf("saved values = %v, %v", saved, err)
	}
	if _, err := a.SavedValues([]byte(`x`)); !errors.Is(err, platform.ErrCorruptSnapshot) {
		t.Fatalf("a damaged snapshot: %v", err)
	}
}

func TestUserAgentRestoreRefusesForeignSnapshots(t *testing.T) {
	t.Parallel()
	a, ctl := newUserAgent(t)
	for name, tc := range map[string]struct {
		snapshot contract.Snapshot
		want     error
	}{
		"other provider": {contract.Snapshot{Provider: contract.ProviderPackages, Data: []byte(`{}`)}, platform.ErrSnapshotProviderMismatch},
		"not JSON":       {contract.Snapshot{Provider: contract.ProviderLaunchd, Data: []byte(`x`)}, platform.ErrCorruptSnapshot},
		"other label":    {contract.Snapshot{Provider: contract.ProviderLaunchd, Data: []byte(`{"version":1,"label":"wskit.other","state":"not loaded"}`)}, platform.ErrCorruptSnapshot},
		"other version":  {contract.Snapshot{Provider: contract.ProviderLaunchd, Data: []byte(`{"version":2,"label":"` + uaLabel + `","state":"not loaded"}`)}, platform.ErrCorruptSnapshot},
	} {
		if err := a.Restore(t.Context(), tc.snapshot); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if n := len(ctl.Changes()); n != 0 {
		t.Fatalf("%d changes for refused snapshots", n)
	}
}

func TestUserAgentWithoutDesktopSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a, ctl := newUserAgent(t)
	ctl.SetSignedOut(true)
	if in, err := a.SignedIn(ctx); err != nil || in {
		t.Fatalf("signed in = %t, %v", in, err)
	}
	if job, err := a.Job(ctx); err != nil || job.Loaded {
		t.Fatalf("job = %+v, %v; want nothing loaded", job, err)
	}
	if err := a.Write(ctx, darwin.UserAgentKey(uaLabel), darwin.UserAgentLoaded([]string{"/made/up/x"})); !errors.Is(err, darwin.ErrUserAgent) {
		t.Fatalf("load without a session: %v", err)
	}
}

func TestUserAgentDisabled(t *testing.T) {
	t.Parallel()
	for state, want := range map[string]bool{
		"disabled": true, "true": true, "enabled": false, "false": false,
	} {
		a, _ := newUserAgent(t)
		a.Runner = textAnswer("disabled services = {\n\t\t\"wskit.made-up-too\" => disabled\n\t\t\"" + uaLabel + "\" => " + state + "\n\t}\n")
		if got, err := a.Disabled(t.Context()); err != nil || got != want {
			t.Errorf("%s: disabled = %t, %v; want %t", state, got, err, want)
		}
	}
	a, _ := newUserAgent(t)
	a.Runner = textAnswer("disabled services = {\n\t}\n")
	if got, err := a.Disabled(t.Context()); err != nil || got {
		t.Errorf("an agent that is not listed: disabled = %t, %v", got, err)
	}
}

// textAnswer replies to every command with one text.
type textAnswer string

func (a textAnswer) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult{Stdout: string(a)}, nil
}

func TestUserAgentRefusesUnknownPrintText(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"no arguments":    "gui/501/wskit.made-up = {\n\tpid = 12\n}\n",
		"empty arguments": "x = {\n\targuments = {\n\t}\n}\n",
		"cut off":         "x = {\n\targuments = {\n\t\t/made/up/x\n",
	} {
		a, _ := newUserAgent(t)
		a.Runner = textAnswer(text)
		if job, err := a.Job(t.Context()); !errors.Is(err, darwin.ErrUserAgent) {
			t.Errorf("%s: job = %+v, %v; want an error", name, job, err)
		}
	}
}

func TestUserAgentRefusesBadRequests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	key := darwin.UserAgentKey(uaLabel)
	a, ctl := newUserAgent(t)
	if _, err := a.Read(ctx, "launchd.other"); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Errorf("other key: %v", err)
	}
	for _, value := range []string{"", "x", "[]", `["relative/path"]`} {
		if err := a.Write(ctx, key, contract.State{Value: value}); !errors.Is(err, platform.ErrInvalidStateValue) {
			t.Errorf("value %q: %v", value, err)
		}
	}
	for _, label := range []string{"", "com.example.x", "wskit.", "wskit.a/b"} {
		bad := *a
		bad.Label = label
		if _, err := bad.Job(ctx); !errors.Is(err, darwin.ErrUserAgent) {
			t.Errorf("label %q: %v", label, err)
		}
	}
	root := *a
	root.UID = 0
	if _, err := root.Job(ctx); !errors.Is(err, darwin.ErrUserAgent) {
		t.Errorf("root: %v", err)
	}
	if n := len(ctl.Changes()); n != 0 {
		t.Fatalf("%d changes for refused requests", n)
	}
}

func TestUserAgentReportsAFailedLoad(t *testing.T) {
	t.Parallel()
	a, ctl := newUserAgent(t)
	want := []string{"/made/up/x"}
	writeDefinition(t, a, want)
	ctl.FailBootstraps(1)
	err := a.Write(t.Context(), darwin.UserAgentKey(uaLabel), darwin.UserAgentLoaded(want))
	if !errors.Is(err, darwin.ErrUserAgent) || !strings.Contains(err.Error(), "Input/output error") {
		t.Fatalf("failed load: %v", err)
	}
}

// statusAnswer ends every command with one status, as a launchctl that ran out of
// time does.
type statusAnswer int

func (s statusAnswer) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult{ExitCode: int(s), Stderr: "Terminated"}, nil
}

// Only the statuses of launchd for a job or a domain that is not there mean that the
// agent is gone. Any other one is an error, so nobody reads a running agent as stopped.
func TestJobTimeoutIsNotAbsence(t *testing.T) {
	t.Parallel()
	for status, gone := range map[int]bool{143: false, 1: false, 5: false, 125: true, 112: true} {
		a, _ := newUserAgent(t)
		a.Runner = statusAnswer(status)
		job, err := a.Job(t.Context())
		if gone && (err != nil || job.Loaded) {
			t.Errorf("status %d: job = %+v, %v, want none", status, job, err)
		}
		if !gone && !errors.Is(err, darwin.ErrUserAgent) {
			t.Errorf("status %d: job = %+v, %v, want an error", status, job, err)
		}
		if _, err := a.SignedIn(t.Context()); (err == nil) != gone {
			t.Errorf("status %d: signed in: %v", status, err)
		}
	}
}
