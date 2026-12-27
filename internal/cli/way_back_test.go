package cli

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
)

var wayBack = []string{"revert", "--to", "stable"}

// wayBackLab is a machine with made-up administrator parts. Each one writes one file
// with the text that texts names.
type wayBackLab struct {
	*stableLab
	texts map[contract.UnitID]string
}

func newWayBackLab(t *testing.T) *wayBackLab {
	t.Helper()
	l := &wayBackLab{stableLab: newStableLab(t, newPartsLab(t)), texts: map[contract.UnitID]string{}}
	for _, id := range []contract.UnitID{contract.UnitMachineIdentity, contract.UnitMeshVPN, contract.UnitFirewall, contract.UnitResourceLimits} {
		file := "/etc/kit-lab/" + id.String()
		l.parts.Parts[id] = managedPart{
			id: id, sel: planner.Selectors{Platform: "ubuntu-26.04"}, keys: []contract.ConfigKey{labOption}, accounts: true,
			new: func() (*managed.Unit, error) {
				return managed.New(managed.Options{
					Unit: id, Host: labHost(l.partsLab), Dir: "/var/lib/agent-workstation-kit/parts/" + id.String(), Paths: []string{file},
					Want: func(context.Context, contract.Inputs) (managed.Want, error) {
						return managed.Want{Files: []managed.File{{Path: file, Data: []byte(l.texts[id])}}}, nil
					},
				})
			},
		}.connect()
	}
	writeLabFile(t, filepath.Join(l.root, "/etc/kit-lab/keep"), "")
	l.withBaseline(t)
	return l
}

// labOption is the option that the made-up parts take from the person.
const labOption contract.ConfigKey = "ssh.port"

// apply applies a part so that its file has the text. more are other arguments.
func (l *wayBackLab) apply(t *testing.T, id contract.UnitID, text string, more ...string) {
	t.Helper()
	l.texts[id] = text
	args := append([]string{id.String(), "apply"}, more...)
	phrase := l.preview(t, slices.Clone(args)...).ApprovalPhrase
	l.want(t, contract.ExitDone, "is applied", append(args, "--apply", "--approve-plan", phrase)...)
}

// options writes a file for --config with the accounts of the machine and the lines.
func (l *wayBackLab) options(t *testing.T, lines ...string) []string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "machine.toml")
	text := "purpose = \"agent-host\"\n[accounts]\nsetup = \"boss\"\nagent = \"helper\"\n" + strings.Join(lines, "\n") + "\n"
	writeLabFile(t, file, text)
	return []string{"--config", file}
}

// remembered are the options of the last apply of a part.
func (l *wayBackLab) remembered(t *testing.T, id contract.UnitID) map[contract.ConfigKey]string {
	t.Helper()
	all, err := rememberedOptions(l.parts.Parts, []contract.UnitID{id})
	if err != nil {
		t.Fatal(err)
	}
	return all[id]
}

