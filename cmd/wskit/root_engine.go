package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/machineid"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

const (
	rootHostLockFile = "privileged-setup.lock"

	privateFolder fs.FileMode = 0o700
	publicFolder  fs.FileMode = 0o755
)

// rootLayout holds the folders that the kit owns as administrator (ADR 0005
// section 11). All administrator parts share them and one journal.
type rootLayout struct {
	top     string // holds only the folders below
	state   string // journal, receipts and saved plans
	run     string // host lock
	backups string // baseline record
	public  string // what every account may read
	timer   string // safety timer
}

func (l rootLayout) baselineRecord() string {
	return filepath.Join(l.backups, engine.BaselineRecordFile)
}

func (l rootLayout) baselineReceipt() string {
	return filepath.Join(l.public, engine.BaselineReceiptFile)
}

// prepare creates the folders that are missing and gives each its mode.
func (l rootLayout) prepare() error { return l.each(prepareFolder) }

// folderStep is prepareFolder, or checkFolder for a command that only reads.
type folderStep func(path string, mode fs.FileMode) error

func (l rootLayout) each(step folderStep) error {
	for _, f := range []struct {
		path string
		mode fs.FileMode
	}{
		{l.top, publicFolder},
		{l.state, privateFolder},
		{l.run, privateFolder},
		{l.backups, privateFolder},
		{l.public, publicFolder},
		{l.timer, privateFolder},
	} {
		if err := step(f.path, f.mode); err != nil {
			return err
		}
	}
	return nil
}

// checkFolder refuses what prepareFolder refuses, and changes nothing. A folder can
// be missing: a restart empties /run, and a setup can have stopped halfway.
func checkFolder(path string, _ fs.FileMode) error {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := platform.CheckPrivateDir(path); err != nil {
		return fmt.Errorf("check the kit folder: %w", err)
	}
	return nil
}

// prepareFolder refuses a link, a folder of another account and a folder that
// others can write to.
func prepareFolder(path string, mode fs.FileMode) error {
	if err := os.Mkdir(path, mode); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create the kit folder: %w", err)
	}
	if err := platform.CheckPrivateDir(path); err != nil {
		return fmt.Errorf("check the kit folder: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("check the kit folder: %w", err)
	}
	if info.Mode().Perm() != mode {
		if err := os.Chmod(path, mode); err != nil {
			return fmt.Errorf("set the mode of the kit folder: %w", err)
		}
	}
	return nil
}

// stateOwner is a part that changes settings through a provider. The engine
// must know the provider to put the settings back.
type stateOwner interface {
	Provider() contract.StateProvider
}

// rootEngineOptions returns the engine options for any administrator part.
func rootEngineOptions(l rootLayout, u engine.RootUnit, cont engine.Containment, inspector engine.ProcessInspector) engine.Options {
	opts := engine.Options{
		JournalDir:      l.state,
		HostLock:        filepath.Join(l.run, rootHostLockFile),
		PublicExportDir: l.public,
		BaselineRecord:  l.baselineRecord(),
		Scope:           contract.ScopeRoot,
		Containment:     cont,
		Inspector:       inspector,
	}
	for _, p := range stateProviders(u) {
		if opts.Providers == nil {
			opts.Providers = map[contract.StateProviderName]contract.StateProvider{}
		}
		opts.Providers[p.Name()] = p
	}
	// After the engine has put files back, a running service must read them again.
	if part, ok := u.(*managed.Unit); ok {
		opts.Validators = []engine.RestoreValidator{engine.NewValidator(u.ID().String(), part.Settle)}
	}
	return opts
}

// stateProviders returns none for a part that changes only files.
func stateProviders(u engine.RootUnit) []contract.StateProvider {
	switch owner := u.(type) {
	case *managed.Unit:
		return owner.Providers()
	case *indexing.Unit: // its method returns the concrete type
		return []contract.StateProvider{owner.Provider()}
	case stateOwner:
		if p := owner.Provider(); p != nil {
			return []contract.StateProvider{p}
		}
	}
	return nil
}

