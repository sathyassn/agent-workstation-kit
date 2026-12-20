package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/ui"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

const (
	stagedExecutable = "/opt/agent-workstation-kit/bin/wskit"

	cfgKeyTargetAccount       = contract.ConfigKey("accounts.agent")
	cfgKeyTargetUID           = contract.ConfigKey("accounts.target_uid")
	cfgKeyTargetGID           = contract.ConfigKey("accounts.target_gid")
	cfgKeyTargetHome          = contract.ConfigKey("accounts.target_home")
	cfgKeyTargetXDGConfigHome = contract.ConfigKey("accounts.target_xdg_config_home")
)

// errNotStagedRoot is the sentinel for every root refusal; the exit code and
// the error class key on it. Each refusal wraps one of the causes below.
var errNotStagedRoot = errors.New("root must run from the staged binary at " + stagedExecutable)

// The three causes of a root refusal, so a person sees which one applied.
var (
	errExecutableUnknown   = errors.New("cannot find the running executable")
	errExecutableElsewhere = errors.New("running from another path")
	errStagedCheckRefused  = errors.New("staged binary check refused")
)

func checkStagedExecutable() error {
	return checkRootExecutable(os.Geteuid(), os.Executable, engine.CheckStagedBinary)
}

func checkRootExecutable(uid int, executable func() (string, error), trusted func(string) error) error {
	if uid != 0 {
		return nil
	}
	path, err := executable()
	if err != nil {
		return fmt.Errorf("%w: %w: %w", errNotStagedRoot, errExecutableUnknown, err)
	}
	if path != stagedExecutable {
		return fmt.Errorf("%w: %w: %q", errNotStagedRoot, errExecutableElsewhere, path)
	}
	if err := trusted(path); err != nil {
		return fmt.Errorf("%w: %w: %w", errNotStagedRoot, errStagedCheckRefused, err)
	}
	return nil
}

// TargetAccount identifies the resolved non-root account whose user systemd
// bus, cgroup tree and per-user container configs resource-limits manages.
type TargetAccount struct {
	Name          string
	UID           int
	GID           int
	HasGID        bool
	Home          string
	XDGConfigHome string
}

type cliEventSink struct {
	mu       sync.Mutex
	renderer ui.Renderer
}

func newCLIEventSink(r ui.Renderer) *cliEventSink {
	return &cliEventSink{renderer: r}
}

func (s *cliEventSink) Deliver(ev contract.Event) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.renderer.WriteEvent(ev)
}

// RootSelection identifies the setup stage or unit requested by the user.
type RootSelection struct {
	Stage       contract.Stage
	Units       []contract.UnitID
	All         bool
	Config      string
	Verb        contract.Verb
	ApprovePlan string
	Sink        contract.Sink
}

// RootStep is a resolved root unit and its staged preview (and receipt for revert).
type RootStep struct {
	Engine  *engine.Engine
	Unit    engine.RootUnit
	Plan    contract.Plan
	Receipt *contract.Receipt
}

// RootRuntime holds optional overrides used by tests to run the real default
// root resolver against an isolated temporary root, journal and process table.
type RootRuntime struct {
	OS                   string
	FSRoot               string
	JournalDir           string
	HostLock             string
	TargetUID            *int
	UserHome             string
	XDGConfigHome        string
	UserUnitDir          string
	DockerConfigPath     string
	PodmanConfDir        string
	ProcRoot             string
	CgroupRoot           string
	RunUserRoot          string
	DockerDesktopAppPath string
	OrbStackAppPath      string
	SimulateRoot         bool
	Containment          engine.Containment
	Inspector            engine.ProcessInspector
	LookupEnv            func(string) (string, bool)
	LookupUser           func(name string) (uid, gid int, home string, err error)
	LookupUID            func(uid int) (name string, gid int, home string, err error)
	OnChown              func(path string, owner contract.Owner)
	Fault                engine.FaultFunc
}

func (o Options) rootEffectivePrivileged() bool {
	if os.Geteuid() == 0 {
		return true
	}
	return o.RootRuntime != nil && o.RootRuntime.SimulateRoot && o.RootRuntime.FSRoot != ""
}

