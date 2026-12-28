// Package ownfile is the common half of a part of one account that writes one file
// of its own and then lets a tool install what the file names. The undo is the one
// of the journal: it takes the file back and leaves what the tool installed.
package ownfile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	filePerm   = fs.FileMode(0o644)
	folderPerm = fs.FileMode(0o700)
)

// Errors of a Unit.
var (
	// ErrPlanChanged reports that the account no longer fits the plan.
	ErrPlanChanged = errors.New("the account changed since the preview")
	// ErrBlocked reports a plan that something stands in the way of.
	ErrBlocked = errors.New("something stands in the way")
	// ErrJournalUndo reports an undo that did not go through the journal.
	ErrJournalUndo = errors.New("the undo of this part comes from its journal")
)

// Want is what the part wants now.
type Want struct {
	Data []byte
	// Install names in the preview what Do installs, such as
	// "brew:install git jq". Empty means that nothing is missing.
	Install string
	Do      func(ctx context.Context, tx contract.Tx) error
	// Block are lines for the file Options.BlockPath. nil leaves that file alone.
	Block *contract.ManagedBlock
	// Blocked names what a person must settle first, and Stays what an undo
	// leaves.
	Blocked, Stays []string
	// Notes are for a person who reads the preview.
	Notes []string
	// Checks are for verify. The check of the file is not among them.
	Checks []contract.CheckResult
}

// Options describe one part.
type Options struct {
	Unit      contract.UnitID
	DependsOn []contract.UnitID
	// Env are the variables of the account that Do may give to a tool.
	Env []string
	// Path is the file. Its folder must exist, or an apply makes it when MakeFolder
	// is true. An undo leaves the folder.
	Path       string
	MakeFolder bool
	// BlockPath is a file of the person in which the part keeps some lines. It can
	// be empty.
	BlockPath string
	// Want reads the account and changes nothing. now is the file, or nil.
	Want func(ctx context.Context, in contract.Inputs, now []byte) (Want, error)
}

// Unit implements contract.Unit.
type Unit struct {
	o Options

	mu     sync.Mutex
	inputs map[contract.PlanID]contract.Inputs
}

var _ contract.Unit = (*Unit)(nil)

// New returns the part.
func New(o Options) *Unit {
	return &Unit{o: o, inputs: map[contract.PlanID]contract.Inputs{}}
}

// ID returns the unit ID.
func (u *Unit) ID() contract.UnitID { return u.o.Unit }

// Describe names the files.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	paths := []string{u.o.Path}
	// The engine refuses a link, and the part never writes to one.
	if info, err := os.Lstat(u.o.BlockPath); u.o.BlockPath != "" && (err != nil || info.Mode().IsRegular()) {
		paths = append(paths, u.o.BlockPath)
	}
	return contract.Description{
		Unit: u.ID(), Scope: contract.ScopeUser, DependsOn: append([]contract.UnitID{}, u.o.DependsOn...),
		Capabilities: []contract.Capability{}, OwnedPaths: paths, OwnedStateKeys: []contract.StateKey{},
		Irreversible: []string{}, DeclaredEnv: append([]string{}, u.o.Env...),
	}, nil
}

// prepared is a plan with what carries it out.
type prepared struct {
	plan contract.Plan
	want Want
	file contract.Change
	// block is the change of the file with the lines of the part, or empty.
	block contract.Change
}

// planBlock compares the file of the person with the lines that the part wants.
func (u *Unit) planBlock(b contract.ManagedBlock) (contract.Change, error) {
	ch := contract.Change{Target: u.o.BlockPath, Action: contract.ActionCreate, Risk: contract.RiskLow}
	now, err := os.ReadFile(u.o.BlockPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ch, fmt.Errorf("read %s: %w", u.o.BlockPath, err)
	}
	next, blockErr := block.Ensure(string(now), b)
	if blockErr != nil {
		return ch, fmt.Errorf("%s: %w", u.o.BlockPath, blockErr)
	}
	ch.After = digest([]byte(next))
	if err == nil {
		ch.Before, ch.Action = digest(now), contract.ActionReplace
		if ch.Before == ch.After {
			ch.Action = contract.ActionNone
		}
	}
	return ch, nil
}

