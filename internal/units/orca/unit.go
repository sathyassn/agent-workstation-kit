package orca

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

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const recordSchema = 1

// record says which app the kit installed. Revert removes only that app.
type record struct {
	SchemaVersion int    `json:"schema_version"`
	Path          string `json:"path"`
	Version       string `json:"version"`
	SHA256        string `json:"sha256"`
	// MadeFolder is whether the kit created the account's Applications
	// folder, which revert then removes when it is empty.
	MadeFolder bool `json:"made_folder"`
}

// state is what the plan found and wants.
type state struct {
	// app is the Orca the start entry opens: the installed one, or the one
	// this plan installs. It is empty when there is none and none is named.
	app     string
	install bool
	files   []fileEdit
}

type fileEdit struct {
	change contract.Change
	data   []byte
}

// ID is the generated unit ID.
func (*Unit) ID() contract.UnitID { return contract.UnitOrca }

// Describe declares the files the unit writes. The app itself is a folder:
// the record names it, and revert removes it by that record.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	return contract.Description{
		Unit: u.ID(), Scope: contract.ScopeUser,
		DependsOn:  []contract.UnitID{contract.UnitAgentPlacement},
		OwnedPaths: []string{u.recordPath(), u.startEntry()},
	}, contextError(ctx)
}

// Plan compares the account with the request. An Orca that is already there
// stays, also in another version.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p := contract.Plan{Unit: u.ID()}
	if in.Platform.OS != "" && in.Platform.OS != darwinOS {
		return p, fmt.Errorf("%w: plan platform differs from the target platform", ErrConfig)
	}
	if in.Topology != "" && in.Topology != u.topology {
		return p, fmt.Errorf("%w: plan topology differs from the unit's topology", ErrConfig)
	}
	if u.version != "" {
		p.NonDefaults = append(p.NonDefaults, ConfigVersion, ConfigSHA256)
	}
	if u.startExplicit {
		p.NonDefaults = append(p.NonDefaults, ConfigStartAtLogin)
	}
	s, err := u.state(ctx)
	if err != nil {
		return p, err
	}
	if s.app == "" {
		p.BlockedBy = append(p.BlockedBy, "Orca is not installed, and the profile names no version: set "+
			string(ConfigVersion)+" and "+string(ConfigSHA256))
	}
	p.Changes = u.changes(s)
	return p, nil
}

func (u *Unit) changes(s state) []contract.Change {
	app := contract.Change{Target: u.userApp(), Action: contract.ActionNone, Risk: contract.RiskLow}
	if s.install {
		app.Action, app.After = contract.ActionCreate, contract.Digest(u.sha256)
	}
	changes := []contract.Change{app}
	for _, e := range s.files {
		changes = append(changes, e.change)
	}
	return changes
}

func (u *Unit) state(ctx context.Context) (state, error) {
	app, _, err := u.installed(ctx)
	if err != nil {
		return state{}, err
	}
	s := state{app: app}
	rec, err := readFile(ctx, u.recordPath())
	if err != nil {
		return s, err
	}
	want := rec
	switch {
	case app == "" && u.version != "":
		s.app, s.install = u.userApp(), true
		_, statErr := os.Lstat(u.userFolder())
		earlier, err := u.readRecord(ctx)
		if err != nil {
			return s, err
		}
		// The kit may have made the folder in an earlier run.
		want = u.renderRecord(errors.Is(statErr, fs.ErrNotExist) || earlier != nil && earlier.MadeFolder)
	case app == u.userApp() && rec == nil && u.ticketFits(ctx, app):
		// An earlier run moved this checked app here and stopped before it
		// was finished.
		want = u.renderRecord(false)
	}
	s.files = append(s.files, newEdit(u.recordPath(), rec, want))

	entry, err := u.planStartEntry(ctx, s.app)
	if err != nil {
		return s, err
	}
	s.files = append(s.files, entry)
	return s, nil
}

