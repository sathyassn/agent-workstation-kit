package agentplacement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// harness applies and reverts units through the real engine. Where the
// engine refuses its journal (a sandbox that shows / as owned by another
// user fails the journal privacy check), it falls back to an in-memory file
// transaction with the same ReplaceFile and ReadBackup contract, and logs
// that it did.
type harness struct {
	t        *testing.T
	e        *engine.Engine
	journal  string
	receipts []contract.Receipt
	backups  map[contract.RunID]map[string][]byte
}

func setupEngine(t *testing.T) (string, *harness) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	home := filepath.Join(root, "account")
	must(t, os.Mkdir(home, 0o700))
	table := platformtest.NewProcessTable("boot")
	journal := filepath.Join(root, "journal")
	e, err := engine.New(engine.Options{
		JournalDir: journal, HostLock: filepath.Join(root, "host.lock"), Scope: contract.ScopeUser,
		Containment: platformtest.NewContainment(table), Inspector: table.Inspector(table.Spawn()),
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, root),
	})
	h := &harness{t: t, e: e, journal: journal, backups: map[contract.RunID]map[string][]byte{}}
	if err != nil {
		if !strings.Contains(err.Error(), "folder is not private") {
			t.Fatal(err)
		}
		t.Logf("engine journal refused here (%v); using the in-memory file transaction", err)
		h.e = nil
	}
	return home, h
}

func (h *harness) plan(u *Unit, topology contract.Topology) (contract.Plan, error) {
	if h.e != nil {
		p, err := h.e.Plan(h.t.Context(), u, contract.Inputs{Topology: topology})
		if err != nil {
			return p, fmt.Errorf("engine plan: %w", err)
		}
		return p, nil
	}
	return u.Plan(h.t.Context(), contract.Inputs{Topology: topology})
}

func (h *harness) apply(step contract.Unit, p contract.Plan) error {
	if h.e != nil {
		if err := h.e.Apply(h.t.Context(), step, p); err != nil {
			return fmt.Errorf("engine apply: %w", err)
		}
		return nil
	}
	d, err := step.Describe(h.t.Context())
	if err != nil {
		return err
	}
	tx := &memTx{
		owned: d.OwnedPaths, run: contract.RunID("run-" + strconv.Itoa(len(h.backups)+1)),
		backups: map[string][]byte{}, all: h.backups,
	}
	if err := step.Apply(h.t.Context(), tx, p); err != nil {
		return err
	}
	h.backups[tx.run] = tx.backups
	h.receipts = append(h.receipts, contract.Receipt{RunID: tx.run, Unit: step.ID(), Changes: tx.changes, Outcome: contract.OutcomeVerified})
	return nil
}

func (h *harness) receipt() contract.Receipt {
	h.t.Helper()
	if h.e == nil {
		return h.receipts[len(h.receipts)-1]
	}
	data, err := os.ReadFile(filepath.Join(h.journal, "record.json")) //nolint:gosec // test journal
	must(h.t, err)
	var record engine.Record
	must(h.t, json.Unmarshal(data, &record))
	data, err = os.ReadFile(filepath.Join(h.journal, "receipts", string(record.RunID)+".json")) //nolint:gosec // test journal
	must(h.t, err)
	var r contract.Receipt
	must(h.t, json.Unmarshal(data, &r))
	return r
}

// memTx implements the file operations the unit uses: ReplaceFile with the
// before-digest check, parents created for a new file, the backup taken on
// first touch, WriteFile for the mode, and ReadBackup of an earlier run.
type memTx struct {
	contract.Tx
	owned   []string
	run     contract.RunID
	backups map[string][]byte
	all     map[contract.RunID]map[string][]byte
	changes []contract.AppliedChange
}

var errUndeclared = errors.New("undeclared path")

func (m *memTx) touch(path string) ([]byte, error) {
	if !slices.Contains(m.owned, path) {
		return nil, fmt.Errorf("%w: %s", errUndeclared, path)
	}
	cur, err := os.ReadFile(path) //nolint:gosec // test file
	if errors.Is(err, fs.ErrNotExist) {
		cur, err = nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if _, ok := m.backups[path]; !ok {
		m.backups[path] = cur
	}
	return cur, nil
}

func (m *memTx) record(path string, action contract.ChangeAction, data []byte) {
	m.changes = append(m.changes, contract.AppliedChange{Change: contract.Change{
		Target: path, Action: action, Before: digest(m.backups[path]), After: digest(data),
	}})
}

func (m *memTx) ReplaceFile(_ context.Context, path string, before contract.Digest, data []byte) error {
	cur, err := m.touch(path)
	if err != nil {
		return err
	}
	if digest(cur) != before {
		return engine.ErrTargetChanged
	}
	switch {
	case data == nil:
		m.record(path, contract.ActionRemove, nil)
		err = os.Remove(path)
	case cur == nil:
		m.record(path, contract.ActionCreate, data)
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			err = os.WriteFile(path, data, 0o600)
		}
	default:
		m.record(path, contract.ActionReplace, data)
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

func (m *memTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if _, err := m.touch(path); err != nil {
		return err
	}
	m.record(path, contract.ActionReplace, data)
	if err := os.WriteFile(path, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

func (m *memTx) ReadBackup(_ context.Context, run contract.RunID, path string) ([]byte, error) {
	b, ok := m.all[run][path]
	if !ok {
		return nil, fmt.Errorf("%w: no backup for %s", errUndeclared, path)
	}
	return b, nil
}

// newUnit gives every unit an empty process list unless the test sets one,
// so tests never read the machine's processes.
func newUnit(t *testing.T, o Options) *Unit {
	t.Helper()
	if o.Processes == nil {
		o.Processes = fakeProcs()
	}
	u, err := New(o)
	must(t, err)
	return u
}

func plan(t *testing.T, h *harness, u *Unit, topology contract.Topology) contract.Plan {
	t.Helper()
	p, err := h.plan(u, topology)
	must(t, err)
	return p
}

func run(t *testing.T, h *harness, u *Unit, p contract.Plan) {
	t.Helper()
	must(t, h.apply(u, p))
	r, err := u.Verify(t.Context(), p)
	must(t, err)
	if r.Outcome != contract.OutcomeVerified {
		t.Fatalf("verify: %+v", r)
	}
}

type revertStep struct {
	*Unit
	receipt contract.Receipt
}

func (s revertStep) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return s.Revert(ctx, tx, s.receipt)
}

// Describe declares the receipt's files, as a revert runner must.
func (s revertStep) Describe(ctx context.Context) (contract.Description, error) {
	return s.DescribeRevert(ctx, s.receipt)
}

func (s revertStep) Verify(ctx context.Context, _ contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeVerified}, ctx.Err()
}

// The engine has no revert runner yet, so Revert runs inside a transaction
// for backup lookup and atomic file operations.
func undo(t *testing.T, h *harness, u *Unit, r contract.Receipt) {
	t.Helper()
	must(t, h.apply(revertStep{Unit: u, receipt: r}, contract.Plan{Unit: u.ID()}))
}