// administratorLayout returns the folders of this machine for an administrator. It
// creates none of them.
func administratorLayout() (rootLayout, error) {
	l, ok := hostRootLayout()
	if !ok {
		return l, fmt.Errorf("%w: root engine is not supported on this platform", engine.ErrRootApprovalRequired)
	}
	if os.Geteuid() != 0 {
		return l, engine.ErrRootApprovalRequired
	}
	return l, nil
}

// openRootEngine opens the engine for one administrator part, or for none when u is
// nil. set changes its options and can be nil.
func openRootEngine(_ context.Context, u engine.RootUnit, set func(*engine.Options)) (*engine.Engine, error) {
	return openHostEngine(u, prepareFolder, set)
}

// openRootEngineToRead is openRootEngine for a command that changes nothing.
func openRootEngineToRead(_ context.Context, u engine.RootUnit) (*engine.Engine, error) {
	return openHostEngine(u, checkFolder, nil)
}

func openHostEngine(u engine.RootUnit, step folderStep, set func(*engine.Options)) (*engine.Engine, error) {
	l, err := administratorLayout()
	if err != nil {
		return nil, err
	}
	return openLayout(l, u, step, set)
}

func openLayout(l rootLayout, u engine.RootUnit, step folderStep, set func(*engine.Options)) (*engine.Engine, error) {
	if err := l.each(step); err != nil {
		return nil, err
	}
	cont, inspector, err := rootAdapters(l, step)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(l.run); errors.Is(err, fs.ErrNotExist) {
		// Only a command that reads comes here. It takes no lock, but the engine wants
		// a folder that exists.
		l.run = l.state
	}
	o := rootEngineOptions(l, u, cont, inspector)
	if set != nil {
		set(&o)
	}
	eng, err := engine.New(o)
	if err != nil {
		return nil, fmt.Errorf("open the root engine: %w", err)
	}
	return eng, nil
}

// fresh reports that no administrator part has run here yet: the folder of the
// journal is missing. It creates nothing.
func (l rootLayout) fresh() (bool, error) {
	_, err := os.Lstat(l.state)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("look for the kit folder: %w", err)
	}
	return false, nil
}

func freshRoot() (bool, error) {
	l, err := administratorLayout()
	if err != nil {
		return false, err
	}
	return l.fresh()
}

// rootParts lists the administrator parts that wskit offers, with the safety timer
// around each change that can shut a person out.
func rootParts() cli.RootParts {
	reads := cli.RootParts{OpenToRead: openRootEngineToRead, Fresh: freshRoot}
	return cli.TimerHost{
		Options: timerOptions, OptionsToRead: timerOptionsToRead,
		Open: openRootEngine, OpenToRead: reads.OpenToRead, Fresh: reads.Fresh,
		Parts: func(g guard.Guard) map[contract.UnitID]cli.RootPart {
			parts := cli.MachineParts(g)
			parts[contract.UnitBaseline] = cli.NewBaselinePart(reads.BaselineOptions(baselineOptions))
			return parts
		},
	}.Connect()
}

// machineState reads the same state that the baseline records, as it is now.
func machineState(ctx context.Context) (contract.StateView, error) {
	o, err := baselineOptions()
	if err != nil {
		return contract.StateView{}, err
	}
	view, err := o.Collector.Collect(ctx, contract.Inputs{})
	if err != nil {
		return contract.StateView{}, fmt.Errorf("look at this machine: %w", err)
	}
	return view, nil
}

func thisMachine(ctx context.Context) (contract.Digest, error) {
	return machineid.Read(ctx, runtime.GOOS, platform.HostReader{}) //nolint:wrapcheck // it names the machine already
}

func baselineOptions() (baseline.Options, error) {
	l, ok := hostRootLayout()
	if !ok {
		return baseline.Options{}, fmt.Errorf("the baseline is not supported on %s", runtime.GOOS)
	}
	collector, err := baseline.NewHostCollector(runtime.GOOS, platform.HostReader{})
	if err != nil {
		return baseline.Options{}, fmt.Errorf("set up the baseline: %w", err)
	}
	return baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      l.baselineRecord(),
		PublicReceiptPath: l.baselineReceipt(),
		Collector:         collector,
	}, nil
}