func (o Options) lookupUserByName(name string) (uid, gid int, home string, err error) {
	if o.RootRuntime != nil && o.RootRuntime.LookupUser != nil {
		return o.RootRuntime.LookupUser(name)
	}
	acct, err := user.Lookup(name)
	if err != nil {
		return 0, 0, "", fmt.Errorf("lookup user %q: %w", name, err)
	}
	uid, uerr := strconv.Atoi(acct.Uid)
	gid, gerr := strconv.Atoi(acct.Gid)
	if uerr != nil || gerr != nil || uid < 0 || gid < 0 {
		return 0, 0, "", fmt.Errorf("invalid uid/gid for user %q", name)
	}
	return uid, gid, acct.HomeDir, nil
}

func (o Options) lookupUserByUID(uid int) (name string, gid int, home string, err error) {
	if o.RootRuntime != nil && o.RootRuntime.LookupUID != nil {
		return o.RootRuntime.LookupUID(uid)
	}
	acct, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "", 0, "", fmt.Errorf("lookup uid %d: %w", uid, err)
	}
	gid, gerr := strconv.Atoi(acct.Gid)
	if gerr != nil || gid < 0 {
		return "", 0, "", fmt.Errorf("invalid gid for uid %d", uid)
	}
	return acct.Username, gid, acct.HomeDir, nil
}

func (o Options) invokingUID() int {
	if o.RootRuntime != nil && o.RootRuntime.TargetUID != nil {
		return *o.RootRuntime.TargetUID
	}
	if raw := strings.TrimSpace(o.Getenv("SUDO_UID")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			return parsed
		}
	}
	return os.Getuid()
}

func (o Options) resolveTargetXDGConfigHome(targetUID int) string {
	if o.RootRuntime != nil && strings.TrimSpace(o.RootRuntime.XDGConfigHome) != "" {
		return strings.TrimSpace(o.RootRuntime.XDGConfigHome)
	}
	// Honour XDG_CONFIG_HOME (when absolute, per the XDG Base Directory spec)
	// only when targeting the invoking user's own account; never leak an
	// administrator's XDG_CONFIG_HOME into a separate accounts.agent target.
	if targetUID == o.invokingUID() {
		if xdg := strings.TrimSpace(o.Getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			return filepath.Clean(xdg)
		}
	}
	return ""
}

func (o Options) resolveTargetAccount(accountName string) (TargetAccount, error) {
	if accountName != "" {
		if issues := schema.ValidateFieldValue(schema.KeyAccountsAgent, accountName); len(issues) > 0 {
			return TargetAccount{}, NewRefusal(ruleResourceLimits, fmt.Errorf("%s: %s", issues[0].Path, issues[0].Message))
		}
		uid, gid, home, err := o.lookupUserByName(accountName)
		if err != nil {
			return TargetAccount{}, NewRefusal(ruleResourceLimits, fmt.Errorf("resolve target account %q: %w", accountName, err))
		}
		if uid <= 0 {
			return TargetAccount{}, NewRefusal(ruleResourceLimits, fmt.Errorf("target account %q resolves to UID %d (root); specify a non-root accounts.agent", accountName, uid))
		}
		if o.RootRuntime != nil && o.RootRuntime.UserHome != "" {
			home = o.RootRuntime.UserHome
		}
		return TargetAccount{
			Name:          accountName,
			UID:           uid,
			GID:           gid,
			HasGID:        true,
			Home:          home,
			XDGConfigHome: o.resolveTargetXDGConfigHome(uid),
		}, nil
	}

	uid := os.Getuid()
	if o.RootRuntime != nil && o.RootRuntime.TargetUID != nil {
		uid = *o.RootRuntime.TargetUID
	} else if raw := o.Getenv("SUDO_UID"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			uid = parsed
		}
	}
	if uid <= 0 {
		return TargetAccount{}, NewRefusal(ruleResourceLimits, fmt.Errorf("cannot target root (UID %d); set accounts.agent to a non-root account", uid))
	}

	acct := TargetAccount{UID: uid, XDGConfigHome: o.resolveTargetXDGConfigHome(uid)}
	if name, gid, home, err := o.lookupUserByUID(uid); err == nil {
		acct.Name = name
		acct.GID = gid
		acct.HasGID = true
		acct.Home = home
	}
	if o.RootRuntime != nil && o.RootRuntime.UserHome != "" {
		acct.Home = o.RootRuntime.UserHome
	}
	return acct, nil
}

