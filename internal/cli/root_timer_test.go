package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

// labTimer is what the safety timer sees of the made-up machine: its job, its
// clock and the connections of people.
type labTimer struct {
	lab *partsLab
	now time.Duration
	job safetytimer.Guard
	// early are the checks that the job makes at first. The lab makes each check of the
	// job itself, so it is zero until a test changes it.
	early int
	// here is the connection of the commands, and open are all of them.
	here safetytimer.Session
	open []safetytimer.Session
}

func (l *labTimer) restart() {
	l.now, l.here, l.open = time.Second, safetytimer.Session{}, nil
}

func (l *labTimer) Install(_ context.Context, g safetytimer.Guard) error {
	if l.job.Run != "" && l.job.Run != g.Run {
		return errors.New("another job is there")
	}
	l.job = g
	return nil
}

func (l *labTimer) EarlyChecks() int { return l.early }

func (l *labTimer) Installed(context.Context) (safetytimer.Guard, error) { return l.job, nil }

func (l *labTimer) Remove(_ context.Context, run contract.RunID) error {
	if l.job.Run == run {
		l.job = safetytimer.Guard{}
	}
	return nil
}

func (l *labTimer) Own(context.Context) (safetytimer.Session, error) {
	if !l.here.Connection.Valid() {
		return l.here, safetytimer.ErrNoConnection
	}
	return l.here, nil
}

func (l *labTimer) Open(context.Context) ([]safetytimer.Session, error) {
	return slices.Clone(l.open), nil
}

// connect opens a new connection. The commands after it run there.
func (l *labTimer) connect(way guard.Way) {
	l.here = safetytimer.Session{Connection: l.lab.table.Spawn(), Way: way}
	l.open = append(l.open, l.here)
}

// labProcesses are the processes of the machine, for the command that runs now.
type labProcesses struct{ lab *partsLab }

func (p labProcesses) Self(context.Context) (platform.ProcessIdentity, error) {
	return p.lab.process(), nil
}

func (p labProcesses) Alive(ctx context.Context, id platform.ProcessIdentity) (bool, error) {
	return p.lab.table.Alive(ctx, id)
}

func (p labProcesses) Signal(ctx context.Context, id platform.ProcessIdentity, sig syscall.Signal) error {
	return p.lab.table.Signal(ctx, id, sig)
}

// disarm runs `wskit disarm` at a terminal where a person types typed.
func (l *partsLab) disarm(t *testing.T, typed string, args ...string) (contract.ExitCode, string) {
	t.Helper()
	o := l.opts
	o.OpenSafetyTimer = l.parts.Timer
	o.Stdin = strings.NewReader(typed)
	o.geteuid = func() int { return 0 }
	o.typedAtTerminal = func() bool { return typed != "" }
	return l.runWith(t, o, append([]string{"disarm"}, args...)...)
}

