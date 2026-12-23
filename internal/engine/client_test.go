package engine_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	clientHome      = "/fixture/account"
	clientTarget    = clientHome + "/tunnel.conf"
	clientExtra     = clientHome + "/hook.conf"
	clientOriginal  = "existing configuration\n"
	clientInstalled = "managed configuration\n"
	clientHook      = "managed hook\n"
	clientTool      = "/usr/bin/true"
	clientOutput    = "tool output\n"
)

func clientTime() time.Time { return time.Unix(123456, 0).UTC() }

func clientJournal(w *world) string {
	return filepath.Join(w.root, clientHome, "state", "journal")
}

func clientRunDir(w *world) string {
	return filepath.Join(w.root, clientHome, "run")
}

func newClientWorld(t *testing.T) *world {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("client transactions require a non-root account")
	}
	w := worldAt(t.TempDir())
	w.journal = clientJournal(w)
	if err := os.MkdirAll(filepath.Join(w.root, clientHome), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(w.root, clientTarget)
	if err := os.WriteFile(target, []byte(clientOriginal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o640); err != nil { //nolint:gosec // Restore must preserve group-read on this synthetic file.
		t.Fatal(err)
	}
	return w
}

// Route contained launches to a synthetic host tool. The test root is never
// passed to a real host command.
func clientEngine(t *testing.T, w *world, mods ...func(*engine.Options)) *engine.Engine {
	t.Helper()
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if !slices.Equal(argv, []string{clientTool}) {
			return platform.ExecResult{}, fmt.Errorf("unexpected tool invocation: %v", argv)
		}
		return platform.ExecResult{Stdout: clientOutput}, nil
	})
	w.cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if spec.Scope != contract.ScopeUser {
			return contract.CommandResult{}, fmt.Errorf("tool scope = %q, want user", spec.Scope)
		}
		res, err := runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if err == nil && spec.Output != nil {
			_, err = spec.Output.Write([]byte(res.Stdout))
		}
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	})
	opts := engine.Options{
		JournalDir: w.journal, AccountRunDir: clientRunDir(w), Root: w.root, Containment: w.cont,
		Inspector: w.table.Inspector(w.table.Spawn()), Now: clientTime,
	}
	for _, mod := range mods {
		mod(&opts)
	}
	e, err := engine.NewClient(clientHome, opts)
	if err != nil {
		t.Fatal(err)
	}
	seedAccountBaseline(t, w.journal)
	return e
}

type clientUnit struct {
	root       string
	desc       contract.Description
	failVerify bool
}

func newClientUnit(w *world) *clientUnit {
	return &clientUnit{
		root: w.root,
		desc: contract.Description{
			Unit: contract.UnitBrowserTunnel, Scope: contract.ScopeUser,
			OwnedPaths: []string{clientTarget, clientExtra},
		},
	}
}

func (u *clientUnit) ID() contract.UnitID { return contract.UnitBrowserTunnel }

func (u *clientUnit) Describe(context.Context) (contract.Description, error) { return u.desc, nil }

func (u *clientUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{Unit: u.ID()}, nil
}

func (u *clientUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if p.Unit != u.ID() || p.ID != "" || p.Digest != "" {
		return fmt.Errorf("unexpected client plan identity: %+v", p)
	}
	if err := u.checkFiles(false); err != nil {
		return errors.Join(errNotRestored, err)
	}
	owner := contract.Owner{UID: os.Geteuid(), GID: os.Getegid()}
	if err := tx.WriteFile(ctx, clientTarget, []byte(clientInstalled), 0o600, owner); err != nil {
		return err
	}
	if _, err := tx.Run(ctx, contract.Command{Argv: []string{clientTool}}); err != nil {
		return err
	}
	return tx.WriteFile(ctx, clientExtra, []byte(clientHook), 0o600, owner)
}

func (u *clientUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	res := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeFailed}
	if u.failVerify {
		return res, nil
	}
	if err := u.checkFiles(true); err != nil {
		return res, err
	}
	res.Outcome = contract.OutcomeVerified
	return res, nil
}

func (u *clientUnit) Revert(context.Context, contract.Tx, contract.Receipt) error {
	return engine.ErrUnsupported
}

func (u *clientUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: u.ID()}, nil
}

func (u *clientUnit) checkFiles(applied bool) error {
	want, mode := clientOriginal, os.FileMode(0o640)
	if applied {
		want, mode = clientInstalled, 0o600
	}
	path := filepath.Join(u.root, clientTarget)
	got, err := os.ReadFile(path) //nolint:gosec // synthetic account inside the test root
	if err != nil {
		return fmt.Errorf("read account file: %w", err)
	}
	if string(got) != want {
		return fmt.Errorf("account file = %q, want %q", got, want)
	}
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat account file: %w", err)
	}
	if st.Mode().Perm() != mode {
		return fmt.Errorf("account file mode = %o; want %o", st.Mode().Perm(), mode)
	}
	got, err = os.ReadFile(filepath.Join(u.root, clientExtra)) //nolint:gosec // synthetic account inside the test root
	if !applied && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read hook file: %w", err)
	}
	if !applied || string(got) != clientHook {
		return fmt.Errorf("hook file = %q, applied = %v", got, applied)
	}
	return nil
}