func bindTargetAccountToConfig(cfg map[contract.ConfigKey]string, acct TargetAccount) {
	if cfg == nil {
		return
	}
	if acct.Name != "" {
		cfg[cfgKeyTargetAccount] = acct.Name
	}
	cfg[cfgKeyTargetUID] = strconv.Itoa(acct.UID)
	if acct.HasGID {
		cfg[cfgKeyTargetGID] = strconv.Itoa(acct.GID)
	}
	if acct.Home != "" {
		cfg[cfgKeyTargetHome] = acct.Home
	}
	if acct.XDGConfigHome != "" {
		cfg[cfgKeyTargetXDGConfigHome] = acct.XDGConfigHome
	}
}

func targetAccountFromInputs(in contract.Inputs) (TargetAccount, bool) {
	rawUID, ok := in.Config[cfgKeyTargetUID]
	if !ok {
		return TargetAccount{}, false
	}
	uid, err := strconv.Atoi(strings.TrimSpace(rawUID))
	if err != nil || uid <= 0 {
		return TargetAccount{}, false
	}
	acct := TargetAccount{
		Name:          strings.TrimSpace(in.Config[cfgKeyTargetAccount]),
		UID:           uid,
		Home:          strings.TrimSpace(in.Config[cfgKeyTargetHome]),
		XDGConfigHome: strings.TrimSpace(in.Config[cfgKeyTargetXDGConfigHome]),
	}
	if rawGID, hasGID := in.Config[cfgKeyTargetGID]; hasGID {
		if gid, gerr := strconv.Atoi(strings.TrimSpace(rawGID)); gerr == nil && gid >= 0 {
			acct.GID = gid
			acct.HasGID = true
		}
	}
	return acct, true
}

func (o Options) newResourceLimitsUnit(osName string, previewOnly bool) *resourcelimits.Unit {
	acct, err := o.resolveTargetAccount("")
	if err != nil {
		acct = TargetAccount{UID: os.Getuid()}
	}
	return o.newResourceLimitsUnitForAccount(osName, previewOnly, acct, nil)
}

func (o Options) newResourceLimitsUnitForAccount(osName string, previewOnly bool, acct TargetAccount, eng *engine.Engine) *resourcelimits.Unit {
	if osName == "" {
		osName = runtime.GOOS
		if o.RootRuntime != nil && o.RootRuntime.OS != "" {
			osName = o.RootRuntime.OS
		}
	}
	uOpts := resourcelimits.Options{
		OS:            osName,
		Scope:         contract.ScopeRoot,
		UID:           acct.UID,
		Account:       acct.Name,
		UserHome:      acct.Home,
		XDGConfigHome: acct.XDGConfigHome,
		Runner:        o.ResourceLimitsRunner,
		PreviewOnly:   previewOnly,
	}
	if acct.HasGID {
		uOpts.Owner = &contract.Owner{UID: acct.UID, GID: acct.GID}
	}
	if eng != nil {
		uOpts.ManagedChangeForPath = func(path string) (contract.AppliedChange, bool, error) {
			return eng.LatestActiveChange(contract.UnitResourceLimits, path)
		}
		uOpts.ManagedBackupForChange = func(ch contract.AppliedChange) ([]byte, bool, error) {
			runID, target, ok := strings.Cut(string(ch.Backup), ":")
			if !ok || runID == "" || target == "" {
				return nil, false, nil
			}
			return eng.ReadBackupBytes(contract.RunID(runID), target)
		}
	}
	if o.RootRuntime != nil {
		rt := o.RootRuntime
		uOpts.FSRoot = rt.FSRoot
		if uOpts.UserHome == "" {
			uOpts.UserHome = rt.UserHome
		}
		if rt.XDGConfigHome != "" {
			uOpts.XDGConfigHome = rt.XDGConfigHome
		}
		uOpts.UserUnitDir = rt.UserUnitDir
		uOpts.DockerConfigPath = rt.DockerConfigPath
		uOpts.PodmanConfDir = rt.PodmanConfDir
		uOpts.ProcRoot = rt.ProcRoot
		uOpts.CgroupRoot = rt.CgroupRoot
		uOpts.RunUserRoot = rt.RunUserRoot
		uOpts.DockerDesktopAppPath = rt.DockerDesktopAppPath
		uOpts.OrbStackAppPath = rt.OrbStackAppPath
	}
	return resourcelimits.New(uOpts)
}