func (l *partsLab) state(t *testing.T) safetytimer.State {
	t.Helper()
	tm, err := l.parts.Timer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s, err := tm.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// confirm keeps the change that waits, as a person in a new connection does.
func (l *partsLab) confirm(t *testing.T) {
	t.Helper()
	s := l.state(t)
	if s.Phase != safetytimer.PhaseWaiting {
		t.Fatalf("no change waits: %+v", s)
	}
	l.timer.connect(s.Ways[0])
	if code, shown := l.disarm(t, strings.ToLower(s.Code)+"\n", "--run", string(s.Run)); code != contract.ExitDone || !strings.Contains(shown, "is confirmed and stays") {
		t.Fatalf("disarm = %d %q", code, shown)
	}
	if l.timer.job.Run != "" {
		t.Fatalf("the job of the timer is still there for %s", l.timer.job.Run)
	}
}

// check is one call of the job of the system.
func (l *partsLab) check(t *testing.T) *safetytimer.Result {
	t.Helper()
	l.self = l.table.Spawn()
	defer func() { l.self = platform.ProcessIdentity{} }()
	tm, err := l.parts.Timer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r, err := tm.Check(t.Context(), l.timer.job.Run)
	if err != nil {
		t.Fatalf("the check of the timer: %v", err)
	}
	return r
}

// approved runs an approved command. A change that can shut a person out must
// wait for them, and they confirm it. Every other one is done at once.
func (l *partsLab) approved(t *testing.T, ways []guard.Way, done string, args ...string) {
	t.Helper()
	if len(ways) == 0 {
		l.want(t, contract.ExitDone, done, args...)
		return
	}
	shown := l.want(t, contract.ExitPersonMustAct, "waits for you. You have 10m0s.", args...)
	s := l.state(t)
	for _, part := range []string{s.Code, disarmCommand(s.Run), "Open a new connection"} {
		if !strings.Contains(shown, part) {
			t.Errorf("the command does not show %q:\n%s", part, shown)
		}
	}
	if !guard.SameWays(s.Ways, ways) {
		t.Errorf("the timer guards %q, want %q", s.Ways, ways)
	}
	l.confirm(t)
}

const (
	guardedFile = "/etc/ssh/sshd_config.d/50-kit.conf"
	keyAccess   = contract.ConfigKey("network.remote_access")
)

// guardedPart changes a file that decides who gets in. The made-up service reads
// it into used when it is reloaded. Each machine has its own service, because a
// journey runs two machines at the same time.
func guardedPart(ways *[]guard.Way) func(*partsLab) managedPart {
	return func(l *partsLab) managedPart {
		used := "system\n" // every machine starts with the service of the system
		l.settings = func() string { return "the service uses " + used }
		read := func() string {
			data, _ := os.ReadFile(filepath.Join(l.root, guardedFile)) //nolint:gosec // below the test's own folder
			return string(data)
		}
		l.command = func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
			if spec.Argv[len(spec.Argv)-1] == "reload" {
				used = read()
			}
			return contract.CommandResult{}, nil
		}
		return managedPart{
			id: contract.UnitSSH, sel: planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed},
			new: func() (*managed.Unit, error) {
				return managed.New(managed.Options{
					Unit: contract.UnitSSH, Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/ssh", Guard: l.guard,
					Paths:      []string{guardedFile},
					CheckFiles: [][]string{{"/usr/sbin/sshd", "-t"}}, Reload: [][]string{{"/usr/sbin/sshd", "reload"}},
					Want: func(context.Context, contract.Inputs) (managed.Want, error) {
						return managed.Want{Files: []managed.File{{Path: guardedFile, Data: []byte("kit\n"), Shared: true}}, Ways: *ways}, nil
					},
				})
			},
		}
	}
}

func guardedJourney(ways *[]guard.Way) journey {
	*ways = []guard.Way{guard.PrivateNetworkSSH}
	return journey{
		part:     guardedPart(ways),
		ways:     *ways,
		before:   map[string]string{guardedFile: "system\n", "/usr/sbin/sshd": "a program\n"},
		after:    map[string]string{guardedFile: "kit\n"},
		undoSays: []string{guardedFile + " gets back the content from before", "This change can shut you out of: SSH over the private network."},
	}
}

func TestAGuardedPartFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	for name, way := range map[string]func(journey, *testing.T){"whole way": journey.run, "cut off": journey.runCutOff} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var ways []guard.Way
			way(guardedJourney(&ways), t)
		})
	}
}

// guardedLab is a machine with the guarded part, and the approved command for verb.
func guardedLab(t *testing.T) (lab *partsLab, ways *[]guard.Way, machine func() map[string]string, approved func(verb string) []string) {
	t.Helper()
	ways = new([]guard.Way)
	j := guardedJourney(ways)
	lab, id := j.lab(t)
	return lab, ways, func() map[string]string { return j.machine(t, lab) }, func(verb string) []string {
		return []string{id.String(), verb, "--apply", "--approve-plan", lab.preview(t, id.String(), verb).ApprovalPhrase}
	}
}

