package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/asaccount"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	stableAgent = "helper"
	stableRun   = "a1b2c3d4e5f60718"
	goodAnswer  = `{"schema_version":1,"unit":"audit-agent","outcome":"verified","last_run":"` + stableRun + `","checks":[` +
		`{"name":"agent-settings","ok":true,"detail":"ok"},{"name":"shell","ok":true,"detail":"ok"},{"name":"tools","ok":true,"detail":"ok"},` +
		`{"name":"not-checked","ok":true,"detail":"not checked, because this version of wskit does not have it: mcp"},` +
		`{"name":"last-apply","ok":true,"detail":"ok"}]}`
)

var (
	markPreview = []string{"restore-points", "mark-stable"}
	markApply   = []string{"restore-points", "mark-stable", "--apply"}
	listPoints  = []string{"restore-points"}
)

// stableLab is a made-up machine with an administrator and an account for the agents.
type stableLab struct {
	*partsLab
	// answer is what that account says.
	answer func() (asaccount.Answer, error)
	asked  [][]string
	state  func() (contract.StateView, error)
	public string
	// machine is what the machine says about itself. Empty is no answer.
	machine contract.Digest
}

var errNoMachine = errors.New("no identity")

func says0(stdout string) func() (asaccount.Answer, error) {
	return func() (asaccount.Answer, error) { return asaccount.Answer{Stdout: []byte(stdout)}, nil }
}

func newStableLab(t *testing.T, lab *partsLab) *stableLab {
	t.Helper()
	l := &stableLab{partsLab: lab, answer: says0(goodAnswer), public: filepath.Dir(filepath.Join(lab.root, labReceiptPath))}
	l.state = func() (contract.StateView, error) {
		return labCollector{name: lab.name}.Collect(t.Context(), contract.Inputs{})
	}
	l.machine = contract.Digest(strings.Repeat("a", 64))
	host := lab.parts.StablePointHost(func(context.Context) (contract.StateView, error) { return l.state() }, func(context.Context) (contract.Digest, error) {
		if l.machine == "" {
			return "", errNoMachine
		}
		return l.machine, nil
	}, "/opt/release/wskit")
	host.AgentAccount = func(context.Context, string) (string, error) { return stableAgent, nil }
	host.Ask = func(_ context.Context, account string, argv ...string) (asaccount.Answer, error) {
		l.asked = append(l.asked, append([]string{account}, argv...))
		return l.answer()
	}
	machine := doctorLab(t, platform.Linux)
	l.opts.CrashCheck, l.opts.SystemSupport = machine.CrashCheck, machine.SystemSupport
	l.opts.AgentSettingsOS, l.opts.Getenv = machine.AgentSettingsOS, machine.Getenv
	l.opts.MachineParts, l.opts.PublicDir, l.opts.StablePoint = lab.parts.Parts, l.public, host
	l.opts.Version = testVersion
	l.opts.geteuid = func() int { return 0 }
	return l
}

// withBaseline has the one part that every point needs.
func (l *stableLab) withBaseline(t *testing.T) *stableLab {
	t.Helper()
	phrase := l.preview(t, "baseline", "apply").ApprovalPhrase
	l.want(t, contract.ExitDone, "baseline is applied", "baseline", "apply", "--apply", "--approve-plan", phrase)
	return l
}

// points are the points that every account sees.
func (l *stableLab) points(t *testing.T) engine.RestorePointsExport {
	t.Helper()
	exp, _, err := engine.ReadRestorePointsExport(l.public)
	if err != nil {
		t.Fatal(err)
	}
	return exp
}

// refused checks that neither form of the command writes a point, and what it says.
func (l *stableLab) refused(t *testing.T, code contract.ExitCode, wants ...string) {
	t.Helper()
	before := l.points(t)
	for _, args := range [][]string{markPreview, markApply} {
		got, shown := l.run(t, args...)
		if got != code {
			t.Errorf("wskit %v = %d, want %d:\n%s", args, got, code, shown)
		}
		says(t, shown, wants...)
		if strings.ContainsRune(shown, '\x1b') {
			t.Errorf("wskit %v lets another account write to the terminal: %q", args, shown)
		}
	}
	if after := l.points(t); len(after.Points) != len(before.Points) || after.Stable != before.Stable {
		t.Errorf("the points were %+v and are %+v", before, after)
	}
}