func (o Options) newRootEngine() (*engine.Engine, error) {
	return o.newRootEngineWithSink(nil)
}

func (o Options) newRootEngineWithSink(sink contract.Sink) (*engine.Engine, error) {
	journalDir, hostLock := defaultRootJournalPaths()
	var (
		fsRoot      string
		cont        engine.Containment
		insp        engine.ProcessInspector
		lookupEnv   func(string) (string, bool)
		onChown     func(string, contract.Owner)
		fault       engine.FaultFunc
		simulateRef bool
	)
	if o.RootRuntime != nil {
		rt := o.RootRuntime
		fsRoot = rt.FSRoot
		if rt.JournalDir != "" {
			journalDir = rt.JournalDir
		}
		if rt.HostLock != "" {
			hostLock = rt.HostLock
		}
		cont = rt.Containment
		insp = rt.Inspector
		lookupEnv = rt.LookupEnv
		onChown = rt.OnChown
		fault = rt.Fault
		simulateRef = rt.SimulateRoot && rt.FSRoot != ""
		if simulateRef && onChown == nil {
			onChown = func(string, contract.Owner) {}
		}
	}
	if cont == nil || insp == nil {
		defCont, defInsp, err := defaultOSContainmentAndInspector()
		if err != nil {
			return nil, err
		}
		if cont == nil {
			cont = defCont
		}
		if insp == nil {
			insp = defInsp
		}
	}
	if journalDir == "" || hostLock == "" {
		return nil, errors.New("root journal or lock path unavailable on this OS")
	}
	if err := os.MkdirAll(filepath.Dir(hostLock), 0o700); err != nil {
		return nil, fmt.Errorf("prepare host lock folder: %w", err)
	}
	engOpts := engine.Options{
		JournalDir:  journalDir,
		HostLock:    hostLock,
		Root:        fsRoot,
		Scope:       contract.ScopeRoot,
		Sink:        sink,
		Containment: cont,
		Inspector:   insp,
		LookupEnv:   lookupEnv,
		OnChown:     onChown,
		Fault:       fault,
	}
	if simulateRef {
		eng, err := engine.NewForRootTest(engOpts)
		if err != nil {
			return nil, fmt.Errorf("create simulated root engine: %w", err)
		}
		return eng, nil
	}
	eng, err := engine.New(engOpts)
	if err != nil {
		return nil, fmt.Errorf("create root engine: %w", err)
	}
	return eng, nil
}

func (o Options) resolveAccountFromStagedOrConfig(eng *engine.Engine, planDigest contract.Digest, configPath string) (TargetAccount, error) {
	var cfgAccount string
	if configPath != "" {
		cfgMap, err := loadResourceLimitsConfig(configPath, o.Getenv)
		if err != nil {
			return TargetAccount{}, err
		}
		cfgAccount = strings.TrimSpace(cfgMap[cfgKeyTargetAccount])
	}
	if eng != nil && planDigest != "" {
		if in, err := eng.ReadRootPlanInputs(planDigest); err == nil {
			if bound, ok := targetAccountFromInputs(in); ok {
				if cfgAccount != "" && bound.Name != "" && cfgAccount != bound.Name {
					return TargetAccount{}, NewRefusal("root-plan-inputs", fmt.Errorf("%w: target account %q does not match staged %q", engine.ErrRootInputsChanged, cfgAccount, bound.Name))
				}
				return bound, nil
			}
		}
	}
	return o.resolveTargetAccount(cfgAccount)
}