// A04: a person at the screen confirms while a program for remote control runs. The
// Kit cannot tell what kind of connection it is, so the question does not say that the
// connection shows access; it gives the sentence of the preview. The right to confirm
// stays, and the undo goes the same way.
func TestConfirmWhileRemoteControlRuns(t *testing.T) {
	t.Parallel()
	lab, ways, machine, approved := guardedLab(t)
	*ways = []guard.Way{guard.Console}
	before := machine()
	for _, verb := range []string{"apply", "revert"} {
		lab.want(t, contract.ExitPersonMustAct, "waits for you", approved(verb)...)
		s := lab.state(t)
		lab.timer.here = safetytimer.Session{Connection: lab.table.Spawn(), Way: guard.Console, RemoteControl: "ARDAgent"}
		lab.timer.open = append(lab.timer.open, lab.timer.here)
		code, shown := lab.disarm(t, strings.ToLower(s.Code)+"\n", "--run", string(s.Run))
		if code != contract.ExitDone || !strings.Contains(shown, "is confirmed and stays") {
			t.Fatalf("%s: disarm = %d %q", verb, code, shown)
		}
		if !strings.Contains(shown, firewall.RemoteControlWarning("ARDAgent")) || strings.Contains(shown, "shows that you get in") {
			t.Errorf("%s: the question says\n%s\nwant only the sentence about ARDAgent", verb, shown)
		}
		if verb == "apply" {
			lab.want(t, contract.ExitDone, "verified", "ssh", "verify")
		}
	}
	assertMachine(t, "after the undo", machine(), before)
}

// Nobody confirms: files, the service, the record of the part and the journal are
// as before the change, and the same change can be made again.
func TestNobodyConfirms(t *testing.T) {
	t.Parallel()
	lab, _, machine, approved := guardedLab(t)
	before := machine()
	expire := func(verb string, want map[string]string, status string) {
		t.Helper()
		lab.want(t, contract.ExitPersonMustAct, "waits for you", approved(verb)...)
		if r := lab.check(t); r != nil {
			t.Fatalf("a check before the deadline ended the change: %+v", r)
		}
		lab.timer.now += safetytimer.DefaultConfirmTime
		r := lab.check(t)
		if r == nil || r.Outcome != safetytimer.OutcomeTakenBack || r.Reason != safetytimer.ReasonNoAnswer || lab.timer.job.Run != "" {
			t.Fatalf("after the deadline: %+v", r)
		}
		assertMachine(t, "after the take-back of "+verb, machine(), want)
		lab.want(t, contract.ExitDone, status, "ssh", "status")
	}
	expire("apply", before, "ssh is not applied")
	lab.want(t, contract.ExitDone, "nothing to undo", "ssh", "revert")
	expire("apply", before, "ssh is not applied")

	lab.want(t, contract.ExitPersonMustAct, "waits for you", approved("apply")...)
	lab.confirm(t)
	applied := machine()
	expire("revert", applied, "ssh is applied")
	lab.want(t, contract.ExitDone, "verified", "ssh", "verify")

	lab.want(t, contract.ExitPersonMustAct, "waits for you", approved("revert")...)
	lab.confirm(t)
	assertMachine(t, "after the confirmed undo", machine(), before)
	lab.want(t, contract.ExitDone, "ssh is not applied", "ssh", "status")
}

// The system took the job and does not call the check. disarm and doctor say so while the
// change waits, and also after disarm took it back.
func TestAPersonSeesThatTheJobIsSilent(t *testing.T) {
	t.Parallel()
	lab, _, machine, approved := guardedLab(t)
	before := machine()
	doctor := func(want ...string) {
		t.Helper()
		o := lab.opts
		o.ReadSafetyTimer = lab.parts.Timer
		o.geteuid = func() int { return 0 }
		_, shown := lab.runWith(t, o, "doctor")
		says(t, shown, want...)
	}
	doctor("OK  doctor.safety_timer: no change waits for a confirmation")
	lab.want(t, contract.ExitPersonMustAct, "waits for you", approved("apply")...)
	doctor("HINT  doctor.safety_timer", "is not confirmed yet")
	lab.timer.early = 2
	const silent = "the job of the system has noted no check of this change"
	code, shown := lab.disarm(t, "")
	if code != contract.ExitPersonMustAct {
		t.Errorf("disarm = %d", code)
	}
	says(t, shown, "waits for you", "Attention: "+silent, "When the time is over, this command puts it back: sudo ")
	doctor("PROBLEM  doctor.safety_timer", silent)

	lab.timer.now += safetytimer.DefaultConfirmTime
	if code, shown = lab.disarm(t, ""); code != contract.ExitDone {
		t.Errorf("disarm after the time = %d", code)
	}
	says(t, shown, "went back: nobody confirmed the change in time", "Attention: before that, "+silent)
	assertMachine(t, "after disarm", machine(), before)
	doctor("HINT  doctor.safety_timer", silent)
}