func TestMarkStableFromPreviewToList(t *testing.T) {
	t.Parallel()
	l := newStableLab(t, newPartsLab(t))
	l.refused(t, contract.ExitRefused, "no point was marked as stable", "The baseline is not in place", rootCommand(contract.UnitBaseline, contract.VerbApply))
	l.withBaseline(t)

	shown := l.want(t, contract.ExitDone, "Everything that the mark needs is in place.", markPreview...)
	says(t, shown, "asked as administrator: baseline\n", "asked as helper: agent-settings, shell, tools\n", "does not have it: mcp",
		"Not asked", "git", "Nothing was written", "sudo /opt/agent-workstation-kit/bin/wskit restore-points mark-stable --apply\n")
	if got := l.points(t); len(got.Points) != 0 {
		t.Fatalf("the preview wrote %+v", got)
	}

	l.asked = nil
	says(t, l.want(t, contract.ExitDone, "Marked sp-audit-agent-", markApply...), "as stable", "`wskit restore-points` lists it")
	if want := []string{stableAgent, stagedExecutable, "audit-agent", "verify", "--json"}; len(l.asked) != 1 || !slices.Equal(l.asked[0], want) {
		t.Errorf("the approved command asked %q, want %q once", l.asked, want)
	}
	exp := l.points(t)
	if len(exp.Points) != 1 || exp.Stable != exp.Points[0].ID {
		t.Fatalf("the list for every account is %+v", exp)
	}
	view, _ := l.state()
	digest, err := engine.StateDigest(view)
	if err != nil {
		t.Fatal(err)
	}
	p := exp.Points[0]
	if !p.Stable || p.Stage != contract.StageAuditAgent || p.KitVersion != testVersion || p.ReleaseBinary != "/opt/release/wskit" || p.StateDigest != digest ||
		len(p.Units) != 1 || p.Units[0].Unit != contract.UnitBaseline || len(p.Units[0].Receipts) != 1 {
		t.Errorf("the point is %+v", p)
	}
	if len(p.AccountRefs) != 1 || p.AccountRefs[0].Account != stableAgent || !slices.Equal(p.AccountRefs[0].Receipts, []contract.RunID{stableRun}) {
		t.Errorf("the point names the account as %+v", p.AccountRefs)
	}
	info, err := os.Stat(filepath.Join(l.public, "restore-points.json"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("the list for every account = %v, %v", info, err)
	}

	// Another account sees it, and the newest one counts.
	l.want(t, contract.ExitDone, "Marked", markApply...)
	l.opts.geteuid = func() int { return 501 }
	again := l.points(t)
	if len(again.Points) != 2 || again.Stable == p.ID {
		t.Errorf("after a second mark the list is %+v", again)
	}
	says(t, l.want(t, contract.ExitDone, "Restore points:", listPoints...), string(p.ID), string(again.Stable), "latest-stable")
}

// Whatever the account answers, only a whole and good answer of the live check counts.
func TestNoMarkWithoutAGoodAnswer(t *testing.T) {
	t.Parallel()
	l := newStableLab(t, newPartsLab(t)).withBaseline(t)
	with := func(code int, stdout, stderr string) func() (asaccount.Answer, error) {
		return func() (asaccount.Answer, error) {
			return asaccount.Answer{ExitCode: code, Stdout: []byte(stdout), Stderr: stderr}, nil
		}
	}
	change := func(old, new string) string {
		if !strings.Contains(goodAnswer, old) {
			t.Fatalf("the good answer has no %s", old)
		}
		return strings.Replace(goodAnswer, old, new, 1)
	}
	for name, tc := range map[string]struct {
		answer func() (asaccount.Answer, error)
		says   string
	}{
		"no answer":           {func() (asaccount.Answer, error) { return asaccount.Answer{}, errors.New("run as helper: too late") }, "did not answer: run as helper: too late"},
		"a refusal":           {with(2, `{"schema_version":1,"code":2,"class":"refused","message":"audit-agent needs HOME","rule":"part-account"}`, ""), "status 2 and without an answer that can be read: audit-agent needs HOME"},
		"nothing":             {with(0, "", ""), "without an answer that can be read"},
		"only an error text":  {with(126, "", "wskit: permission\x1b[2J denied\n"), "status 126 and without an answer that can be read: wskit: permission"},
		"text and no JSON":    {with(0, "audit-agent: verified\n", ""), "without an answer that can be read"},
		"half of the answer":  {with(0, goodAnswer[:len(goodAnswer)/2], ""), "without an answer that can be read"},
		"two answers":         {with(0, goodAnswer+goodAnswer, ""), "without an answer that can be read"},
		"another version":     {with(0, change(`"schema_version":1`, `"schema_version":2`), ""), "without an answer that can be read"},
		"the answer of shell": {with(0, change(`"unit":"audit-agent"`, `"unit":"shell"`), ""), "without an answer that can be read"},
		"a part that broke": {
			with(1, change(`"name":"shell","ok":true,"detail":"ok"`, `"name":"shell","ok":false,"detail":"shell was changed\u001b[31m by somebody\nToday"`), ""),
			"The check of the account helper finds: shell was changed[31m by somebody Today",
		},
		"a part that broke, and status 0": {with(0, change(`"name":"tools","ok":true`, `"name":"tools","ok":false`), ""), "finds: ok"},
		"good, and status 1":              {with(1, goodAnswer, ""), `status 1 and the result "verified"`},
		"another result":                  {with(0, change(`"outcome":"verified"`, `"outcome":"failed"`), ""), `the result "failed"`},
		"no apply":                        {with(0, change(`"last_run":"`+stableRun+`",`, ""), ""), "names no apply"},
		"an apply with a wrong name":      {with(0, change(stableRun, "../../etc"), ""), "names no apply"},
		"no comparison with the apply":    {with(0, change(`"name":"last-apply"`, `"name":"other"`), ""), "names no apply"},
		"no part": {
			with(0, `{"schema_version":1,"unit":"audit-agent","outcome":"verified","last_run":"`+stableRun+`","checks":[{"name":"last-apply","ok":true,"detail":"ok"}]}`, ""),
			"names no part that it asked",
		},
	} {
		t.Run(name, func(t *testing.T) {
			l.answer = tc.answer
			l.refused(t, contract.ExitRefused, "no point was marked as stable", tc.says)
		})
	}
	// The approved command asks again: a good preview is no promise.
	l.answer = says0(goodAnswer)
	l.want(t, contract.ExitDone, "in place", markPreview...)
	l.answer = with(1, change(`"name":"tools","ok":true,"detail":"ok"`, `"name":"tools","ok":false,"detail":"gh is gone"`), "")
	l.want(t, contract.ExitRefused, "finds: gh is gone", markApply...)
	if got := l.points(t); len(got.Points) != 0 {
		t.Errorf("the points are %+v", got)
	}
}

func TestNoMarkWhileTheMachineIsNotInOrder(t *testing.T) {
	t.Parallel()
	l := newStableLab(t, newPartsLab(t)).withBaseline(t)
	l.state = func() (contract.StateView, error) { return contract.StateView{}, errors.New("no list of packages") }
	l.refused(t, contract.ExitFailed, "no point was marked as stable, because the state of the machine could not be read", "no list of packages")
	l.state, l.machine = func() (contract.StateView, error) { return contract.StateView{}, nil }, ""
	l.refused(t, contract.ExitFailed, "no point was marked as stable, because the state of the machine could not be read", errNoMachine.Error())

	// Both sides are named at once.
	l.answer = func() (asaccount.Answer, error) { return asaccount.Answer{}, errors.New("nobody there") }
	receipt := filepath.Join(l.root, labReceiptPath)
	if err := os.WriteFile(receipt, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.refused(t, contract.ExitRefused, "baseline is changed: ", "wskit doctor`", "The baseline is not in place", "nobody there")
}

// The account answers well, and in that time somebody changes a file of a part.
func TestNoMarkAfterAHandEditDuringTheAnswer(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{markPreview, markApply} {
		l := newStableLab(t, newPartsLab(t)).withBaseline(t)
		receipt := filepath.Join(l.root, labReceiptPath)
		l.answer = func() (asaccount.Answer, error) {
			if err := os.WriteFile(receipt, []byte("{}\n"), 0o600); err != nil {
				t.Error(err)
			}
			return says0(goodAnswer)()
		}
		l.asked = nil
		l.want(t, contract.ExitRefused, "baseline is changed: ", args...)
		if got := l.points(t); len(l.asked) != 1 || len(got.Points) != 0 {
			t.Errorf("wskit %v asked %q, and the points are %+v", args, l.asked, got)
		}
	}
}

// A mark was cut off before the list for every account was written. The next list of an
// administrator repairs it, and until then an ordinary account sees the old one.
func TestAMarkThatWasCutOffBeforeThePublicList(t *testing.T) {
	t.Parallel()
	l := newStableLab(t, newPartsLab(t)).withBaseline(t)
	l.want(t, contract.ExitDone, "Marked", markApply...)
	public := filepath.Join(l.public, "restore-points.json")
	old, err := os.ReadFile(public) //nolint:gosec // the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	l.want(t, contract.ExitDone, "Marked", markApply...)
	whole := l.points(t)
	for name, text := range map[string]string{"old": string(old), "half": string(old[:len(old)/2])} {
		if err := os.WriteFile(public, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		l.opts.geteuid = func() int { return 501 }
		if _, shown := l.run(t, listPoints...); strings.Contains(shown, string(whole.Stable)) {
			t.Fatalf("%s: the made-up cut is not there:\n%s", name, shown)
		}
		l.opts.geteuid = func() int { return 0 }
		l.want(t, contract.ExitDone, string(whole.Stable), listPoints...)
		if got := l.points(t); got.Stable != whole.Stable || len(got.Points) != 2 {
			t.Errorf("%s: after the list of an administrator every account sees %+v", name, got)
		}
	}
}

func TestNoMarkWhileAChangeWaits(t *testing.T) {
	t.Parallel()
	lab, _, machine, approved := guardedLab(t)
	l := newStableLab(t, lab)
	lab.timer.connect(guard.PrivateNetworkSSH)
	lab.want(t, contract.ExitPersonMustAct, "waits for you", approved("apply")...)
	waiting := machine()
	l.asked = nil
	l.refused(t, contract.ExitRecoveryBlocks, "wskit disarm")
	if len(l.asked) != 0 {
		t.Errorf("the account was asked: %q", l.asked)
	}
	assertMachine(t, "after the refusals", machine(), waiting)
}

func TestMarkStableIsForAnAdministrator(t *testing.T) {
	t.Parallel()
	l := newStableLab(t, newPartsLab(t)).withBaseline(t)
	l.asked = nil
	l.want(t, contract.ExitRefused, "takes no --approve-plan", append(slices.Clone(markApply), "--approve-plan", "000000000000")...)
	l.opts.geteuid = func() int { return 501 }
	l.refused(t, contract.ExitPersonMustAct, "this needs an administrator; nothing was marked", "sudo /opt/agent-workstation-kit/bin/wskit restore-points mark-stable")
	l.want(t, contract.ExitPersonMustAct, "--config '/tmp/it'\\''s here.toml'", append(slices.Clone(markPreview), "--config", "/tmp/it's here.toml")...)
	l.opts.StablePoint, l.opts.geteuid = nil, func() int { return 0 }
	l.want(t, contract.ExitRefused, "not implemented", markPreview...)
	if len(l.asked) != 0 {
		t.Errorf("the account was asked: %q", l.asked)
	}
}

// The account of the agents is real here, with its real parts and its real check.
func TestMarkStableAsksTheRealCheck(t *testing.T) {
	h := newCheckedHome(t)
	l := newStableLab(t, newPartsLab(t)).withBaseline(t)
	l.answer = func() (asaccount.Answer, error) {
		r := h.run("audit-agent", "verify", "--json")
		return asaccount.Answer{ExitCode: int(ExitCodeFor(r.err)), Stdout: []byte(r.stdout), Stderr: r.stderr}, nil
	}
	l.refused(t, contract.ExitRefused, "the journal of wskit knows of no apply")
	h.ok(t, applyMCP...)
	h.ok(t, applyAudit...)
	says(t, l.want(t, contract.ExitDone, "Marked", markApply...), "asked as helper: agent-settings, mcp, shell, tools\n")
	last := lastRunOf(t, h)
	if refs := l.points(t).Points[0].AccountRefs; len(refs) != 1 || !slices.Equal(refs[0].Receipts, []contract.RunID{last}) {
		t.Errorf("the point names %+v, and the last apply is %s", refs, last)
	}
	// The record still says that all is in place, and the live check does not.
	record := h.read(t, auditRecord)
	h.write(t, pluginsFile, "mine\n")
	l.refused(t, contract.ExitRefused, "shell was changed by somebody")
	if h.read(t, auditRecord) != record {
		t.Error("the check changed the record")
	}
}

func lastRunOf(t *testing.T, h *toolsHome) contract.RunID {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(h.partJournal(contract.UnitAuditAgent), "receipts", "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the results of audit-agent = %q, %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var r contract.Receipt
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r.RunID
}

func TestAgentAccountOfPlan(t *testing.T) {
	t.Parallel()
	sel := planner.Selectors{Platform: "macos-26"}
	for name, tc := range map[string]struct{ config, want string }{
		"an account of their own": {"purpose = \"agent-host\"\n[accounts]\nsetup = \"boss\"\nagent = \"helper\"\n", "helper"},
		"one account":             {"purpose = \"developer\"\n[accounts]\nsetup = \"boss\"\n", "boss"},
		"no name":                 {"purpose = \"developer\"\n", ""},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(tc.config), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := agentAccountOfPlan(t.Context(), path, sel)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%s: %q, %v, want %q", name, got, err, tc.want)
		}
		if tc.want == "" && ExitCodeFor(err) != contract.ExitRefused {
			t.Errorf("%s: %v", name, err)
		}
	}
}
