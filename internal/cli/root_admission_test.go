package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestRootExecutableAdmission(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		uid      int
		path     string
		execErr  error
		trustErr error
		wantErr  bool
	}{
		{name: "non-root", uid: 1000},
		{name: "staged", path: stagedExecutable},
		{name: "unstaged", path: "/opt/lab/bin/wskit", wantErr: true},
		{name: "missing executable", execErr: errors.New("missing"), wantErr: true},
		{name: "untrusted staged path", path: stagedExecutable, trustErr: errors.New("writable"), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checks := 0
			err := checkRootExecutable(tc.uid, func() (string, error) {
				checks++
				return tc.path, tc.execErr
			}, func(path string) error {
				if path != stagedExecutable {
					t.Fatalf("trusted check given %q", path)
				}
				return tc.trustErr
			})
			if tc.wantErr != errors.Is(err, errNotStagedRoot) {
				t.Errorf("executable check returned %v", err)
			}
			if tc.uid != 0 && checks != 0 {
				t.Errorf("checked executable for non-root")
			}
		})
	}
}

func TestUnstagedRootExitsFiveBeforeCommand(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--help"}, {"version"}, {"--json", "unknown"}} {
		var out, stderr bytes.Buffer
		err := Execute(t.Context(), args, Options{
			Stdout: &out, Stderr: &stderr, Getenv: func(string) string { return "" },
			checkExecutable: func() error { return errNotStagedRoot },
		})
		if ExitCodeFor(err) != contract.ExitNotStagedRoot {
			t.Fatalf("%v exit = %d (%v)", args, ExitCodeFor(err), err)
		}
		if args[0] == "--json" {
			var result contract.CLIError
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Code != contract.ExitNotStagedRoot ||
				result.Class != string(ClassNotStagedRoot) || stderr.Len() != 0 {
				t.Fatalf("unexpected JSON refusal: %s (%v)", out.String(), err)
			}
		} else if out.Len() != 0 || !strings.Contains(stderr.String(), stagedExecutable) {
			t.Fatalf("unexpected output from an unstaged command: %s / %s", out.String(), stderr.String())
		}
	}
}

type cliRootUnit struct{ *contracttest.FileUnit }

func (u cliRootUnit) Describe(ctx context.Context) (contract.Description, error) {
	desc, err := u.FileUnit.Describe(ctx)
	if err != nil {
		return contract.Description{}, err
	}
	desc.Scope = contract.ScopeRoot
	return desc, nil
}

func (cliRootUnit) CheckPreconditions(context.Context, contract.Plan) error {
	return errors.New("preconditions should not run without root")
}

func TestRootCLIRecordsMissingPrivilege(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("this journey exercises an unsuccessful privilege hand-over")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	table := platformtest.NewProcessTable("boot")
	journal := filepath.Join(dir, "journal")
	e, err := engine.New(engine.Options{
		JournalDir: journal, HostLock: filepath.Join(dir, "host.lock"), Root: dir,
		Scope: contract.ScopeRoot, Inspector: table.Inspector(table.Spawn()),
		Containment: platformtest.NewContainment(table),
	})
	if err != nil {
		t.Fatal(err)
	}
	u := cliRootUnit{contracttest.NewFileUnit(contract.UnitBaseline, "/etc/example.conf", nil)}
	calls := 0
	var out, stderr bytes.Buffer
	opts := Options{
		Stdout: &out, Stderr: &stderr,
		ResolveRootStep: func(_ context.Context, selection RootSelection) (*RootStep, error) {
			calls++
			if len(selection.Units) != 1 || selection.Units[0] != u.ID() {
				t.Fatalf("unexpected selection: %+v", selection)
			}
			return &RootStep{Engine: e, Unit: u, Plan: contract.Plan{Unit: u.ID()}}, nil
		},
	}
	if err := Execute(t.Context(), []string{"baseline", "apply"}, opts); !errors.Is(err, ErrNotImplemented) || calls != 0 {
		t.Fatalf("preview unexpectedly resolved an apply: %v (calls %d)", err, calls)
	}
	stderr.Reset()
	err = Execute(t.Context(), []string{"setup", "--unit", "baseline", "--apply", "--approve-plan", "declined", "--json"}, opts)
	if ExitCodeFor(err) != contract.ExitPersonMustAct || calls != 1 {
		t.Fatalf("unexpected apply: %v (calls %d)", err, calls)
	}
	var blocked contract.CLIError
	if err := json.Unmarshal(out.Bytes(), &blocked); err != nil || blocked.Class != string(ClassPersonMustAct) {
		t.Fatalf("unexpected failed hand-over result: %s (%v)", out.String(), err)
	}
	entries, err := os.ReadDir(filepath.Join(journal, "handovers"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("hand-over was not persisted: %v (%v)", entries, err)
	}
}