// The undo is cut off after its first change, its second, and so on. The job of
// the system makes the part as it was before the undo.
func TestAGuardedUndoThatIsCutOff(t *testing.T) {
	t.Parallel()
	for changes := 1; ; changes++ {
		lab, ways, machine, approved := guardedLab(t)
		lab.approved(t, *ways, "", approved("apply")...)
		applied := machine()
		if !lab.tryCutOff(t, changes, approved("revert")...) {
			if changes < 3 {
				t.Errorf("the undo has only %d changes", changes-1)
			}
			return
		}
		lab.want(t, contract.ExitRecoveryBlocks, "wskit disarm", "ssh", "revert")
		if r := lab.check(t); r == nil || r.Outcome != safetytimer.OutcomeTakenBack {
			t.Fatalf("change %d: the check = %+v", changes, r)
		}
		assertMachine(t, "after the cut", machine(), applied)
		if changes == 1 {
			lab.approved(t, *ways, "", approved("revert")...)
		}
	}
}

// The state of the timer and its job are lost after a cut. The next approved
// command takes the change back before it does anything else.
func TestAGuardedChangeThatTheTimerLost(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"apply", "revert"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()
			lab, ways, machine, approved := guardedLab(t)
			if verb == "revert" {
				lab.approved(t, *ways, "", approved("apply")...)
			}
			was := machine()
			command := approved(verb)
			if !lab.tryCutOff(t, 2, command...) {
				t.Fatal("the command was not cut off")
			}
			lab.timer.job = safetytimer.Guard{}
			for _, name := range []string{"safety-timer.json", "safety-timer-checks.json"} {
				if err := os.Remove(filepath.Join(filepath.Dir(lab.journal), "timer", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			lab.approved(t, *ways, "", command...)
			if verb == "apply" {
				lab.approved(t, *ways, "", approved("revert")...)
				assertMachine(t, "at the end", machine(), was)
			} else {
				lab.want(t, contract.ExitDone, "ssh is not applied", "ssh", "status")
			}
		})
	}
}