func assertClientRun(t *testing.T, w *world, outcome contract.Outcome) {
	t.Helper()
	if err := newClientUnit(w).checkFiles(outcome == contract.OutcomeVerified); err != nil {
		t.Fatal(err)
	}
	rec := w.record(t)
	if rec == nil || rec.Status != engine.StatusIdle || rec.Claim != nil || !rec.Client ||
		rec.Scope != contract.ScopeUser || rec.PlanID != "" || rec.PlanDigest != "" || rec.PlanDigestKind != "" {
		t.Fatalf("client record = %+v", rec)
	}
	r := w.receipt(t, rec.RunID)
	if r == nil || r.Unit != contract.UnitBrowserTunnel || r.Outcome != outcome ||
		r.PlanDigest != "" || !r.Time.Equal(clientTime()) {
		t.Fatalf("client receipt = %+v", r)
	}
	for _, dir := range []string{filepath.Join(w.root, clientHome), w.journal, filepath.Join(w.journal, "receipts")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.Contains(entry.Name(), ".wskit-tmp-") {
				t.Fatalf("unexpected temporary file: %s", entry.Name())
			}
		}
	}
}

func TestClientTransactionUsesAccountJournal(t *testing.T) {
	w := newClientWorld(t)
	var toolLog bytes.Buffer
	e := clientEngine(t, w, func(o *engine.Options) { o.ToolLog = &toolLog })
	u := newClientUnit(w)
	p := contract.Plan{Unit: u.ID(), ID: "preview", Digest: "local-preview"}
	if err := e.Apply(t.Context(), u, p); err != nil {
		t.Fatal(err)
	}
	assertClientRun(t, w, contract.OutcomeVerified)
	if toolLog.String() != clientOutput {
		t.Fatalf("tool log = %q", toolLog.String())
	}
	if _, err := os.Stat(w.hostLock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("host lock touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(clientRunDir(w), "account-setup.lock")); err != nil {
		t.Fatal(err)
	}
	planned, _ := w.engine(t, func(o *engine.Options) {
		o.HostLock = ""
		o.AccountRunDir = clientRunDir(w)
	})
	if res, err := planned.Resume(t.Context(), nil, engine.ResumeOptions{}); err != nil || res.Action != engine.ResumeNothing {
		t.Fatalf("planned engine reading idle client journal: %+v, %v", res, err)
	}
}

func TestClientFailedVerifyRestoresAccountFiles(t *testing.T) {
	w := newClientWorld(t)
	e := clientEngine(t, w)
	u := newClientUnit(w)
	u.failVerify = true
	if err := e.Apply(t.Context(), u, contract.Plan{}); !errors.Is(err, engine.ErrVerifyFailed) {
		t.Fatalf("apply = %v, want verification failure", err)
	}
	assertClientRun(t, w, contract.OutcomeFailed)
}

func TestClientAndPlannedAccountApplyShareLock(t *testing.T) {
	w := newClientWorld(t)
	client := clientEngine(t, w)
	planned, _ := w.engine(t, func(o *engine.Options) {
		o.HostLock = ""
		o.AccountRunDir = clientRunDir(w)
	})
	started, release := make(chan struct{}), make(chan struct{})
	w.cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		close(started)
		<-release
		return contract.CommandResult{}, nil
	})
	applied := make(chan error, 1)
	go func() { applied <- client.Apply(t.Context(), newClientUnit(w), contract.Plan{}) }()
	select {
	case <-started:
	case err := <-applied:
		t.Fatalf("client failed before starting its tool: %v", err)
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err := planned.Apply(ctx, newClientUnit(w), contract.Plan{Unit: contract.UnitBrowserTunnel})
	close(release)
	if applyErr := <-applied; applyErr != nil {
		t.Fatal(applyErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("planned apply = %v, want deadline while waiting for the account lock", err)
	}
}

func TestClientRefusesPathsAndHostChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*world, *clientUnit)
	}{
		{"outside home", func(_ *world, u *clientUnit) { u.desc.OwnedPaths = []string{pathA} }},
		{"similar prefix", func(_ *world, u *clientUnit) { u.desc.OwnedPaths = []string{clientHome + "-other/config"} }},
		{"journal files", func(_ *world, u *clientUnit) { u.desc.OwnedPaths = []string{clientHome + "/state/journal/record.json"} }},
		{"run files", func(_ *world, u *clientUnit) { u.desc.OwnedPaths = []string{clientHome + "/run/account-setup.lock"} }},
		{"root scope", func(_ *world, u *clientUnit) { u.desc.Scope = contract.ScopeRoot }},
		{"host state", func(_ *world, u *clientUnit) { u.desc.OwnedStateKeys = []contract.StateKey{platform.HostnameKeyStatic} }},
		{"irreversible state", func(_ *world, u *clientUnit) { u.desc.Irreversible = []string{"host operation"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newClientWorld(t)
			e := clientEngine(t, w)
			u := newClientUnit(w)
			tc.edit(w, u)
			if err := e.Apply(t.Context(), u, contract.Plan{}); !errors.Is(err, engine.ErrClientScope) {
				t.Fatalf("apply = %v, want refusal", err)
			}
			if r := w.record(t); r != nil {
				t.Fatalf("wrote a record for a refused apply: %+v", r)
			}
		})
	}
	t.Run("symlink parent", func(t *testing.T) {
		w := newClientWorld(t)
		e := clientEngine(t, w)
		outside := filepath.Join(w.dir, "outside")
		if err := os.Mkdir(outside, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(w.root, clientHome, "alias")); err != nil {
			t.Fatal(err)
		}
		u := newClientUnit(w)
		u.desc.OwnedPaths = []string{clientHome + "/alias/config"}
		if err := e.Apply(t.Context(), u, contract.Plan{}); !errors.Is(err, engine.ErrPathLink) {
			t.Fatalf("apply = %v, want link refusal", err)
		}
	})
}