func (u *Unit) planStartEntry(ctx context.Context, app string) (fileEdit, error) {
	cur, err := readFile(ctx, u.startEntry())
	if err != nil {
		return fileEdit{}, err
	}
	if cur != nil && !bytes.Contains(cur, []byte(startComment)) {
		return fileEdit{}, fmt.Errorf("%w: %s exists and was not written by the kit", ErrConfig, u.startEntry())
	}
	if !u.start || app == "" {
		return newEdit(u.startEntry(), cur, nil), nil
	}
	if cur == nil {
		others, err := u.otherStartEntries(ctx)
		if err != nil {
			return fileEdit{}, err
		}
		if len(others) > 0 {
			// Orca already starts at sign-in; two entries would start it
			// twice. The check names the other entry.
			return newEdit(u.startEntry(), nil, nil), nil
		}
	}
	want, err := darwin.RenderAppStartEntry(startComment, startLabel, app, BundleID)
	if err != nil {
		return fileEdit{}, fmt.Errorf("%w: %w", ErrConfig, err)
	}
	return newEdit(u.startEntry(), cur, want), nil
}

// installed finds Orca in the account's own applications folder, then in
// the shared one. It reads the app's Info.plist and nothing else.
func (u *Unit) installed(ctx context.Context) (path, version string, err error) {
	for _, app := range []string{u.userApp(), filepath.Join(u.systemFolder, appName)} {
		info, err := os.Lstat(app)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("look for Orca: %w", err)
		}
		if !info.IsDir() {
			return "", "", fmt.Errorf("%w: %s exists and is not an app", ErrConfig, app)
		}
		version, err := u.tools.AppVersion(ctx, app)
		if err != nil {
			return "", "", fmt.Errorf("read the version of %s: %w", app, err)
		}
		return app, version, nil
	}
	return "", "", contextError(ctx)
}

func (u *Unit) renderRecord(madeFolder bool) []byte {
	// The struct holds only strings, a number and a boolean, so it always encodes.
	data, _ := json.MarshalIndent(record{
		SchemaVersion: recordSchema, Path: u.userApp(), Version: u.version, SHA256: u.sha256, MadeFolder: madeFolder,
	}, "", "  ")
	return append(data, '\n')
}

func (u *Unit) readRecord(ctx context.Context) (*record, error) {
	data, err := readFile(ctx, u.recordPath())
	if err != nil || data == nil {
		return nil, err
	}
	var r record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("%w: %s cannot be read: %w", ErrDrift, u.recordPath(), err)
	}
	if r.SchemaVersion != recordSchema || r.Path != u.userApp() {
		return nil, fmt.Errorf("%w: %s names another app or format", ErrDrift, u.recordPath())
	}
	return &r, nil
}

func newEdit(path string, before, after []byte) fileEdit {
	ch := contract.Change{Target: path, Before: digest(before), After: digest(after), Risk: contract.RiskLow}
	switch {
	case ch.Before == ch.After:
		ch.Action = contract.ActionNone
	case before == nil:
		ch.Action = contract.ActionCreate
	case after == nil:
		ch.Action = contract.ActionRemove
	default:
		ch.Action = contract.ActionReplace
	}
	return fileEdit{change: ch, data: after}
}

func digest(data []byte) contract.Digest {
	if data == nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// Apply writes the record and the start entry, then moves the app that
// Prepare checked into place. The move is one rename and comes last, so a
// refused file change leaves no app behind.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if p.Unit != u.ID() || len(p.BlockedBy) > 0 {
		return fmt.Errorf("%w: %w: the plan is blocked or belongs to a different unit", contract.ErrApplyPreflight, ErrConfig)
	}
	s, err := u.state(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	changes := u.changes(s)
	if len(changes) != len(p.Changes) {
		return fmt.Errorf("%w: %w: request differs from its preview", contract.ErrApplyPreflight, ErrDrift)
	}
	for i, ch := range changes {
		if ch != p.Changes[i] {
			return fmt.Errorf("%w: %w: preview no longer matches %q", contract.ErrApplyPreflight, ErrDrift, ch.Target)
		}
	}
	if s.install && !u.ticketFits(ctx, u.stagedApp()) {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, ErrNotPrepared)
	}
	if err := applyFiles(ctx, tx, s.files); err != nil {
		return err
	}
	if !s.install {
		return nil
	}
	return u.place(ctx)
}

func applyFiles(ctx context.Context, tx contract.Tx, edits []fileEdit) error {
	files, ok := tx.(contract.FileTx)
	if !ok {
		return ErrTx
	}
	for _, e := range edits {
		if e.change.Action == contract.ActionNone {
			continue
		}
		if err := files.ReplaceFile(ctx, e.change.Target, e.change.Before, e.data); err != nil {
			return fmt.Errorf("change %q: %w", e.change.Target, err)
		}
	}
	return nil
}