// While a change waits for a person, no other one is made or prepared, and only
// the right person in the right place can end the waiting.
func TestWhileAChangeWaits(t *testing.T) {
	t.Parallel()
	lab, _, machine, approved := guardedLab(t)
	lab.timer.connect(guard.PrivateNetworkSSH)
	lab.want(t, contract.ExitPersonMustAct, "waits for you", approved("apply")...)
	waiting, s := machine(), lab.state(t)
	for _, args := range [][]string{
		{"ssh", "apply"}, {"ssh", "revert"}, {"baseline", "apply"}, {"baseline", "revert"}, {"baseline", "plan"},
		{"ssh", "revert", "--apply", "--approve-plan", "000000000000"},
	} {
		lab.want(t, contract.ExitRecoveryBlocks, "sudo /opt/agent-workstation-kit/bin/wskit disarm", args...)
	}
	lab.want(t, contract.ExitDone, "ssh is applied", "ssh", "status")

	answer := func(code contract.ExitCode, want, typed string, args ...string) {
		t.Helper()
		got, shown := lab.disarm(t, typed, args...)
		if got != code || !strings.Contains(shown, want) {
			t.Errorf("disarm %v with %q = %d %q, want %d with %q", args, typed, got, shown, code, want)
		}
		if strings.Contains(shown, s.Code) {
			t.Errorf("disarm shows the code:\n%s", shown)
		}
	}
	right := s.Code + "\n"
	answer(contract.ExitRefused, "was open before the change was finished", right)
	lab.timer.connect(safetytimer.WayOther)
	answer(contract.ExitRefused, "does not show that the change is safe", right)
	lab.timer.here = safetytimer.Session{}
	answer(contract.ExitRefused, "does not belong to a connection of a person", right)
	lab.timer.connect(guard.PrivateNetworkSSH)
	answer(contract.ExitPersonMustAct, "at a terminal", "")
	answer(contract.ExitPersonMustAct, `"phase":"waiting"`, right, "--json")
	answer(contract.ExitRefused, "not run r-other", right, "--run", "r-other")
	answer(contract.ExitRefused, "does not belong to the change that waits", "A\nB\nC\n"+right)
	answer(contract.ExitPersonMustAct, "no code was typed", "A\n")
	assertMachine(t, "after the refused answers", machine(), waiting)

	answer(contract.ExitDone, "is confirmed and stays", "A\n"+right)
	answer(contract.ExitDone, "was confirmed and stays", right)
	answer(contract.ExitDone, "was confirmed and stays", right, "--run", string(s.Run))
	answer(contract.ExitRefused, "does not know run r-other", right, "--run", "r-other")
	assertMachine(t, "after the confirmation", machine(), waiting)
}

// The time is over and the job of the system does not work. The person who asks
// gets the change taken back.
func TestDisarmAfterTheDeadline(t *testing.T) {
	t.Parallel()
	lab, _, machine, approved := guardedLab(t)
	before := machine()
	lab.want(t, contract.ExitPersonMustAct, "waits for you", approved("apply")...)
	s := lab.state(t)
	lab.timer.connect(guard.PrivateNetworkSSH)
	lab.timer.now += safetytimer.DefaultConfirmTime
	if code, shown := lab.disarm(t, s.Code+"\n", "--run", string(s.Run)); code != contract.ExitRefused ||
		!strings.Contains(shown, "went back: nobody confirmed the change in time") {
		t.Errorf("disarm = %d %q", code, shown)
	}
	assertMachine(t, "after it", machine(), before)
}

func TestDisarmNeedsAnAdministrator(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	o := lab.opts
	o.OpenSafetyTimer = lab.parts.Timer
	o.geteuid = func() int { return 1000 }
	if code, shown := lab.runWith(t, o, "disarm", "--run", "r-1"); code != contract.ExitPersonMustAct ||
		!strings.Contains(shown, "sudo /opt/agent-workstation-kit/bin/wskit disarm --run r-1") {
		t.Errorf("disarm = %d %q", code, shown)
	}
	if code, shown := lab.disarm(t, "A\n"); code != contract.ExitDone || !strings.Contains(shown, "No change waits for a confirmation.") {
		t.Errorf("disarm = %d %q", code, shown)
	}
}

// The ways in belong to the approval. When the change could block another way than
// the person saw, nothing is changed.
func TestTheWaysInBelongToTheApproval(t *testing.T) {
	t.Parallel()
	for name, now := range map[string][]guard.Way{
		"one more": {guard.PrivateNetworkSSH, guard.RemoteDesktop}, "another": {guard.Console}, "none": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab, ways, machine, approved := guardedLab(t)
			before := machine()
			command := approved("apply")
			*ways = now
			if code, shown := lab.run(t, command...); code == contract.ExitDone || strings.Contains(shown, "waits for you") {
				t.Errorf("wskit %v = %d %q", command, code, shown)
			}
			assertMachine(t, "after the refusal", machine(), before)
		})
	}
}