func (o Options) defaultResolveRootStep(_ context.Context, sel RootSelection) (*RootStep, error) {
	if sel.All || sel.Stage != "" || len(sel.Units) != 1 || sel.Units[0] != contract.UnitResourceLimits {
		return nil, nil
	}
	if !o.rootEffectivePrivileged() && (o.RootRuntime == nil || o.RootRuntime.JournalDir == "") {
		return nil, NewError(ClassPersonMustAct, fmt.Errorf("%w: run %s as root via sudo", engine.ErrRootApprovalRequired, stagedExecutable))
	}
	eng, err := o.newRootEngineWithSink(sel.Sink)
	if err != nil {
		return nil, fmt.Errorf("init root engine: %w", err)
	}
	if sel.Verb == contract.VerbRevert {
		revPlan, receipt, err := eng.FindRootRevertByPhrase(sel.ApprovePlan)
		if err != nil {
			acct, aerr := o.resolveAccountFromStagedOrConfig(nil, "", sel.Config)
			if aerr != nil {
				return nil, aerr
			}
			u := o.newResourceLimitsUnitForAccount("", false, acct, eng)
			// Pass an empty plan/receipt so Engine.RevertRoot records a blocked hand-over (exit 3).
			return &RootStep{
				Engine:  eng,
				Unit:    u,
				Plan:    contract.Plan{Unit: u.ID()},
				Receipt: &contract.Receipt{Unit: u.ID()},
			}, nil
		}
		acct, err := o.resolveAccountFromStagedOrConfig(eng, receipt.PlanDigest, sel.Config)
		if err != nil {
			return nil, err
		}
		u := o.newResourceLimitsUnitForAccount("", false, acct, eng)
		return &RootStep{
			Engine:  eng,
			Unit:    u,
			Plan:    revPlan,
			Receipt: &receipt,
		}, nil
	}
	stagedPlan, err := eng.FindRootPlanByPhrase(sel.ApprovePlan)
	if err != nil {
		acct, aerr := o.resolveAccountFromStagedOrConfig(nil, "", sel.Config)
		if aerr != nil {
			return nil, aerr
		}
		u := o.newResourceLimitsUnitForAccount("", false, acct, eng)
		// Pass an empty plan so Engine.ApplyRoot records a blocked hand-over (exit 3).
		return &RootStep{
			Engine: eng,
			Unit:   u,
			Plan:   contract.Plan{Unit: u.ID()},
		}, nil
	}
	acct, err := o.resolveAccountFromStagedOrConfig(eng, stagedPlan.Digest, sel.Config)
	if err != nil {
		return nil, err
	}
	u := o.newResourceLimitsUnitForAccount("", false, acct, eng)
	return &RootStep{
		Engine: eng,
		Unit:   u,
		Plan:   stagedPlan,
	}, nil
}

// RecordSudoFailure is called by the conductor when the privilege hand-over
// fails before the staged process starts. The caller supplies its own journal.
func RecordSudoFailure(journal *engine.Engine, unit contract.UnitID, digest contract.Digest) error {
	return rootStepError(journal.BlockRootStep(unit, digest, true))
}

func rootStepError(err error) error {
	if err == nil {
		return nil
	}
	switch engine.ExitCode(err) {
	case contract.ExitPersonMustAct:
		return NewError(ClassPersonMustAct, err)
	case contract.ExitRefused:
		return NewRefusal("root-plan-inputs", err)
	case contract.ExitRecoveryBlocks:
		return NewError(ClassRecovery, err)
	case contract.ExitCancelled:
		return NewError(ClassCancelled, err)
	default:
		return NewError(ClassFailed, err)
	}
}

func wireRootApply(cmd *cobra.Command, opts Options, flags *sharedFlags, selection func() RootSelection) {
	stub := cmd.RunE
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		if !flags.apply || opts.ResolveRootStep == nil {
			return stub(cmd, args)
		}
		sel := selection()
		if sel.Sink == nil {
			sel.Sink = newCLIEventSink(configRenderer(cmd, flags.json))
		}
		step, err := opts.ResolveRootStep(cmd.Context(), sel)
		if err != nil {
			return err
		}
		if step == nil {
			return stub(cmd, args)
		}
		if step.Engine == nil || step.Unit == nil {
			return NewError(ClassFailed, errors.New("root step is missing its engine or unit"))
		}
		if sel.Verb == contract.VerbRevert {
			if step.Receipt == nil {
				return NewError(ClassFailed, errors.New("root revert step is missing its receipt"))
			}
			return rootStepError(step.Engine.RevertRoot(cmd.Context(), step.Unit, step.Plan, *step.Receipt, flags.approvePlan))
		}
		return rootStepError(step.Engine.ApplyRoot(cmd.Context(), step.Unit, step.Plan, flags.approvePlan))
	})
}