func (u *Unit) place(ctx context.Context) error {
	if !u.ticketFits(ctx, u.stagedApp()) {
		return fmt.Errorf("%w: staged Orca failed re-verification before moving into place", ErrNotPrepared)
	}
	if err := os.Mkdir(u.userFolder(), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create the applications folder: %w", err)
	}
	info, err := os.Lstat(u.userFolder())
	if err != nil {
		return fmt.Errorf("check the applications folder: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a folder", ErrConfig, u.userFolder())
	}
	return rename(u.stagedApp(), u.userApp())
}

// rename never replaces what is at to, also not an empty folder that appeared
// a moment ago.
func rename(from, to string) error {
	err := platform.RenameNoReplace(platform.CurrentDir, from, platform.CurrentDir, to)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EXDEV):
		return fmt.Errorf("%w: the kit's state folder and the applications folder are on different disks, so the app cannot be moved in one step", ErrConfig)
	case errors.Is(err, unix.EEXIST):
		return fmt.Errorf("%w: %s appeared while the kit was working, and it stays as it is", ErrDrift, to)
	}
	return fmt.Errorf("move the app: %w", err)
}

// Verify compares the plan's results with the account. It checks only what
// the plan changed; Check reports everything else, such as the terminals.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	r := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeFailed}
	if p.Unit != u.ID() {
		return r, fmt.Errorf("%w: plan belongs to a different unit", ErrConfig)
	}
	r.Outcome = contract.OutcomeVerified
	for _, ch := range p.Changes {
		check := contract.CheckResult{Name: "orca-file", Detail: ch.Target}
		switch ch.Target {
		case u.userApp():
			info, err := os.Lstat(ch.Target)
			check.Name, check.OK = CheckApp, ch.Action == contract.ActionNone || err == nil && info.IsDir()
		case u.recordPath(), u.startEntry():
			data, err := readFile(ctx, ch.Target)
			if err != nil {
				r.Outcome = contract.OutcomeFailed
				return r, err
			}
			check.OK = digest(data) == ch.After
		default:
			r.Outcome = contract.OutcomeFailed
			return r, fmt.Errorf("%w: plan has an unknown file %q", ErrConfig, ch.Target)
		}
		r.Checks = append(r.Checks, check)
		if !check.OK {
			r.Outcome = contract.OutcomeStale
		}
	}
	return r, contextError(ctx)
}

// Status reports whether the request is in place.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	st := contract.Status{Unit: u.ID(), Applied: true, Drift: []string{}}
	s, err := u.state(ctx)
	if err != nil {
		return st, err
	}
	for _, ch := range u.changes(s) {
		if ch.Action != contract.ActionNone {
			st.Applied = false
			st.Drift = append(st.Drift, ch.Target)
		}
	}
	if s.app == "" {
		st.Applied = false
	}
	return st, nil
}

// StatusWithReceipt reports to the engine only what somebody edited since the
// last verified run, so that no apply and no revert takes an edit away. A
// changed request is not drift, and a missing file or app is what apply repairs.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return st, err
	}
	st.Drift = []string{}
	if last == nil {
		return st, nil
	}
	for _, ch := range last.Changes {
		if !u.known(ch.Target) || ch.After == "" {
			continue
		}
		live, err := readFile(ctx, ch.Target)
		if err != nil {
			return st, err
		}
		if live != nil && digest(live) != ch.After {
			st.Drift = append(st.Drift, ch.Target+" was edited")
		}
	}
	return st, nil
}

func (u *Unit) known(path string) bool { return path == u.recordPath() || path == u.startEntry() }

func contextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("orca: %w", err)
	}
	return nil
}

// readFile returns nil bytes for an absent file and refuses a link.
func readFile(ctx context.Context, path string) ([]byte, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	data, _, err := platform.ReadPlainFile(path)
	switch {
	case errors.Is(err, platform.ErrNotPlainFile):
		return nil, fmt.Errorf("%w: %w", ErrConfig, err)
	case errors.Is(err, platform.ErrFileChanged):
		return nil, fmt.Errorf("%w: %w", ErrDrift, err)
	case err != nil:
		return nil, fmt.Errorf("orca: %w", err)
	}
	return data, nil
}
