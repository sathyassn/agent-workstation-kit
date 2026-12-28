package sysjob

import (
	"bufio"
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
)

const (
	jobDir    = "/var/lib/kit/safety-timer"
	installed = "/opt/kit/bin/wskit"
)

// lab is a made-up machine with systemd or launchd. Its files are real files in a
// temporary folder.
type lab struct {
	root string
	job  *Job
	// refuse makes a change of the system fail.
	refuse func(change string)
	calls  func() []string
	// runs says whether the job of run-1 runs now and at the next start.
	runs func() bool
}

func (l *lab) files(t *testing.T) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(l.root, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, strings.TrimPrefix(path, l.root))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func newLab(t *testing.T, dir string) (*lab, Options, platform.HostReader) {
	t.Helper()
	l := &lab{root: t.TempDir()}
	for _, d := range []string{jobDir, dir} {
		if err := os.MkdirAll(filepath.Join(l.root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	program := filepath.Join(t.TempDir(), "wskit")
	if err := os.WriteFile(program, []byte("the program\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := platform.HostReader{Root: l.root, Owner: func(string) int { return 0 }, CheckTool: func(string) error { return nil }}
	return l, Options{Dir: jobDir, Program: program, Installed: installed}, host
}

// systemdRunner lets the stand-in know the unit files that are there, as systemd
// does when it reads them again.
type systemdRunner struct {
	*platformtest.Systemctl

	folder string
}

func (r systemdRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	res, err := r.Systemctl.Run(ctx, spec)
	if err == nil && res.ExitCode == 0 && spec.Argv[len(spec.Argv)-1] == "daemon-reload" {
		for _, name := range []string{"wskit-safety-timer-run-1.timer", "wskit-safety-timer-run-2.timer"} {
			u := r.Unit(name)
			_, statErr := os.Lstat(filepath.Join(r.folder, name))
			switch {
			case statErr != nil:
				u.File = ""
			case u.File == "":
				u.File = "disabled"
			}
			r.Set(name, u)
		}
	}
	return res, err
}

func systemdLab(t *testing.T) *lab {
	t.Helper()
	l, o, host := newLab(t, systemdFolder)
	tool := platformtest.NewSystemctl(nil)
	host.Runner = systemdRunner{tool, filepath.Join(l.root, systemdFolder)}
	o.Host = host
	job, err := NewSystemd(o)
	if err != nil {
		t.Fatal(err)
	}
	l.job, l.refuse, l.calls = job, tool.Refuse, tool.Calls
	l.runs = func() bool {
		u := tool.Unit("wskit-safety-timer-run-1.timer")
		return u.File == "enabled" && u.Active == "active"
	}
	return l
}

func launchdLab(t *testing.T) *lab {
	t.Helper()
	l, o, host := newLab(t, launchdFolder)
	const label = launchdPrefix + "run-1"
	tool := platformtest.NewLaunchctl(map[string]platformtest.Job{
		label: {Plist: launchdFolder + "/" + label + ".plist"},
	})
	host.Runner = tool
	o.Host = host
	job, err := NewLaunchd(o)
	if err != nil {
		t.Fatal(err)
	}
	l.job, l.refuse, l.calls = job, tool.Refuse, tool.Calls
	l.runs = func() bool { return tool.Job(label).Loaded }
	return l
}

func labs() map[string]func(*testing.T) *lab {
	return map[string]func(*testing.T) *lab{"systemd": systemdLab, "launchd": launchdLab}
}

func runOne() safetytimer.Guard {
	return safetytimer.Guard{Run: "run-1", Executor: platform.ProcessIdentity{BootID: "b", PID: 7, StartTime: "9"}}
}

func TestTheJobFromInstallToRemove(t *testing.T) {
	t.Parallel()
	for name, open := range labs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, ctx := open(t), t.Context()
			if g, err := l.job.Installed(ctx); err != nil || g != (safetytimer.Guard{}) {
				t.Fatalf("Installed before = %+v, %v", g, err)
			}
			for range 2 { // a second call finishes one that was cut off
				if err := l.job.Install(ctx, runOne()); err != nil {
					t.Fatal(err)
				}
			}
			if g, err := l.job.Installed(ctx); err != nil || g != runOne() || !l.runs() {
				t.Fatalf("Installed = %+v, %v, runs %t", g, err, l.runs())
			}
			data, err := os.ReadFile(filepath.Join(l.root, jobDir, "wskit-run-1")) //nolint:gosec // below the test's own folder
			if err != nil || string(data) != "the program\n" {
				t.Errorf("the copy = %q, %v", data, err)
			}
			there := l.files(t)
			other := runOne()
			other.Run = "run-2"
			if err := l.job.Install(ctx, other); !errors.Is(err, ErrBusy) {
				t.Errorf("a second job = %v, want ErrBusy", err)
			}
			if err := l.job.Remove(ctx, other.Run); err != nil {
				t.Errorf("remove the job of another run: %v", err)
			}
			if now := l.files(t); !slices.Equal(now, there) || !l.runs() {
				t.Errorf("another run changed the job: %q, was %q, runs %t", now, there, l.runs())
			}
			for range 2 {
				if err := l.job.Remove(ctx, "run-1"); err != nil {
					t.Fatal(err)
				}
			}
			if now := l.files(t); len(now) != 0 || l.runs() {
				t.Errorf("after Remove: files %q, runs %t", now, l.runs())
			}
		})
	}
}

// Every change of the system fails once. Install reports it, and Remove cleans up.
func TestAJobThatDoesNotStart(t *testing.T) {
	t.Parallel()
	for name, open := range labs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			good := open(t)
			if err := good.job.Install(t.Context(), runOne()); err != nil {
				t.Fatal(err)
			}
			for _, change := range slices.Compact(good.calls()) {
				l := open(t)
				l.refuse(change)
				if err := l.job.Install(t.Context(), runOne()); !errors.Is(err, ErrNotStarted) {
					t.Errorf("%q fails: Install = %v, want ErrNotStarted", change, err)
				}
				if change == "daemon-reload" {
					continue // it is part of the cleaning up too
				}
				if err := l.job.Remove(t.Context(), "run-1"); err != nil || len(l.files(t)) != 0 || l.runs() {
					t.Errorf("%q fails: Remove = %v, files %q, runs %t", change, err, l.files(t), l.runs())
				}
			}
		})
	}
}