// etc is every file and folder that the parts change on the machine, with its mode.
func (l *wayBackLab) etc(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(filepath.Join(l.root, "etc"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b.WriteString(path + " " + info.Mode().String())
		if !d.IsDir() {
			data, err := os.ReadFile(path) //nolint:gosec // the test's own folder
			if err != nil {
				return err
			}
			b.WriteString(" " + string(data))
		}
		b.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func (l *wayBackLab) undo(t *testing.T, id contract.UnitID) {
	t.Helper()
	l.want(t, contract.ExitDone, "is undone", id.String(), "revert", "--apply", "--approve-plan", l.preview(t, id.String(), "revert").ApprovalPhrase)
}

func (l *wayBackLab) mark(t *testing.T) {
	t.Helper()
	l.want(t, contract.ExitDone, "Marked", markApply...)
}

// files is everything on the machine and in the journal of the administrator.
func (l *wayBackLab) files(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, dir := range []string{l.root, l.journal} {
		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path) //nolint:gosec // the test's own folders
			b.WriteString(path + " " + string(data) + "\n")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

// list runs revert --to stable in both forms and checks that it changes nothing.
func (l *wayBackLab) list(t *testing.T, code contract.ExitCode) (wayBackDocument, string) {
	t.Helper()
	before := l.files(t)
	text := l.want(t, code, "", wayBack...)
	var doc wayBackDocument
	if err := json.Unmarshal([]byte(l.want(t, code, "", append(slices.Clone(wayBack), "--json")...)), &doc); err != nil {
		t.Fatal(err)
	}
	if l.files(t) != before {
		t.Error("the list changed the machine or the journal")
	}
	first, _, _ := strings.Cut(text, "\n")
	if !strings.HasPrefix(first, "Nothing was changed") || doc.Changed {
		t.Errorf("the first line is %q, and changed = %t", first, doc.Changed)
	}
	if !strings.HasSuffix(strings.TrimSpace(text), accountsNotCovered) || !strings.HasPrefix(accountsNotCovered, "The parts of the accounts are not covered.") || doc.AccountsCovered {
		t.Errorf("it does not end with the parts of the accounts:\n%s", text)
	}
	return doc, text
}

// The person runs the steps of the list, and then the machine is as at the mark.
func TestWayBackIsAListThatLeadsToTheMark(t *testing.T) {
	t.Parallel()
	l := newWayBackLab(t)
	l.apply(t, contract.UnitMachineIdentity, "name\n")
	l.mark(t)
	doc, text := l.list(t, contract.ExitDone)
	says(t, text, "there is no step to run", "no part for administrators was applied or taken out")
	if len(doc.Undo)+len(doc.CannotGoBack) != 0 || strings.Contains(text, " revert") {
		t.Errorf("without a change the list is %+v:\n%s", doc, text)
	}

	marked := l.etc(t)
	// The order of the setup counts, and not the order in which the parts were applied.
	l.apply(t, contract.UnitResourceLimits, "limits\n")
	l.apply(t, contract.UnitMeshVPN, "mesh\n")
	l.apply(t, contract.UnitFirewall, "rules\n")
	l.apply(t, contract.UnitFirewall, "more rules\n") // still first applied after the mark
	doc, text = l.list(t, contract.ExitPersonMustAct)
	first, _, _ := strings.Cut(text, "\n")
	says(t, first, "Nothing was changed.", "a person runs these steps", string(doc.Point))
	want := []contract.UnitID{contract.UnitResourceLimits, contract.UnitFirewall, contract.UnitMeshVPN}
	var got []contract.UnitID
	at := 0
	for _, s := range doc.Undo {
		got = append(got, s.Unit)
		next := strings.Index(text[at:], s.Command+"\n")
		if s.Command != rootCommand(s.Unit, contract.VerbRevert) || next < 0 {
			t.Errorf("the text does not name %q after the step before:\n%s", s.Command, text)
			continue
		}
		at += next
	}
	if !slices.Equal(got, want) || len(doc.CannotGoBack) != 0 {
		t.Errorf("the list is %+v, want the undo of %q", doc, want)
	}
	if l.etc(t) == marked {
		t.Fatal("the parts changed nothing on the machine")
	}
	for _, id := range got {
		l.undo(t, id)
	}
	if now := l.etc(t); now != marked {
		t.Errorf("after the steps the machine is\n%s\nand at the mark it was\n%s", now, marked)
	}
	if doc, text = l.list(t, contract.ExitDone); len(doc.Undo) != 0 {
		t.Errorf("after the steps the list is\n%s", text)
	}
}

func TestWayBackNamesPartsThatCannotGoBack(t *testing.T) {
	t.Parallel()
	l := newWayBackLab(t)
	l.apply(t, contract.UnitMachineIdentity, "at the mark\n")
	l.apply(t, contract.UnitResourceLimits, "at the mark\n")
	for _, id := range []contract.UnitID{contract.UnitMeshVPN, contract.UnitFirewall} {
		l.apply(t, id, "at the mark\n", l.options(t, "[ssh]", "port = 2222")...)
	}
	l.mark(t)
	marked := l.remembered(t, contract.UnitMeshVPN)
	l.apply(t, contract.UnitMeshVPN, "later\n", l.options(t, "[ssh]", "port = 2244")...)
	l.undo(t, contract.UnitFirewall)
	l.undo(t, contract.UnitResourceLimits) // and applied anew: the text of the mark, and another apply
	l.apply(t, contract.UnitResourceLimits, "at the mark\n")
	doc, text := l.list(t, contract.ExitPersonMustAct)
	if len(doc.Undo) != 0 || strings.Contains(text, "Undo these parts") {
		t.Errorf("a part of the mark is on the list of undos:\n%s", text)
	}
	reasons := map[contract.UnitID]string{
		contract.UnitMeshVPN:        "It was applied again after the mark",
		contract.UnitResourceLimits: "It was applied again after the mark",
		contract.UnitFirewall:       "It was taken out after the mark",
	}
	if len(doc.CannotGoBack) != len(reasons) {
		t.Errorf("cannot go back: %+v, want %d parts", doc.CannotGoBack, len(reasons))
	}
	says(t, text, "These parts cannot go back to the point:")
	for _, s := range doc.CannotGoBack {
		if want := reasons[s.Unit]; want == "" || !strings.HasPrefix(s.Reason, want) || !strings.HasSuffix(s.Instead, rootCommand(s.Unit, contract.VerbApply, "--config", "FILE")) {
			t.Errorf("%s: %q %q", s.Unit, s.Reason, s.Instead)
		}
		says(t, text, "  "+s.Unit.String()+": "+s.Reason+"\n    "+s.Instead+"\n")
		want := []string{"[ssh]", `port = "2222"`}
		if s.Unit == contract.UnitResourceLimits { // it had no options
			want = nil
		}
		if !slices.Equal(s.File, want) {
			t.Errorf("%s: the options from the mark are %q, want %q", s.Unit, s.File, want)
		}
		if s.Unit == contract.UnitMeshVPN {
			says(t, text, "      [ssh]\n      port = \"2222\"\n", `accounts.agent = "helper"`)
			// The command can be typed from the list, and the options are those of the mark.
			l.apply(t, s.Unit, "at the mark\n", l.options(t, s.File...)...)
			if now := l.remembered(t, s.Unit); !maps.Equal(now, marked) || now[labOption] != "2222" {
				t.Errorf("after the apply from the list the options are %v, and at the mark they were %v", now, marked)
			}
		}
	}
	// The options are for the administrator, and not for every account.
	public, err := os.ReadFile(filepath.Join(l.public, "restore-points.json")) //nolint:gosec // the test's own folder
	if err != nil || strings.Contains(string(public), "2222") || strings.Contains(string(public), "options") {
		t.Errorf("the list for every account is %s (%v)", public, err)
	}
}

// A part of the mark stays, and one that it needs is undone. The list says that it can wait
// for a check, doctor names it, and until the check nobody can make a new mark.
func TestWayBackSaysThatAPartCanWait(t *testing.T) {
	t.Parallel()
	w := newWholeLab(t, false)
	w.apply(t, contract.UnitMachineIdentity)
	w.apply(t, contract.UnitAccounts)
	l := newStableLab(t, w.partsLab)
	l.want(t, contract.ExitDone, "Marked", markApply...)
	const sentence = "After an undo, a part that stays can wait for a check, and `sudo /opt/agent-workstation-kit/bin/wskit doctor` names it with the command for the check."
	list := func(code contract.ExitCode) {
		t.Helper()
		if text := l.want(t, code, "", wayBack...); strings.Count(text, sentence+"\n") != 1 {
			t.Errorf("the list does not say once that a part can wait:\n%s", text)
		}
		var doc wayBackDocument
		if err := json.Unmarshal([]byte(l.want(t, code, "", append(slices.Clone(wayBack), "--json")...)), &doc); err != nil || doc.AfterAnUndo != sentence {
			t.Errorf("the JSON says %q (%v)", doc.AfterAnUndo, err)
		}
	}
	list(contract.ExitDone)

	w.undo(t, contract.UnitMachineIdentity)
	list(contract.ExitPersonMustAct)
	l.want(t, contract.ExitPersonMustAct, "sudo /opt/agent-workstation-kit/bin/wskit accounts verify", "doctor")
	l.refused(t, contract.ExitRefused, "no point was marked as stable", "accounts is waits-for-check: ")

	l.want(t, contract.ExitDone, checkedAgain, "accounts", "verify")
	l.want(t, contract.ExitDone, "Marked", markApply...)
}

// A part without options of its own, and a mark from before the marks named options.
func TestWayBackWithoutOptionsInTheMark(t *testing.T) {
	t.Parallel()
	s := newWayBackStayer(contract.UnitPower, "Reason.", "Keep it as it is", nil)
	if want := "Keep it as it is, or apply it. The mark names no options of it: " + rootCommand(contract.UnitPower, contract.VerbApply); s.Instead != want {
		t.Errorf("instead = %q, want %q", s.Instead, want)
	}
	if text := s.text(); strings.Contains(text, configFile) || len(s.File)+len(s.FromPlan) != 0 {
		t.Errorf("without options it names a file:\n%s", text)
	}
}

func TestNoWayBackWithoutAGoodMark(t *testing.T) {
	t.Parallel()
	l := newWayBackLab(t)
	l.apply(t, contract.UnitMachineIdentity, "name\n")
	refused := func(code contract.ExitCode, says string) {
		t.Helper()
		before := l.files(t)
		text := l.want(t, code, says, wayBack...)
		if !strings.Contains(text, "nothing was changed") || strings.Contains(text, " revert\n") || strings.Contains(text, "machine-identity") {
			t.Errorf("without a good mark it says:\n%s", text)
		}
		if l.files(t) != before {
			t.Error("the command changed something")
		}
	}
	refused(contract.ExitRefused, "This machine has no mark stable, so there is no way back to list")
	l.fresh = func() (bool, error) { return true, nil }
	refused(contract.ExitRefused, "This machine has no mark stable")
	l.fresh = nil

	l.mark(t)
	point := l.points(t).Points[0]
	if point.Machine != l.machine {
		t.Errorf("the mark names the machine %q", point.Machine)
	}
	l.list(t, contract.ExitDone)
	here := l.machine
	l.machine = contract.Digest(strings.Repeat("b", 64))
	refused(contract.ExitRefused, "was made on another machine")
	l.machine = ""
	refused(contract.ExitFailed, "Whether the mark "+string(point.ID)+" belongs to this machine is not known")
	l.machine = here

	file := filepath.Join(l.journal, "points", string(point.ID)+".json")
	data, err := os.ReadFile(file) //nolint:gosec // the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	without := strings.Replace(string(data), `"machine": "`+string(here)+`"`, `"machine": ""`, 1)
	for text, want := range map[string]struct {
		code contract.ExitCode
		says string
	}{
		without:                    {contract.ExitRefused, "does not say on which machine it was made"},
		string(data[:len(data)/2]): {contract.ExitFailed, "The mark or the journal cannot be read"},
		strings.Replace(string(data), `"units": [`, `"units": [{},`, 1): {contract.ExitFailed, "The mark or the journal cannot be read"},
	} {
		if text == string(data) {
			t.Fatal("the mark was not changed")
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		refused(want.code, want.says)
	}
}

func TestWayBackOnlyLists(t *testing.T) {
	t.Parallel()
	l := newWayBackLab(t)
	l.mark(t)
	for _, more := range [][]string{{"--apply"}, {"--approve-plan", "000000000000"}, {"--journal", l.journal}, {"--drift", "stop"}} {
		l.want(t, contract.ExitRefused, "takes no "+more[0]+", because it only lists the way back", append(slices.Clone(wayBack), more...)...)
	}
	l.want(t, contract.ExitRefused, "--to stable, which only lists the way back", "revert", "--to", "sp-audit-agent-12345678")
	l.opts.geteuid = func() int { return 501 }
	l.want(t, contract.ExitPersonMustAct, "this needs an administrator, and nothing was changed", wayBack...)
	l.want(t, contract.ExitPersonMustAct, "sudo /opt/agent-workstation-kit/bin/wskit revert --to stable", wayBack...)
	l.opts.StablePoint, l.opts.geteuid = nil, func() int { return 0 }
	l.want(t, contract.ExitRefused, "not implemented", wayBack...)
}

func TestNoWayBackWhileAChangeWaits(t *testing.T) {
	t.Parallel()
	lab, _, _, approved := guardedLab(t)
	l := newStableLab(t, lab)
	lab.want(t, contract.ExitPersonMustAct, "waits for you", approved("apply")...)
	l.want(t, contract.ExitRecoveryBlocks, "wskit disarm", wayBack...)

	cut := newWayBackLab(t)
	cut.mark(t)
	editRecord(t, cut.journal, `"status": "idle"`, `"status": "applying"`)
	cut.want(t, contract.ExitRecoveryBlocks, "", wayBack...)
	cut.restart("after-the-cut")
	cut.want(t, contract.ExitRecoveryBlocks, "The apply of baseline was interrupted", wayBack...)
}

// A change starts after the command opened the journal, and arms the safety timer. The
// question is asked under the lock, so nothing is marked and nothing is listed.
func TestAChangeThatArmsTheTimerMeanwhile(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{"mark": markApply, "list": wayBack} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab, _, _, approved := guardedLab(t)
			l := newStableLab(t, lab)
			l.want(t, contract.ExitDone, "Marked", markApply...)
			before := l.points(t)
			lab.timer.connect(guard.PrivateNetworkSSH)
			open, armed := l.opts.StablePoint.Open, false
			l.opts.StablePoint.Open = func(ctx context.Context) (*engine.Engine, error) {
				eng, err := open(ctx)
				if !armed {
					armed = true
					lab.want(t, contract.ExitPersonMustAct, "waits for you", approved("apply")...)
					lab.out.Reset() // only what the outer command says counts
					lab.stderr.Reset()
				}
				return eng, err
			}
			shown := l.want(t, contract.ExitRecoveryBlocks, "wskit disarm", args...)
			if !armed || strings.Contains(shown, "Marked") || strings.Contains(shown, "This is the way back") {
				t.Errorf("armed = %t, and the command says\n%s", armed, shown)
			}
			if after := l.points(t); len(after.Points) != len(before.Points) || after.Stable != before.Stable {
				t.Errorf("the points were %+v and are %+v", before, after)
			}
		})
	}
}

// Help, the page and the manual for agents use the same words.
func TestWayBackHasOneNameEverywhere(t *testing.T) {
	t.Parallel()
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join("..", "..", name)) //nolint:gosec // fixed repository files
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	_, manual, found := strings.Cut(read("AGENTS.md"), "When every part answers, the person can mark the machine")
	if !found {
		t.Fatal("AGENTS.md does not name the mark")
	}
	manual, _, _ = strings.Cut(manual, "\n\n")
	l := newStableLab(t, newPartsLab(t))
	mark := l.want(t, contract.ExitDone, "", append(slices.Clone(markPreview), "--help")...)
	for name, text := range map[string]string{
		"docs/stable-point.md": read("docs/stable-point.md"), "AGENTS.md": manual, "the help of revert": wayBackHelp, "the help of mark-stable": mark,
	} {
		text = strings.Join(strings.Fields(text), " ")
		if !strings.Contains(text, "revert --to stable") || !strings.Contains(text, "lists the way back") {
			t.Errorf("%s does not say that revert --to stable lists the way back", name)
		}
		for _, wrong := range []string{"goes back", "go back to stable", "going back"} {
			if strings.Contains(strings.ToLower(text), wrong) {
				t.Errorf("%s says %q", name, wrong)
			}
		}
	}
	help := strings.Join(strings.Fields(l.want(t, contract.ExitDone, "", "revert", "--help")), " ")
	if !strings.Contains(help, "revert --to stable lists the way back") {
		t.Errorf("the help of revert is\n%s", help)
	}
	short := newRevertCommand(Options{}, &sharedFlags{}).Short
	if !strings.Contains(short, "--to stable only lists") {
		t.Errorf("the one line about revert is %q", short)
	}
}
