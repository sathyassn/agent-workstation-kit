package agentplacement

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// undoAll is the undo of the command: all runs at once.
type undoAll struct {
	*Unit
	receipts []contract.Receipt
}

func (s undoAll) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return s.RevertReceipts(ctx, tx, s.receipts)
}

func (s undoAll) Describe(ctx context.Context) (contract.Description, error) {
	return s.DescribeRevertReceipts(ctx, s.receipts)
}

func (s undoAll) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeVerified}, nil
}

// A block of an earlier installation was in the file before the first run. The hook
// goes off, a person writes a line, and the hook comes on again. The undo of both runs
// takes out only the block that is there now: the earlier block does not come back,
// and the preview says "take out".
func TestTheUndoAfterABreakBringsNoEarlierBlockBack(t *testing.T) {
	const line = "export LATER=1\n"
	home, e := setupEngine(t)
	bashrc := filepath.Join(home, ".bashrc")
	on := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle, ShellHook: boolPtr(true)})
	off := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle})
	earlier := string(render(secondHookBody(shellBash, on.wrapper()), false)) + userBashrc
	write(t, bashrc, earlier)
	var receipts []contract.Receipt
	run(t, e, off, plan(t, e, off, contract.TopologySingle))
	receipts = append(receipts, e.receipt())
	assertFile(t, bashrc, userBashrc)
	appendFile(t, bashrc, line)
	run(t, e, on, plan(t, e, on, contract.TopologySingle))
	receipts = append(receipts, e.receipt())

	saved := func(_ contract.RunID, path string) ([]byte, error) {
		if path == bashrc {
			return []byte(earlier), nil
		}
		return nil, nil
	}
	steps, err := on.PlanRevert(t.Context(), receipts, saved)
	must(t, err)
	found := false
	for _, s := range steps {
		if s.Path == bashrc {
			found = s.Effect == RevertTakeOut
		}
	}
	if !found {
		t.Errorf("the preview for %s: %+v, want take out", bashrc, steps)
	}
	must(t, e.apply(undoAll{Unit: on, receipts: receipts}, contract.Plan{Unit: on.ID()}))
	assertFile(t, bashrc, userBashrc+line)
}

// A person writes a line into a startup file between two applies that both change
// it. The undo of all runs then takes out only the block of the kit: the line stays,
// also in a file that the kit made, and also after three applies. Where nobody
// changed a file between the runs, it goes back as a whole, and a file that the kit
// made with only its block is deleted. The preview says which.
func TestTheUndoAfterSeveralAppliesKeepsLinesBetweenThem(t *testing.T) {
	const line = "export LATER=1\n"
	for name, applies := range map[string]int{"two applies": 2, "three applies": 3} {
		t.Run(name, func(t *testing.T) {
			home, e := setupEngine(t)
			bashrc, zshrc, zprofile := filepath.Join(home, ".bashrc"), filepath.Join(home, ".zshrc"), filepath.Join(home, ".zprofile")
			write(t, bashrc, userBashrc)
			on := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle, ShellHook: boolPtr(true)})
			off := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle})
			var receipts []contract.Receipt
			for i, u := range []*Unit{on, off, on}[:applies] {
				run(t, e, u, plan(t, e, u, contract.TopologySingle))
				receipts = append(receipts, e.receipt())
				if i == 0 { // between the first two applies
					assertFile(t, zshrc, blockBegin+createdBlock+"\n"+hookBody(shellZsh, on.wrapper())+blockEnd+"\n")
					appendFile(t, bashrc, line)
					appendFile(t, zshrc, line)
				}
			}

			before := map[string][]byte{bashrc: []byte(userBashrc)}
			saved := func(_ contract.RunID, path string) ([]byte, error) { return before[path], nil }
			steps, err := on.PlanRevert(t.Context(), receipts, saved)
			must(t, err)
			effects := map[string]RevertStep{}
			for _, s := range steps {
				effects[s.Path] = s
			}
			want := map[string]RevertEffect{zshrc: RevertTakeOut, bashrc: RevertTakeOut, zprofile: RevertRemove}
			if applies == 2 { // the block is out already; the files stay as they are
				want = map[string]RevertEffect{}
			}
			for path, effect := range want {
				if s, ok := effects[path]; !ok || s.Effect != effect || !s.Block {
					t.Errorf("the preview for %s: %+v, want %q of the block", path, s, effect)
				}
			}
			for _, path := range []string{zshrc, bashrc, zprofile} {
				if _, ok := effects[path]; ok && want[path] == "" {
					t.Errorf("the preview changes %s: %+v", path, effects[path])
				}
			}

			must(t, e.apply(undoAll{Unit: on, receipts: receipts}, contract.Plan{Unit: on.ID()}))
			assertFile(t, bashrc, userBashrc+line)
			assertFile(t, zshrc, line)
			assertMissing(t, zprofile)
			assertMissing(t, on.wrapper())
		})
	}
}