// A machine without the timer makes no change that can shut a person out.
func TestAGuardedPartWithoutATimer(t *testing.T) {
	t.Parallel()
	lab, _, machine, _ := guardedLab(t)
	before := machine()
	lab.parts.OpenGuarded, lab.parts.Timer = nil, nil
	doc := lab.preview(t, "ssh", "apply")
	if !strings.Contains(strings.Join(doc.Notes, "\n"), "no safety timer") {
		t.Errorf("notes = %q", doc.Notes)
	}
	lab.want(t, contract.ExitRefused, "the safety timer does not guard it", "ssh", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	assertMachine(t, "after the refusal", machine(), before)
}

// Between the preview and the approval, somebody undid the step of the person.
// The undo asks again before its first change.
func TestTheStepBeforeAnUndoIsCheckedAgain(t *testing.T) {
	t.Parallel()
	j := journey{part: demoPart}
	lab, id := j.lab(t)
	const words = "Open System Settings and take the folder out."
	step := ""
	var asked []contract.UnitID
	part := lab.parts.Parts[id]
	part.UndoStep = func(_ context.Context, u engine.RootUnit) (string, error) {
		if _, ok := u.(*managed.Unit); !ok {
			t.Errorf("the part gets %T", u)
		}
		asked = append(asked, u.ID())
		return step, nil
	}
	lab.parts.Parts[id] = part
	unit := id.String()
	lab.want(t, contract.ExitDone, "is applied and checked", unit, "apply", "--apply", "--approve-plan", lab.preview(t, unit, "apply").ApprovalPhrase)
	applied := j.machine(t, lab)
	undo := []string{unit, "revert", "--apply", "--approve-plan", lab.preview(t, unit, "revert").ApprovalPhrase}
	step = words
	lab.want(t, contract.ExitPersonMustAct, "a person does this first: "+words, undo...)
	assertMachine(t, "after the refused undo", j.machine(t, lab), applied)
	step = ""
	lab.want(t, contract.ExitDone, "is undone", undo...)
	if len(asked) != 3 {
		t.Errorf("the step was asked for %d times, want 3", len(asked))
	}
}

// The text of a preview and its plan come from one look at the machine, so the
// person approves what they read.
func TestThePreviewShowsWhatItApproves(t *testing.T) {
	t.Parallel()
	j := journey{part: demoPart, before: map[string]string{"/etc/demo.conf": "system\n"}}
	lab, id := j.lab(t)
	unit := id.String()
	part := lab.parts.Parts[id]
	var planned, shown contract.PlanID
	notes, undoNotes := part.Notes, part.UndoNotes
	part.Notes = func(ctx context.Context, u engine.RootUnit, in contract.Inputs, p contract.Plan) ([]string, error) {
		// Somebody changes the machine after the plan and before the text.
		writeLabFile(t, filepath.Join(lab.root, "/etc/demo.conf"), "changed meanwhile\n")
		writeLabFile(t, filepath.Join(lab.root, "/etc/demo.d/kit.conf"), "not of the kit\n")
		planned = p.ID
		return notes(ctx, u, in, p)
	}
	part.UndoNotes = func(ctx context.Context, u engine.RootUnit, p contract.Plan) ([]string, error) {
		writeLabFile(t, filepath.Join(lab.root, "/etc/demo.conf"), "changed meanwhile\n")
		shown = p.ID
		return undoNotes(ctx, u, p)
	}
	lab.parts.Parts[id] = part
	doc := lab.preview(t, unit, "apply")
	if !strings.Contains(strings.Join(doc.Notes, "\n"), "/etc/demo.d/kit.conf is a new file") || planned == "" {
		t.Errorf("the text is not about the plan %s: %q", planned, doc.Notes)
	}
	lab.want(t, contract.ExitRefused, "Preview it again", unit, "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)

	part.Notes = notes
	lab.parts.Parts[id] = part
	if err := os.Remove(filepath.Join(lab.root, "/etc/demo.d/kit.conf")); err != nil {
		t.Fatal(err)
	}
	lab.want(t, contract.ExitDone, "is applied and checked", unit, "apply", "--apply", "--approve-plan", lab.preview(t, unit, "apply").ApprovalPhrase)
	undo := lab.preview(t, unit, "revert")
	if !strings.Contains(strings.Join(undo.Notes, "\n"), "/etc/demo.conf gets back the content from before") || shown == "" {
		t.Errorf("the text is not about the undo %s: %q", shown, undo.Notes)
	}
}