// look reads the file. problem is why the kit leaves it alone.
func (u *Unit) look() (data []byte, exists bool, problem string, err error) {
	dir := filepath.Dir(u.o.Path)
	if info, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if u.o.MakeFolder {
			return nil, false, "", nil
		}
		return nil, false, "the folder " + dir + " does not exist. Make it with `mkdir -p -m 0700 " + dir + "`", nil
	} else if err != nil {
		return nil, false, "", fmt.Errorf("look at %s: %w", dir, err)
	} else if !info.IsDir() {
		return nil, false, dir + " is not a folder", nil
	}
	info, err := os.Lstat(u.o.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, "", nil
	}
	if err != nil {
		return nil, false, "", fmt.Errorf("look at %s: %w", u.o.Path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, true, u.o.Path + " is a link or no file, so wskit leaves it alone. Move it away first", nil
	}
	data, err = os.ReadFile(u.o.Path)
	if err != nil {
		return nil, true, "", fmt.Errorf("read %s: %w", u.o.Path, err)
	}
	return data, true, "", nil
}

func (u *Unit) prepare(ctx context.Context, in contract.Inputs) (prepared, error) {
	if err := ctx.Err(); err != nil {
		return prepared{}, fmt.Errorf("prepare: %w", err)
	}
	now, exists, problem, err := u.look()
	if err != nil {
		return prepared{}, err
	}
	want, err := u.o.Want(ctx, in, now)
	if err != nil {
		return prepared{}, err
	}
	p := prepared{want: want, file: contract.Change{Target: u.o.Path, Action: contract.ActionCreate, After: digest(want.Data), Risk: contract.RiskLow}}
	blocked := append([]string{}, want.Blocked...)
	if problem != "" {
		blocked = append(blocked, problem)
	}
	if exists && problem == "" {
		p.file.Before, p.file.Action = digest(now), contract.ActionReplace
		if bytes.Equal(now, want.Data) {
			p.file.Action = contract.ActionNone
		}
	}
	changes := []contract.Change{p.file}
	if want.Block != nil {
		if p.block, err = u.planBlock(*want.Block); err != nil {
			return prepared{}, err
		}
		changes = append(changes, p.block)
	}
	if want.Install != "" {
		changes = append(changes, contract.Change{Target: want.Install, Action: contract.ActionSet, Risk: contract.RiskMedium})
	}
	p.plan = contract.Plan{
		Unit: u.ID(), Changes: changes, NonDefaults: []contract.ConfigKey{}, BlockedBy: blocked, CannotUndo: append([]string{}, want.Stays...),
	}
	text, err := json.Marshal(p.plan)
	if err != nil {
		return prepared{}, fmt.Errorf("make the plan: %w", err)
	}
	p.plan.Digest = digest(text)
	p.plan.ID = contract.PlanID(u.ID().String() + "-" + string(p.plan.Digest)[:16])
	return p, nil
}

func digest(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// Plan returns the changes for in.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p, err := u.prepare(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.inputs[p.plan.ID] = in
	return p.plan, nil
}

// StartsPrograms reports whether an apply of p lets a tool install something. Every
// change that is not a file is such a start.
func (*Unit) StartsPrograms(p contract.Plan) bool {
	return slices.ContainsFunc(p.Changes, func(ch contract.Change) bool {
		return ch.Action != contract.ActionNone && !filepath.IsAbs(ch.Target)
	})
}

func (u *Unit) inputsOf(p contract.Plan) (contract.Inputs, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	in, ok := u.inputs[p.ID]
	if !ok || p.Unit != u.ID() {
		return contract.Inputs{}, fmt.Errorf("%w: plan %s has no inputs", ErrPlanChanged, p.ID)
	}
	return in, nil
}