// A definition that is damaged still names its run, so the change goes back.
func TestInstalledReadsADamagedDefinition(t *testing.T) {
	t.Parallel()
	for name, open := range labs() {
		for _, text := range []string{"", "x", guardMark, guardMark + " zz", guardMark + " 7b7d", guardMark + " 7b2272756e223a2272756e2d32227d"} {
			l := open(t)
			if err := os.WriteFile(l.job.o.Host.Path(l.job.definition(l.job.defs.main("run-1"))), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			if g, err := l.job.Installed(t.Context()); err != nil || g != (safetytimer.Guard{Run: "run-1"}) {
				t.Errorf("%s, %q: Installed = %+v, %v", name, text, g, err)
			}
		}
		l := open(t)
		for _, file := range []string{
			l.job.defs.main("run-1"), l.job.defs.main("Bad"), "x" + l.job.defs.main("run-3"), l.job.defs.main("run-3") + ".old",
		} {
			if err := os.WriteFile(l.job.o.Host.Path(l.job.definition(file)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if g, err := l.job.Installed(t.Context()); err != nil || g.Run != "run-1" {
			t.Errorf("%s, beside other files: Installed = %+v, %v", name, g, err)
		}
		if err := os.WriteFile(l.job.o.Host.Path(l.job.definition(l.job.defs.main("run-2"))), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if g, err := l.job.Installed(t.Context()); !errors.Is(err, ErrBusy) {
			t.Errorf("%s, two jobs: Installed = %+v, %v", name, g, err)
		}
	}
}

func TestBadOptionsAndRuns(t *testing.T) {
	t.Parallel()
	good := Options{Dir: jobDir, Program: installed, Installed: installed}
	for name, spoil := range map[string]func(*Options){
		"relative folder": func(o *Options) { o.Dir = "x" }, "no program": func(o *Options) { o.Program = "" },
		"a quote": func(o *Options) { o.Installed = "/a'b" }, "not clean": func(o *Options) { o.Dir = "/a/../b" },
	} {
		o := good
		spoil(&o)
		if _, err := NewSystemd(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	l := systemdLab(t)
	if err := l.job.Install(t.Context(), safetytimer.Guard{Run: "../x"}); err == nil {
		t.Error("Install accepted a bad run")
	}
	if err := l.job.Remove(t.Context(), "../x"); err == nil {
		t.Error("Remove accepted a bad run")
	}
}

func TestSystemdQuote(t *testing.T) {
	t.Parallel()
	for word, want := range map[string]string{
		"plain": `"plain"`, "a b": `"a b"`, `$d %s "x" \`: `"$$d %%s \"x\" \\"`, "a\nb": `"a\nb"`,
	} {
		if got := systemdQuote(word); got != want {
			t.Errorf("systemdQuote(%q) = %s, want %s", word, got, want)
		}
	}
}

// unquote reads the words of ExecStart as systemd does.
func unquote(t *testing.T, unit string) []string {
	t.Helper()
	_, line, _ := strings.Cut(unit, "ExecStart=")
	line, _, _ = strings.Cut(line, "\n")
	var words []string
	for part := range strings.SplitSeq(strings.Trim(line, `"`), `" "`) {
		words = append(words, strings.NewReplacer(`\\`, `\`, `\"`, `"`, "$$", "$", "%%", "%", `\n`, "\n").Replace(part))
	}
	return words
}

// The command of the job runs with the real shell and the real checksum tool of
// this machine. The copy does the check. A copy that is damaged, is gone or cannot
// run leaves it to the installed program.
func TestTheCommandOfTheJob(t *testing.T) {
	t.Parallel()
	var open func(Options) (*Job, error)
	switch runtime.GOOS {
	case platform.Darwin:
		open = NewLaunchd
	case platform.Linux:
		open = NewSystemd
	default:
		t.Skip("no job for this system")
	}
	script := func(who string) string { return "#!/bin/sh\necho " + who + " \"$@\"\nexit 3\n" }
	const arguments = " " + CheckCommand + " " + FlagRun + " run-1\n"
	for name, tc := range map[string]struct {
		spoil func(copied string) error
		want  string
	}{
		"as it was made": {func(string) error { return nil }, "copy" + arguments},
		"damaged":        {func(c string) error { return os.WriteFile(c, []byte(script("bad")), 0o600) }, "installed" + arguments},
		"gone":           {os.Remove, "installed" + arguments},
		"cannot run":     {func(c string) error { return os.Chmod(c, 0o600) }, "installed" + arguments},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "a folder $HOME %s")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			o := Options{Dir: dir, Program: filepath.Join(dir, "program"), Installed: filepath.Join(dir, "installed")}
			for path, who := range map[string]string{o.Program: "copy", o.Installed: "installed"} {
				if err := os.WriteFile(path, []byte(script(who)), 0o700); err != nil { //nolint:gosec // the test runs it
					t.Fatal(err)
				}
			}
			job, err := open(o)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := job.copyProgram("run-1")
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.spoil(job.program("run-1")); err != nil {
				t.Fatal(err)
			}
			argv := job.commandEvery("run-1", digest, "0.05", "0.05")
			texts, err := systemd{o}.texts("run-1", guardMark, argv)
			if err != nil {
				t.Fatal(err)
			}
			if words := unquote(t, texts["wskit-safety-timer-run-1.service"]); !slices.Equal(words, argv) {
				t.Errorf("systemd reads %q, want %q", words, argv)
			}
			if job.defs.repeats() {
				texts, err := job.defs.texts("run-1", guardMark, argv)
				if err != nil {
					t.Fatal(err)
				}
				argv = launchdReads(texts[job.defs.main("run-1")])
				if got := firstLines(t, argv, 3); got != strings.Repeat(tc.want, 3) {
					t.Errorf("the job = %q, want %q three times", got, tc.want)
				}
				return
			}
			out, err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).Output() //nolint:gosec // made above
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 3 || string(out) != tc.want {
				t.Errorf("the job = %q, %v, want %q with status 3", out, err, tc.want)
			}
		})
	}
}

// The way back must not depend on how launchd reads a line break, so the job has none.
func TestTheJobOnAMacHasNoLineBreak(t *testing.T) {
	t.Parallel()
	o := Options{Dir: jobDir, Program: "/opt/kit/wskit", Installed: "/opt/kit/wskit"}
	job, err := NewLaunchd(o)
	if err != nil {
		t.Fatal(err)
	}
	argv := job.command("run-1", strings.Repeat("a", 64))
	texts, err := job.defs.texts("run-1", guardMark, argv)
	if err != nil {
		t.Fatal(err)
	}
	if got := launchdReads(texts[job.defs.main("run-1")]); !slices.Equal(got, argv) {
		t.Errorf("launchd reads %q, want %q", got, argv)
	}
	for _, argv := range [][]string{{"/bin/sh", "-c", "a\nb"}, {"/bin/sh", "a\tb"}, {"\x00"}} {
		if _, err := (launchd{o}).texts("run-1", guardMark, argv); !errors.Is(err, darwin.ErrPlistText) {
			t.Errorf("%q: %v, want ErrPlistText", argv, err)
		}
	}
	if _, err := (launchd{Options{Dir: "/a\nb"}}).texts("run-1", guardMark, nil); !errors.Is(err, darwin.ErrPlistText) {
		t.Errorf("a folder with a line break: %v", err)
	}
}

func launchdReads(text string) []string {
	return platformtest.LaunchdReads([]byte(text), "ProgramArguments")
}

// firstLines starts a job that stays with the few variables that launchd gives, reads what
// its first checks write, and ends it with everything that it started, as launchd does.
func firstLines(t *testing.T, argv []string, lines int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // made by the test
	cmd.Env, cmd.Dir = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}, "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for in := bufio.NewReader(out); lines > 0; lines-- {
		line, err := in.ReadString('\n')
		got.WriteString(line)
		if err != nil {
			t.Errorf("the job wrote %q and then: %v", got.String(), err)
			break
		}
	}
	cancel()
	_ = cmd.Wait() // it was killed
	return got.String()
}

// The job on a Mac goes on beside a check that hangs.
func TestAHangingCheckStopsNoOther(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Darwin {
		t.Skip("systemd ends a check that hangs")
	}
	dir := t.TempDir()
	o := Options{Dir: dir, Program: filepath.Join(dir, "program"), Installed: filepath.Join(dir, "installed")}
	if err := os.WriteFile(o.Program, []byte("#!/bin/sh\necho begins\n/bin/sleep 600\n"), 0o700); err != nil { //nolint:gosec // the test runs it
		t.Fatal(err)
	}
	job, err := NewLaunchd(o)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := job.copyProgram("run-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := firstLines(t, job.commandEvery("run-1", digest, "0.05", "0.05"), 3); got != strings.Repeat("begins\n", 3) {
		t.Errorf("the job = %q, want three checks", got)
	}
}

func TestTheDefinitions(t *testing.T) {
	t.Parallel()
	argv := []string{"/bin/sh", "-c", "a < b && c"}
	units, err := systemd{Options{Dir: jobDir}}.texts("run-1", "wskit-guard: 00", argv)
	if err != nil {
		t.Fatal(err)
	}
	if names := slices.Sorted(maps.Keys(units)); !slices.Equal(names, []string{"wskit-safety-timer-run-1.service", "wskit-safety-timer-run-1.timer"}) {
		t.Errorf("units = %q", names)
	}
	for _, line := range []string{"OnUnitInactiveSec=30s\n", "OnActiveSec=5s\n", "WantedBy=timers.target\n"} {
		if !strings.Contains(units["wskit-safety-timer-run-1.timer"], line) {
			t.Errorf("the timer lacks %q", line)
		}
	}
	plists, err := launchd{Options{Dir: "/Library/A & B"}}.texts("run-1", "wskit-guard: 00", argv)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"<key>RunAtLoad</key><true/>", "<key>StartInterval</key><integer>30</integer>", "a &lt; b &amp;&amp; c",
		"<string>dev.agent-workstation-kit.safety-timer.run-1</string>",
		// launchd keeps the job alive, and macOS does not put off its times.
		"<key>KeepAlive</key><true/>", "<key>ProcessType</key><string>Interactive</string>", "<key>LegacyTimers</key><true/>",
		"<key>StandardErrorPath</key><string>/Library/A &amp; B/job-errors.log</string>",
	} {
		if !strings.Contains(plists["dev.agent-workstation-kit.safety-timer.run-1.plist"], line) {
			t.Errorf("the definition lacks %q", line)
		}
	}
}
