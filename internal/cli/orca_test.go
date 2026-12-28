package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/orca/orcatest"
)

type orcaMachine struct {
	t      *testing.T
	home   string
	state  string
	config string
	uid    int
	os     string
	tools  *orcatest.Tools
	table  *platformtest.ProcessTable
}

func newOrcaMachine(t *testing.T) *orcaMachine {
	t.Helper()
	if runtime.GOOS != platform.Darwin && runtime.GOOS != platform.Linux {
		t.Skip("the user engine runs on Linux and macOS")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	m := &orcaMachine{
		t: t, home: home, state: filepath.Join(home, ".local", "state", "agent-workstation-kit"), config: filepath.Join(root, "setup.toml"),
		uid: 501, os: platform.Darwin, tools: &orcatest.Tools{Archive: "1.2.3"}, table: platformtest.NewProcessTable("boot"),
	}
	if err := os.Mkdir(m.home, 0o700); err != nil {
		t.Fatal(err)
	}
	m.configure("purpose = 'agent-host'\n", "1.2.3")
	return m
}

func (m *orcaMachine) configure(head, version string) {
	m.t.Helper()
	text := head + "[orca]\nversion = '" + version + "'\nsha256 = '" + m.tools.SHA256() + "'\n"
	if err := os.WriteFile(m.config, []byte(text), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

// wskit runs one command as a process of its own.
func (m *orcaMachine) wskit(args ...string) result {
	m.t.Helper()
	self := m.table.Spawn()
	defer m.table.Kill(self)
	var out, errOut bytes.Buffer
	opts := m.options(self)
	opts.Stdout, opts.Stderr = &out, &errOut
	err := Execute(m.t.Context(), args, opts)
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

func (m *orcaMachine) options(self platform.ProcessIdentity) Options {
	return Options{
		accountHome: m.home,
		userEngine:  &userEngineParts{inspector: m.table.Inspector(self), containment: platformtest.NewContainment(m.table)},
		Stdin:       strings.NewReader(""), Version: testVersion,
		Getenv: func(k string) string {
			switch k {
			case "HOME":
				return m.home
			case "USER":
				return "agent"
			}
			return ""
		},
		Orca: &OrcaHooks{
			Home: m.home, OS: m.os, Arch: "arm64", UID: &m.uid,
			SystemFolder: filepath.Join(filepath.Dir(m.home), "shared"), Tools: m.tools,
		},
	}
}

// want runs a command and checks its exit code and what it prints.
func (m *orcaMachine) want(code contract.ExitCode, args []string, texts ...string) result {
	m.t.Helper()
	return m.wants(code, append([]string{"orca"}, args...), texts...)
}

// wants is want for any command.
func (m *orcaMachine) wants(code contract.ExitCode, args []string, texts ...string) result {
	m.t.Helper()
	r := m.wskit(args...)
	if got := ExitCodeFor(r.err); got != code {
		m.t.Fatalf("%v exit = %d, want %d (err=%v)\n%s%s", args, got, code, r.err, r.stdout, r.stderr)
	}
	all := r.stdout + r.stderr
	if r.err != nil {
		all += r.err.Error()
	}
	for _, text := range texts {
		if !strings.Contains(all, text) {
			m.t.Fatalf("%v misses %q:\n%s", args, text, all)
		}
	}
	return r
}

func (m *orcaMachine) app() string { return filepath.Join(m.home, "Applications", "Orca.app") }
func (m *orcaMachine) entry() string {
	return filepath.Join(m.home, "Library", "LaunchAgents", "wskit.orca.plist")
}

func (m *orcaMachine) gone(paths ...string) {
	m.t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			m.t.Fatalf("%s exists (err=%v)", path, err)
		}
	}
}

func (m *orcaMachine) receipts() int {
	m.t.Helper()
	found, err := filepath.Glob(filepath.Join(partJournalDir(m.state, contract.UnitOrca), apReceiptDirName, "*.json"))
	if err != nil {
		m.t.Fatal(err)
	}
	return len(found)
}

func TestOrcaLifecycle(t *testing.T) {
	m := newOrcaMachine(t)
	apply := []string{"apply", "--config", m.config, "--apply"}

	// Reading commands and both previews leave nothing behind.
	r := m.want(contract.ExitDone, []string{"plan", "--config", m.config, "--json"})
	validateJSON(t, compileSchema(t, "plan"), []byte(r.stdout))
	r = m.want(contract.ExitDone, []string{"status", "--config", m.config, "--json"})
	validateJSON(t, compileSchema(t, "status"), []byte(r.stdout))
	r = m.want(contract.ExitDone, []string{"explain", "--config", m.config, "--json"})
	validateJSON(t, compileSchema(t, "explain"), []byte(r.stdout))
	m.want(contract.ExitDone, []string{"apply", "--config", m.config},
		"create "+m.app(), "create "+m.entry(), "Applying downloads https://", apPreviewNotice, "HAND-OVER")
	m.want(contract.ExitRefused, []string{"revert"}, "nothing to undo")
	m.gone(m.state, m.app(), m.entry())
	if len(m.tools.Downloads) != 0 {
		t.Fatalf("a preview downloaded %q", m.tools.Downloads)
	}

	m.want(contract.ExitDone, apply, "Applied orca", "PASS orca-app", "PASS orca-version", "PASS orca-start", "Downloading https://")
	data, err := os.ReadFile(m.entry())
	if err != nil || !strings.Contains(string(data), "<string>"+m.app()+"</string>") || strings.Contains(string(data), "taskpolicy") {
		t.Fatalf("start entry (err=%v):\n%s", err, data)
	}
	m.gone(filepath.Join(m.state, "orca", "download"))

	// A second run changes nothing, downloads nothing and leaves no receipt.
	before := m.receipts()
	m.want(contract.ExitDone, apply, "no file changes needed", "Nothing was changed.")
	if len(m.tools.Downloads) != 1 || m.receipts() != before {
		t.Fatalf("second run: downloads %q, receipts %d, want 1 download and %d receipts", m.tools.Downloads, m.receipts(), before)
	}

	// A person deletes the app: the check says so and apply repairs it.
	if err := os.RemoveAll(m.app()); err != nil {
		t.Fatal(err)
	}
	m.want(contract.ExitDriftFound, []string{"verify", "--config", m.config}, "FAIL orca-app")
	m.want(contract.ExitDone, apply, "Applied orca", "PASS orca-app")

	// Revert refuses while Orca runs and then removes everything.
	m.tools.Processes = []darwin.SessionProcess{{PID: 77, PPID: 1, UID: 501, Priority: 46, Age: time.Hour, Path: m.app() + "/Contents/MacOS/Orca"}}
	m.want(contract.ExitDone, []string{"revert"}, "Blocked. ", "process 77", apRevertPreview, m.app())
	m.want(contract.ExitPersonMustAct, []string{"revert", "--apply"}, "process 77")
	if _, err := os.Lstat(m.app()); err != nil {
		t.Fatalf("a refused revert removed the app: %v", err)
	}
	if _, err := os.Lstat(m.entry()); err != nil {
		t.Fatalf("a refused revert removed the start entry: %v", err)
	}
	m.tools.Processes = nil
	m.want(contract.ExitDone, []string{"revert", "--apply"}, "Reverted orca.")
	m.gone(m.app(), filepath.Dir(m.app()), m.entry(), filepath.Join(m.state, "orca"))
	m.want(contract.ExitRefused, []string{"revert", "--apply"}, "nothing to undo")

	// And it can be installed again.
	m.want(contract.ExitDone, apply, "Applied orca")
}

// An edit of a person stays: apply and revert refuse and name the file.
func TestOrcaKeepsAnEditedStartEntry(t *testing.T) {
	m := newOrcaMachine(t)
	apply := []string{"apply", "--config", m.config, "--apply"}
	m.want(contract.ExitDone, apply)
	data, err := os.ReadFile(m.entry())
	if err != nil {
		t.Fatal(err)
	}
	edited := string(data) + "\n"
	if err := os.WriteFile(m.entry(), []byte(edited), 0o600); err != nil { //nolint:gosec // the test's own file
		t.Fatal(err)
	}
	for _, args := range [][]string{apply, {"revert", "--apply"}} {
		m.want(contract.ExitDriftFound, args, m.entry()+" was edited", "move it away and run the command again")
	}
	if now, err := os.ReadFile(m.entry()); err != nil || string(now) != edited {
		t.Fatalf("the edit is gone (err=%v)", err)
	}
	if err := os.Remove(m.entry()); err != nil {
		t.Fatal(err)
	}
	m.want(contract.ExitDone, []string{"revert", "--apply"}, "Reverted orca.")
	m.gone(m.app(), m.entry())
}

// The journal does not hold the app, so revert --to names the command that
// takes the app back too.
func TestUndoOfOrcaNamesItsOwnRevert(t *testing.T) {
	m := newOrcaMachine(t)
	m.want(contract.ExitDone, []string{"apply", "--config", m.config, "--apply"})
	m.wants(contract.ExitRefused, undoArgs, "nothing was undone", "`wskit orca revert`")
	if _, err := os.Lstat(m.app()); err != nil {
		t.Fatalf("the app: %v", err)
	}
	m.want(contract.ExitDone, []string{"revert", "--apply"})
	m.wants(contract.ExitDone, undoArgs, "Nothing to undo")
}

// After an interruption every change waits until a person looked at it.
func TestOrcaInterruptedRun(t *testing.T) {
	needsNoPutBack(t)
	m := newOrcaMachine(t)
	apply := []string{"apply", "--config", m.config, "--apply"}
	m.want(contract.ExitDone, apply)
	m.tools.OnProcesses = func() { panic(powerCut{}) }
	func() {
		defer func() {
			if _, ok := recover().(powerCut); !ok {
				t.Fatal("the run was not interrupted")
			}
		}()
		_ = m.wskit("orca", "revert", "--apply")
	}()
	m.tools.OnProcesses = nil
	for _, args := range [][]string{apply, {"revert", "--apply"}} {
		m.want(contract.ExitRecoveryBlocks, args, "journal/orca", "wskit resume --restore-only")
	}
	r := m.wants(contract.ExitRefused, []string{"resume"}, "of orca was interrupted")
	closeByHand(t, r.stderr)
	m.want(contract.ExitDone, []string{"revert", "--apply"}, "Reverted orca.")
}

// An Orca the kit did not install is never replaced or removed.
func TestOrcaLeavesAnotherOrcaAlone(t *testing.T) {
	m := newOrcaMachine(t)
	if err := orcatest.MakeApp(filepath.Dir(m.app()), "9.9.9"); err != nil {
		t.Fatal(err)
	}
	m.want(contract.ExitDone, []string{"apply", "--config", m.config, "--apply"},
		"Applied orca", "FAIL orca-version", "Orca 9.9.9 is installed and the profile names 1.2.3")
	if len(m.tools.Downloads) != 0 {
		t.Fatalf("downloaded %q beside an installed Orca", m.tools.Downloads)
	}
	r := m.want(contract.ExitDone, []string{"revert", "--apply"})
	if strings.Contains(r.stdout, "remove the app") {
		t.Fatalf("revert names the person's own app:\n%s", r.stdout)
	}
	m.gone(m.entry())
	if _, err := os.Lstat(m.app()); err != nil {
		t.Fatalf("revert removed the person's own app: %v", err)
	}
}

// Without a version the command only checks and guides.
func TestOrcaWithoutAVersionGuidesOnly(t *testing.T) {
	m := newOrcaMachine(t)
	r := m.want(contract.ExitPersonMustAct, []string{"apply", "--topology", "separate", "--apply", "--json"})
	var doc orcaApplyDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("decode: %v\n%s", err, r.stdout)
	}
	if doc.Applied || len(doc.Plan.BlockedBy) != 1 || len(doc.Steps) == 0 || !strings.Contains(doc.Steps[0].Do, "Orca-VERSION-arm64-mac.zip") {
		t.Fatalf("document %+v", doc)
	}
	m.gone(m.app(), m.entry(), m.state)
}

func TestOrcaRefusedDownloadChangesNothing(t *testing.T) {
	m := newOrcaMachine(t)
	m.tools.Archive = "another file"
	m.want(contract.ExitFailed, []string{"apply", "--config", m.config, "--apply"}, "the Orca download was refused")
	m.gone(m.app(), m.entry())
	if n := m.receipts(); n != 0 {
		t.Fatalf("a refused download left %d receipts", n)
	}
	m.tools.Archive = "1.2.3"
	m.want(contract.ExitDone, []string{"apply", "--config", m.config, "--apply"}, "Applied orca")
}

func TestOrcaVerifyExitCodes(t *testing.T) {
	m := newOrcaMachine(t)
	m.want(contract.ExitDriftFound, []string{"verify", "--config", m.config}, "FAIL orca-app")
	m.want(contract.ExitDone, []string{"apply", "--config", m.config, "--apply"})
	wrapper := filepath.Join(m.home, ".local", "bin", "agent-work-shell")
	if err := os.MkdirAll(filepath.Dir(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapper, darwin.RenderShellWrapper(darwin.DefaultWrapperPaths()), 0o700); err != nil { //nolint:gosec // the wrapper must be executable
		t.Fatal(err)
	}
	m.want(contract.ExitPersonMustAct, []string{"verify", "--config", m.config},
		"UNKNOWN orca-terminal", "HAND-OVER", "wskit orca verify --config '"+m.config+"'")

	orca := darwin.SessionProcess{PID: 77, PPID: 1, UID: 501, Priority: 46, Age: time.Hour, Path: m.app() + "/Contents/MacOS/Orca"}
	shell := darwin.SessionProcess{PID: 78, PPID: 77, UID: 501, Priority: 31, Age: time.Minute, TTY: "ttys001", Path: "/bin/zsh"}
	m.tools.Processes = []darwin.SessionProcess{orca, shell}
	m.want(contract.ExitPersonMustAct, []string{"verify", "--config", m.config}, "PASS orca-priority", "FAIL orca-terminal")
	shell.Nice, shell.Priority = 5, 20
	m.tools.Processes = []darwin.SessionProcess{orca, shell}
	r := m.want(contract.ExitDone, []string{"verify", "--config", m.config}, "Verify orca: verified", "PASS orca-terminal")
	if strings.Contains(r.stdout, "HAND-OVER") {
		t.Fatalf("a passed check still asks for a person:\n%s", r.stdout)
	}
}

func TestOrcaRefusals(t *testing.T) {
	m := newOrcaMachine(t)
	m.want(contract.ExitRefused, []string{"verify", "--apply"}, "does not accept --apply")
	m.uid = 0
	m.want(contract.ExitRefused, []string{"apply", "--config", m.config, "--apply"}, "without sudo")
	m.uid, m.os = 501, platform.Linux
	m.want(contract.ExitRefused, []string{"plan"}, "on a Mac only")
	m.os = platform.Darwin
	if err := os.WriteFile(m.config, []byte("[orca]\nversion = 'latest'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.want(contract.ExitRefused, []string{"plan", "--config", m.config}, "exact version")
	m.gone(m.state)
}