// Apply writes the file first, so that the undo knows it, and then installs.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	fail := func(err error) error { return fmt.Errorf("apply %s: %w", u.ID(), err) }
	in, err := u.inputsOf(p)
	if err != nil {
		return fail(err)
	}
	now, err := u.prepare(ctx, in)
	switch {
	case err != nil:
		return fail(err)
	case now.plan.ID != p.ID:
		return fail(ErrPlanChanged)
	case len(now.plan.BlockedBy) > 0:
		return fail(fmt.Errorf("%w: %s", ErrBlocked, strings.Join(now.plan.BlockedBy, "; ")))
	}
	if now.file.Action != contract.ActionNone {
		if u.o.MakeFolder {
			if err := os.MkdirAll(filepath.Dir(u.o.Path), folderPerm); err != nil {
				return fail(fmt.Errorf("make the folder of %s: %w", u.o.Path, err))
			}
		}
		owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
		if err := tx.WriteFile(ctx, u.o.Path, now.want.Data, filePerm, owner); err != nil {
			return fail(fmt.Errorf("write %s: %w", u.o.Path, err))
		}
	}
	if now.want.Block != nil && now.block.Action != contract.ActionNone {
		if err := tx.EnsureBlock(ctx, u.o.BlockPath, *now.want.Block); err != nil {
			return fail(fmt.Errorf("add the lines to %s: %w", u.o.BlockPath, err))
		}
	}
	if now.want.Install == "" {
		return nil
	}
	if err := now.want.Do(ctx, tx); err != nil {
		return fail(err)
	}
	return nil
}

// Verify checks the file and what the part checks itself.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	in, err := u.inputsOf(p)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	now, err := u.prepare(ctx, in)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	return now.result(), nil
}

func (p prepared) result() contract.Result {
	file := contract.CheckResult{Name: "file", OK: p.file.Action == contract.ActionNone, Detail: p.file.Target + " is as wskit writes it"}
	if !file.OK {
		file.Detail = p.file.Target + " is missing or is not as wskit writes it"
	}
	res := contract.Result{Unit: p.plan.Unit, Outcome: contract.OutcomeVerified, Checks: append([]contract.CheckResult{file}, p.want.Checks...)}
	for _, reason := range p.plan.BlockedBy {
		alreadyFailed := slices.ContainsFunc(res.Checks, func(c contract.CheckResult) bool {
			return !c.OK && c.Detail == reason
		})
		if !alreadyFailed {
			res.Checks = append(res.Checks, contract.CheckResult{Name: "blocked", OK: false, Detail: reason})
		}
	}
	for _, c := range res.Checks {
		if !c.OK {
			res.Outcome = contract.OutcomeFailed
		}
	}
	return res
}

// Revert is not used: the journal takes the file back.
func (u *Unit) Revert(context.Context, contract.Tx, contract.Receipt) error {
	return fmt.Errorf("undo %s: %w", u.ID(), ErrJournalUndo)
}

// Status says whether everything is in place. It names no difference, because
// without the journal nobody knows who made one.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	return u.StatusWithReceipt(ctx, nil)
}

// StatusWithReceipt is Status, and it names a file that somebody changed after the
// last apply. A program that is missing again is no such difference: the next apply
// installs it.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	now, err := u.prepare(ctx, contract.Inputs{})
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st := contract.Status{Unit: u.ID(), Applied: now.result().Outcome == contract.OutcomeVerified, Drift: []string{}}
	if last == nil {
		return st, nil
	}
	for _, ch := range last.Changes {
		if ch.Target == u.o.Path && ch.After != "" && ch.After != now.file.Before {
			st.Drift = append(st.Drift, u.o.Path+" was changed or removed after wskit wrote it")
		}
		if ch.Target == u.o.BlockPath && ch.After != "" && now.block.Action != contract.ActionNone {
			st.Drift = append(st.Drift, "the lines of wskit in "+u.o.BlockPath+" were changed or removed")
		}
	}
	return st, nil
}

// Notes are lines for a person about a plan of this process.
func (u *Unit) Notes(ctx context.Context, p contract.Plan) ([]string, error) {
	in, err := u.inputsOf(p)
	if err != nil {
		return nil, fmt.Errorf("notes of %s: %w", u.ID(), err)
	}
	now, err := u.prepare(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("notes of %s: %w", u.ID(), err)
	}
	return now.want.Notes, nil
}
