package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gowebpki/jcs"
	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
)

const (
	flagMove = "move"

	apSchemaVersion    = 1
	apMachineLabel     = "the target workstation"
	apDefaultAccount   = "agent"
	apMoveHint         = "To move these running processes now, run: wskit agent-placement verify --move"
	apPreviewNotice    = "Preview only; pass --apply to make these changes."
	apRevertPreview    = "Preview only; pass --apply to revert."
	apNoReceiptRule    = "no-verified-receipt"
	apReadOnlyRule     = "read-only-command"
	apReceiptDirName   = "receipts"
	apJournalDirName   = "journal"
	apHostLockFileName = "host.lock"

	lineDrift    = "  drift "
	lineRestore  = "  restore "
	lineRestored = "  restored "
)

// AgentPlacementHooks lets tests override host-bound dependencies of the
// agent-placement CLI commands without touching live host files or processes.
// A nil pointer on Options uses real OS defaults.
type AgentPlacementHooks struct {
	Home          string
	OS            string
	UID           *int
	DesktopDirs   []string
	AgentCommands []string
	Processes     func(context.Context) ([]agentplacement.Process, error)
	MoveScope     func(context.Context, []int) error
	MoveProcess   func(context.Context, int) error
	CheckHost     func(context.Context, planner.Plan) error
	LookupUser    func(string) (*user.User, error)
	LookupUID     func(string) (*user.User, error)
	JournalDir    string
	HostLock      string
	StateDir      string
}

type unitPlanDocument struct {
	SchemaVersion int                        `json:"schema_version"`
	ID            contract.PlanID            `json:"id"`
	Unit          contract.UnitID            `json:"unit"`
	Digest        contract.Digest            `json:"digest"`
	InputHashes   map[string]contract.Digest `json:"input_hashes,omitempty"`
	InputsDigest  contract.Digest            `json:"inputs_digest,omitempty"`
	Changes       []contract.Change          `json:"changes"`
	NonDefaults   []contract.ConfigKey       `json:"non_defaults"`
	BlockedBy     []string                   `json:"blocked_by"`
	CannotUndo    []string                   `json:"cannot_undo"`
	Outcome       *contract.Outcome          `json:"outcome"`
}

type unitStatusDocument struct {
	SchemaVersion int               `json:"schema_version"`
	Unit          contract.UnitID   `json:"unit"`
	Applied       bool              `json:"applied"`
	Drift         []string          `json:"drift"`
	LastReceipt   *contract.Receipt `json:"last_receipt,omitempty"`
	// NotKnown says what the command could not find out.
	NotKnown string `json:"not_known,omitempty"`
	// WaitsForCheck says why the part waits for a check after an undo of another part,
	// and which command checks it.
	WaitsForCheck string `json:"waits_for_check,omitempty"`
}

type agentPlacementApplyDocument struct {
	SchemaVersion int                    `json:"schema_version"`
	Unit          contract.UnitID        `json:"unit"`
	Applied       bool                   `json:"applied"`
	Plan          unitPlanDocument       `json:"plan"`
	Result        *contract.Result       `json:"result,omitempty"`
	Handover      contract.Handover      `json:"handover"`
	Outside       *agentplacement.Report `json:"outside,omitempty"`
}

type agentPlacementMoveItem struct {
	Where    string   `json:"where"`
	PIDs     []int    `json:"pids"`
	Commands []string `json:"commands"`
	Error    string   `json:"error,omitempty"`
}

type agentPlacementVerifyDocument struct {
	SchemaVersion int                      `json:"schema_version"`
	Unit          contract.UnitID          `json:"unit"`
	Outcome       contract.Outcome         `json:"outcome"`
	Checks        []contract.CheckResult   `json:"checks"`
	Outside       agentplacement.Report    `json:"outside"`
	Moved         []agentPlacementMoveItem `json:"moved,omitempty"`
}

type agentPlacementRevertDocument struct {
	SchemaVersion int                         `json:"schema_version"`
	Unit          contract.UnitID             `json:"unit"`
	Applied       bool                        `json:"applied"`
	ReceiptRunID  contract.RunID              `json:"receipt_run_id"`
	Targets       []string                    `json:"targets"`
	Steps         []agentplacement.RevertStep `json:"steps,omitempty"`
	// Digest starts with the approval value.
	Digest        contract.Digest `json:"digest,omitempty"`
	OtherJournals []string        `json:"other_journals,omitempty"`
}

type resolvedAgentPlacement struct {
	unit     *agentplacement.Unit
	topology contract.Topology
	config   planner.AgentPlacementConfig
	osName   string
	home     string
	account  string
	machine  string
	// lost says for a command that changes nothing that the options of the last apply
	// are not known. It is empty when they are.
	lost string
}

func wireAgentPlacementUnit(unitCmd *cobra.Command, opts Options, flags *sharedFlags) {
	var topology string
	unitCmd.PersistentFlags().StringVar(&topology, flagTopology, "", "select single or separate accounts")

	planCmd := &cobra.Command{
		Use:   contract.VerbPlan.String(),
		Short: "plan the agent-placement unit",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				return NewRefusal("plan-is-read-only", errors.New("agent-placement plan does not accept --apply"))
			}
			return runAgentPlacementPlan(cmd, opts, flags, topology)
		}),
	}

	applyCmd := &cobra.Command{
		Use:   contract.VerbApply.String(),
		Short: "apply the agent-placement unit",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			return runAgentPlacementApply(cmd, opts, flags, topology, "")
		}),
	}

	var moveFlag bool
	verifyCmd := &cobra.Command{
		Use:   contract.VerbVerify.String(),
		Short: "verify the agent-placement unit",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				return NewRefusal(apReadOnlyRule, errors.New("agent-placement verify does not accept --apply; use --move to move running agent processes"))
			}
			return runAgentPlacementVerify(cmd, opts, flags, topology, moveFlag)
		}),
	}
	verifyCmd.Flags().BoolVar(&moveFlag, flagMove, false, "move listed running agent processes into the agent-work ceiling")

	revertCmd := &cobra.Command{
		Use:   contract.VerbRevert.String(),
		Short: "revert the agent-placement unit",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			return runAgentPlacementRevert(cmd, opts, flags, topology)
		}),
	}

	statusCmd := &cobra.Command{
		Use:   contract.VerbStatus.String(),
		Short: "status the agent-placement unit",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				return NewRefusal(apReadOnlyRule, errors.New("agent-placement status does not accept --apply"))
			}
			return runAgentPlacementStatus(cmd, opts, flags, topology)
		}),
	}

	explainCmd := &cobra.Command{
		Use:   contract.VerbExplain.String(),
		Short: "explain the agent-placement unit",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				return NewRefusal(apReadOnlyRule, errors.New("agent-placement explain does not accept --apply"))
			}
			return runAgentPlacementExplain(cmd, opts, flags, topology)
		}),
	}

	unitCmd.AddCommand(planCmd, applyCmd, verifyCmd, revertCmd, statusCmd, explainCmd)
}

func resolveAgentPlacement(ctx context.Context, opts Options, flags *sharedFlags, topologyFlag, planFile string) (resolvedAgentPlacement, error) {
	var (
		cfg      planner.Config
		planData *planner.Plan
		err      error
	)
	if planFile != "" && flags.config != "" {
		return resolvedAgentPlacement{}, NewError(ClassUsage, errors.New("--plan-file cannot be combined with --config"))
	}
	if planFile != "" {
		p, rerr := readPlan(planFile)
		if rerr != nil {
			return resolvedAgentPlacement{}, rerr
		}
		planData = &p
		if flags.apply {
			checkHost := func(c context.Context, plan planner.Plan) error {
				return plan.CheckHost(c)
			}
			if opts.AgentPlacement != nil && opts.AgentPlacement.CheckHost != nil {
				checkHost = opts.AgentPlacement.CheckHost
			}
			if cerr := checkHost(ctx, *planData); cerr != nil {
				return resolvedAgentPlacement{}, planningError(cerr)
			}
			if planData.PreviewOnly {
				return resolvedAgentPlacement{}, NewRefusal("preview-only-plan", errors.New("exported plan is preview-only; build a plan on the target before applying"))
			}
		}
	}
	if flags.config != "" {
		cfg, err = readPlanningConfig(flags.config)
		if err != nil {
			return resolvedAgentPlacement{}, err
		}
	}

	var home string
	if planData != nil {
		home, err = placementPlanHome(opts, *planData, flags.apply)
	} else {
		home, err = placementHome(opts)
	}
	if err != nil {
		return resolvedAgentPlacement{}, err
	}

	switch {
	case planData != nil:
		// A plan file excludes --config, so cfg holds nothing else.
		cfg.Topology = planData.Topology
	case flags.config == "" && topologyFlag == "":
		last, err := rememberedPlacement(ctx, opts, home)
		if err != nil {
			return resolvedAgentPlacement{}, err
		}
		cfg.Topology, cfg.AgentPlacement = last.Topology, last.config()
	}
	topology, err := accountTopology(cfg, topologyFlag)
	if err != nil {
		return resolvedAgentPlacement{}, err
	}

	osName := runtime.GOOS
	if planData != nil && planData.Target.OS != "" {
		osName = planData.Target.OS
	}
	account := resolveAccountName(opts, cfg, planData)

	apCfg := cfg.AgentPlacement
	if planData != nil {
		apCfg = planData.AgentPlacementConfig()
	}

	apOpts := agentplacement.Options{
		Home:      home,
		OS:        osName,
		Topology:  topology,
		ShellHook: apCfg.ShellHook,
		Launchers: apCfg.Launchers,
	}
	if opts.AgentPlacement != nil {
		if opts.AgentPlacement.OS != "" {
			apOpts.OS = opts.AgentPlacement.OS
		}
		apOpts.UID = opts.AgentPlacement.UID
		apOpts.DesktopDirs = opts.AgentPlacement.DesktopDirs
		apOpts.AgentCommands = opts.AgentPlacement.AgentCommands
		apOpts.Processes = opts.AgentPlacement.Processes
		apOpts.MoveScope = opts.AgentPlacement.MoveScope
		apOpts.MoveProcess = opts.AgentPlacement.MoveProcess
	}
	u, err := agentplacement.New(apOpts)
	if err != nil {
		return resolvedAgentPlacement{}, mapAgentPlacementError(err)
	}
	return resolvedAgentPlacement{
		unit:     u,
		topology: topology,
		config:   apCfg,
		osName:   apOpts.OS,
		home:     apOpts.Home,
		account:  account,
		machine:  apMachineLabel,
	}, nil
}

func cleanResolvedHome(home string) string {
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return ""
	}
	home = filepath.Clean(home)
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		return resolved
	}
	return home
}

// systemAccountHome returns the home folder of the current effective UID from
// the system user database (ignoring HOME), resolving links. If the system
// cannot return a usable home folder, it refuses rather than falling back to
// HOME. Test-only fields (AgentPlacement.Home, accountHome) are never populated
// by the shipped program from flags or environment variables.
func systemAccountHome(opts Options) (string, error) {
	if opts.AgentPlacement != nil && opts.AgentPlacement.Home != "" {
		if home := cleanResolvedHome(opts.AgentPlacement.Home); home != "" {
			return home, nil
		}
		return "", NewRefusal(rulePartAccount, fmt.Errorf("configured home folder %q cannot be used", opts.AgentPlacement.Home))
	}
	if opts.accountHome != "" {
		if home := cleanResolvedHome(opts.accountHome); home != "" {
			return home, nil
		}
		return "", NewRefusal(rulePartAccount, fmt.Errorf("account home folder %q cannot be used", opts.accountHome))
	}
	if home := testAccountHomeOverride(opts); home != "" {
		return home, nil
	}
	curUID := opts.effectiveUID()
	lookupID := user.LookupId
	if opts.AgentPlacement != nil {
		if opts.AgentPlacement.UID != nil {
			curUID = *opts.AgentPlacement.UID
		}
		if opts.AgentPlacement.LookupUID != nil {
			lookupID = opts.AgentPlacement.LookupUID
		}
	}
	u, err := lookupID(strconv.Itoa(curUID))
	if err != nil {
		return "", NewRefusal(rulePartAccount, fmt.Errorf("cannot determine the home folder of UID %d from the system account database: %w", curUID, err))
	}
	home := cleanResolvedHome(u.HomeDir)
	if home == "" {
		return "", NewRefusal(rulePartAccount, fmt.Errorf("system account database gives an unusable home folder %q for UID %d", u.HomeDir, curUID))
	}
	return home, nil
}

// checkAccountHome enforces one rule at the start of every non-root command that
// writes into, or decides by, the home of the account, so that no part writes into a
// wrong home folder:
//   - apply, undo, resume and settle stop before reading or writing anything when HOME
//     is missing or disagrees with the system account home;
//   - commands that only read go on with the system account home and say so in one
//     line on stderr;
//   - commands that do not use the home of the account, such as a machine part or a
//     job that passes through, are not checked and print nothing.
func checkAccountHome(cmd *cobra.Command, opts Options, flags *sharedFlags) error {
	switch cmd.Name() {
	case helpCommand, "version", "completion", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return nil
	}
	if opts.effectiveUID() == 0 || !needsAccountHome(cmd, opts) {
		return nil
	}
	return enforceAccountHome(cmd, opts, mustMatchAccountHome(cmd, flags))
}

// enforceAccountHome checks HOME against the system account home. When mustMatch
// is true, a missing or mismatched HOME stops the command before any I/O; when
// false, it prints a one-line note on stderr and lets read-only work continue.
func enforceAccountHome(cmd *cobra.Command, opts Options, mustMatch bool) error {
	if opts.effectiveUID() == 0 {
		return nil
	}
	sysHome, err := systemAccountHome(opts)
	if err != nil {
		if mustMatch {
			return err
		}
		return nil
	}
	envHome := opts.Getenv(homeEnv)
	if envHome != "" && cleanResolvedHome(envHome) == sysHome {
		return nil
	}
	switch {
	case mustMatch:
		return NewRefusal(rulePartAccount, otherHomeError{env: envHome, home: sysHome})
	case envHome == "":
		cmd.PrintErrln(fmt.Sprintf("Note: HOME is not set. wskit reads the home of this account, %s, and changes nothing.", sysHome))
	default:
		cmd.PrintErrln(fmt.Sprintf("Note: HOME points to %s, but the home of this account is %s. wskit reads %s and changes nothing; set HOME to %s before changing or undoing anything.", envHome, sysHome, sysHome, sysHome))
	}
	return nil
}

// otherHomeError is the refusal of a change while HOME is not the home of the
// account. Its text is a whole sentence for a person.
type otherHomeError struct {
	// env is HOME, or empty when it is not set. home is the home of the account.
	env, home string
}

func (e otherHomeError) Error() string {
	if e.env == "" {
		return fmt.Sprintf("HOME is not set, but the home of this account is %s. Start the command again with HOME set to %s.", e.home, e.home)
	}
	return fmt.Sprintf("HOME points to %s, but the home of this account is %s. Start the command again with HOME set to %s.", e.env, e.home, e.home)
}

// mustMatchAccountHome reports whether cmd writes, undoes, or recovers.
func mustMatchAccountHome(cmd *cobra.Command, flags *sharedFlags) bool {
	if flags.apply {
		return true
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c.Name() == contract.VerbResume.String() {
			return true
		}
	}
	return false
}

// needsAccountHome reports whether cmd acts on files under an account's home. The
// commands of workloads do so only on a Mac; on Ubuntu workloads is a part of the
// machine.
func needsAccountHome(cmd *cobra.Command, opts Options) bool {
	for c := cmd; c != nil; c = c.Parent() {
		switch c.Name() {
		case contract.VerbResume.String():
			return true
		case contract.VerbRevert.String():
			if c.Parent() == c.Root() {
				return true
			}
		case contract.CmdSetup.String():
			return setupNeedsAccountHome(c, opts)
		}
		if unitNeedsAccountHome(contract.UnitID(c.Name()), opts) {
			return true
		}
	}
	return false
}

// setupNeedsAccountHome reports whether a setup command with --unit names a
// unit that touches an account's home. Without --unit, runSetup decides from
// the units that the built plan actually holds for this account.
func setupNeedsAccountHome(cmd *cobra.Command, opts Options) bool {
	f := cmd.Flags().Lookup(flagUnit)
	if f == nil {
		return false
	}
	v, ok := f.Value.(*unitListValue)
	if !ok || len(v.units) == 0 {
		return false
	}
	return slices.ContainsFunc(v.units, func(id contract.UnitID) bool {
		return unitNeedsAccountHome(id, opts)
	})
}

func unitNeedsAccountHome(id contract.UnitID, opts Options) bool {
	switch id {
	case contract.UnitAgentPlacement, contract.UnitOrca,
		contract.UnitRunawayWatch, contract.UnitAgentSettings:
		return true
	}
	if id != contract.UnitWorkloads || workloadsOfAccount(opts) {
		if _, ok := findAccountPart(id); ok {
			return true
		}
	}
	return false
}

// otherPlacementJournals returns any existing agent-placement journal folders
// under another home (HOME when it differs from sysHome) or the default state
// path under sysHome when currentJournalDir lives elsewhere. It only stats the
// paths and never opens or uses them.
func otherPlacementJournals(opts Options, sysHome, currentJournalDir string) []string {
	current := cleanResolvedHome(currentJournalDir)
	var candidates []string
	if envHome := cleanResolvedHome(opts.Getenv(homeEnv)); envHome != "" && envHome != sysHome {
		candidates = append(candidates, filepath.Join(envHome, ".local", "state", kitFolderName, apJournalDirName))
	}
	if sysHome != "" {
		candidates = append(candidates, filepath.Join(sysHome, ".local", "state", kitFolderName, apJournalDirName))
	}
	seen := map[string]bool{}
	var dirs []string
	for _, cand := range candidates {
		resolved := cleanResolvedHome(cand)
		if resolved == "" || resolved == current || seen[resolved] {
			continue
		}
		seen[resolved] = true
		if _, err := os.Lstat(resolved); err == nil {
			dirs = append(dirs, resolved)
		}
	}
	slices.Sort(dirs)
	return dirs
}

func formatOtherPlacementJournals(dirs []string) string {
	if len(dirs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, dir := range dirs {
		b.WriteString("Older agent-placement journal at " + dir + ": this version does not undo it; the version that wrote it can.\n")
	}
	return b.String()
}

// legacyHomeJournals checks whether HOME points to a different folder than the
// system home and already contains one or more journals from an earlier version
// (matching part when non-empty). It only stats the paths and never opens or
// uses those journals.
func legacyHomeJournals(opts Options, sysHome string, part contract.UnitID) (envHome string, dirs []string) {
	envHome = cleanResolvedHome(opts.Getenv("HOME"))
	if envHome == "" || envHome == sysHome {
		return "", nil
	}
	_, _, sysState, err := resolveAgentPlacementStatePaths(opts, sysHome)
	if err != nil {
		return "", nil
	}
	legacyDir, legacyLock, legacyState, err := resolveAgentPlacementStatePaths(opts, envHome)
	if err != nil || legacyState == sysState {
		return "", nil
	}
	for _, j := range accountJournals(legacyDir, legacyLock, legacyState) {
		if part != "" && j.unit != part {
			continue
		}
		if _, err := os.Lstat(j.dir); err == nil {
			dirs = append(dirs, j.dir)
		}
	}
	slices.Sort(dirs)
	return envHome, dirs
}

// placementPlanHome resolves the account and system home directory bound to an
// exported plan. On apply it refuses any UID mismatch or unresolvable target
// account; for both preview and apply it binds to the system account's home
// rather than HOME.
func placementPlanHome(opts Options, plan planner.Plan, apply bool) (string, error) {
	agent := plan.Accounts.Agent
	if agent == "" {
		return systemAccountHome(opts)
	}
	curUID := opts.effectiveUID()
	lookup := user.Lookup
	if opts.AgentPlacement != nil {
		if opts.AgentPlacement.UID != nil {
			curUID = *opts.AgentPlacement.UID
		}
		if opts.AgentPlacement.LookupUser != nil {
			lookup = opts.AgentPlacement.LookupUser
		}
	}
	u, err := lookup(agent)
	if apply {
		if curUID == 0 {
			return "", NewRefusal(rulePartAccount, fmt.Errorf("agent-placement runs as %s, not as root", agent))
		}
		if err != nil {
			if plan.Topology == contract.TopologySingle && agent == planner.DefaultSetupAccount {
				return systemAccountHome(opts)
			}
			return "", NewRefusal(rulePartAccount, fmt.Errorf("plan targets agent account %q, which cannot be resolved on this machine; run as %s", agent, agent))
		}
		agentUID, err := strconv.Atoi(u.Uid)
		if err != nil {
			return "", NewRefusal(rulePartAccount, fmt.Errorf("plan targets agent account %q with unreadable UID %q", agent, u.Uid))
		}
		if agentUID != curUID {
			return "", NewRefusal(rulePartAccount, fmt.Errorf("plan targets agent account %q (UID %d), but this command runs as UID %d; run it as %s", agent, agentUID, curUID, agent))
		}
		home := cleanResolvedHome(u.HomeDir)
		if home == "" {
			return "", NewRefusal(rulePartAccount, fmt.Errorf("plan targets agent account %q with unusable home folder %q", agent, u.HomeDir))
		}
		return home, nil
	}
	if err == nil {
		if home := cleanResolvedHome(u.HomeDir); home != "" {
			return home, nil
		}
	}
	if plan.Topology == contract.TopologySingle && agent == planner.DefaultSetupAccount {
		return systemAccountHome(opts)
	}
	return filepath.Join("/srv/accounts", agent), nil
}

// accountTopology takes the topology from the flag, then the configuration,
// then its purpose. Without any of them the account is the person's own.
func accountTopology(cfg planner.Config, topologyFlag string) (contract.Topology, error) {
	topology := contract.TopologySingle
	if cfg.Purpose == planner.AgentHost {
		topology = contract.TopologySeparate
	}
	if cfg.Topology != "" {
		topology = cfg.Topology
	}
	if topologyFlag != "" {
		topology = contract.Topology(topologyFlag)
	}
	if !topology.Valid() {
		return "", NewError(ClassUsage, fmt.Errorf("%w: unknown topology %q", ErrUsage, topology))
	}
	return topology, nil
}

func resolveAccountName(opts Options, cfg planner.Config, p *planner.Plan) string {
	if p != nil && p.Accounts.Agent != "" {
		return p.Accounts.Agent
	}
	if cfg.Accounts.Agent != "" {
		return cfg.Accounts.Agent
	}
	if name := opts.Getenv("USER"); name != "" {
		return name
	}
	if cur, err := user.Current(); err == nil && cur.Username != "" {
		return cur.Username
	}
	return apDefaultAccount
}

func previewAccountHome(p planner.Plan, opts Options) (string, error) {
	account := p.Accounts.Agent
	if !p.PreviewOnly {
		if account != "" {
			lookup := user.Lookup
			if opts.AgentPlacement != nil && opts.AgentPlacement.LookupUser != nil {
				lookup = opts.AgentPlacement.LookupUser
			}
			if u, err := lookup(account); err == nil {
				if home := cleanResolvedHome(u.HomeDir); home != "" {
					return home, nil
				}
			}
			if p.Topology == contract.TopologySingle && account == planner.DefaultSetupAccount {
				return systemAccountHome(opts)
			}
		} else {
			return systemAccountHome(opts)
		}
	}
	if account == "" {
		account = apDefaultAccount
	}
	return filepath.Join("/srv/accounts", account), nil
}

func renderWorkflowAgentPlacement(p planner.Plan, opts Options) (string, error) {
	selected := false
	for _, u := range p.Units {
		if u.ID == contract.UnitAgentPlacement && u.Outcome == nil {
			selected = true
			break
		}
	}
	if !selected {
		return "", nil
	}
	home, err := previewAccountHome(p, opts)
	if err != nil {
		return "", err
	}
	cfg := p.AgentPlacementConfig()
	u, err := agentplacement.New(agentplacement.Options{
		Home:      home,
		OS:        p.Target.OS,
		Topology:  p.Topology,
		ShellHook: cfg.ShellHook,
		Launchers: cfg.Launchers,
	})
	if err != nil {
		return "", planningError(fmt.Errorf("%w: %w", planner.ErrInput, err))
	}
	return u.PlanText(), nil
}

func mapAgentPlacementError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, agentplacement.ErrConfig):
		return NewError(ClassUsage, err)
	case errors.Is(err, agentplacement.ErrDrift):
		return NewError(ClassDrift, err)
	default:
		return NewError(ClassFailed, err)
	}
}

func makeUnitPlanDocument(p contract.Plan) (unitPlanDocument, error) {
	changes := p.Changes
	if changes == nil {
		changes = []contract.Change{}
	}
	nonDefaults := p.NonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	blockedBy := p.BlockedBy
	if blockedBy == nil {
		blockedBy = []string{}
	}
	cannotUndo := p.CannotUndo
	if cannotUndo == nil {
		cannotUndo = []string{}
	}
	doc := unitPlanDocument{
		SchemaVersion: apSchemaVersion,
		ID:            p.ID,
		Unit:          p.Unit,
		Digest:        p.Digest,
		InputHashes:   p.InputHashes,
		InputsDigest:  p.InputsDigest,
		Changes:       changes,
		NonDefaults:   nonDefaults,
		BlockedBy:     blockedBy,
		CannotUndo:    cannotUndo,
		Outcome:       p.Outcome,
	}
	if doc.Digest == "" {
		raw, err := json.Marshal(struct {
			Unit        contract.UnitID      `json:"unit"`
			Changes     []contract.Change    `json:"changes"`
			NonDefaults []contract.ConfigKey `json:"non_defaults"`
			BlockedBy   []string             `json:"blocked_by"`
			CannotUndo  []string             `json:"cannot_undo"`
			Outcome     *contract.Outcome    `json:"outcome"`
		}{
			Unit: doc.Unit, Changes: doc.Changes, NonDefaults: doc.NonDefaults,
			BlockedBy: doc.BlockedBy, CannotUndo: doc.CannotUndo, Outcome: doc.Outcome,
		})
		if err != nil {
			return unitPlanDocument{}, fmt.Errorf("encode unit plan for digest: %w", err)
		}
		canonical, err := jcs.Transform(raw)
		if err != nil {
			return unitPlanDocument{}, fmt.Errorf("canonicalise unit plan JSON: %w", err)
		}
		sum := sha256.Sum256(canonical)
		doc.Digest = contract.Digest(hex.EncodeToString(sum[:]))
	}
	if doc.ID == "" {
		doc.ID = contract.PlanID(string(doc.Unit) + "-" + string(doc.Digest)[:12])
	}
	return doc, nil
}

func formatPlanChanges(changes []contract.Change) string {
	var b strings.Builder
	anyChange := false
	for _, ch := range changes {
		if ch.Action == contract.ActionNone {
			continue
		}
		anyChange = true
		b.WriteString("  " + string(ch.Action) + " " + ch.Target + "\n")
	}
	if !anyChange {
		b.WriteString("  no file changes needed\n")
	}
	return b.String()
}

func runAgentPlacementPlan(cmd *cobra.Command, opts Options, flags *sharedFlags, topologyFlag string) error {
	r, err := readAgentPlacement(cmd.Context(), opts, flags, topologyFlag, "")
	if err != nil {
		return err
	}
	p, text, err := placementPreview(cmd.Context(), opts, r)
	if err != nil {
		return err
	}
	doc, err := makeUnitPlanDocument(p)
	if err != nil {
		return err
	}
	out := configRenderer(cmd, flags.json)
	if err := out.WriteResult(doc, strings.TrimSuffix(text, "\n")); err != nil {
		return fmt.Errorf("write agent-placement plan: %w", err)
	}
	return nil
}

// foreignToPlacement names what stands in the way of an apply: what it would
// replace or remove although the last apply in the journal of agent-placement does
// not know it, and folders in which others could replace that journal. While a run
// is interrupted, that run is the answer. It only reads.
func foreignToPlacement(ctx context.Context, opts Options, r resolvedAgentPlacement) ([]string, error) {
	dir, last, left, err := lastPlacement(opts, r)
	if err != nil {
		return nil, err
	}
	foreign, err := r.unit.Foreign(ctx, last, left)
	if err != nil {
		return nil, mapAgentPlacementError(err)
	}
	if reason := unsafeFolders(dir); reason != "" {
		foreign = append([]string{reason}, foreign...)
	}
	if len(foreign) > 0 {
		err = interruptedFirst(ctx, opts, contract.UnitAgentPlacement, nil)
	}
	return foreign, err
}

func formatBlockers(blockedBy []string) string {
	var b strings.Builder
	for _, reason := range blockedBy {
		b.WriteString("  blocked: " + reason + "\n")
	}
	return b.String()
}

func resolveAgentPlacementStatePaths(opts Options, home string) (journalDir, hostLock, stateDir string, err error) {
	return agentPlacementStatePaths(opts, home, false)
}

func ensureAgentPlacementStatePaths(opts Options, home string) (journalDir, hostLock, stateDir string, err error) {
	return agentPlacementStatePaths(opts, home, true)
}

func agentPlacementStatePaths(opts Options, home string, create bool) (journalDir, hostLock, stateDir string, err error) {
	override := ""
	if opts.AgentPlacement != nil {
		override = opts.AgentPlacement.StateDir
	}
	stateDir, err = accountStateDir(opts, override, home, create)
	if err != nil {
		return "", "", "", err
	}
	journalDir = filepath.Join(stateDir, apJournalDirName)
	hostLock = filepath.Join(stateDir, apHostLockFileName)
	if opts.AgentPlacement != nil {
		if opts.AgentPlacement.JournalDir != "" {
			journalDir = opts.AgentPlacement.JournalDir
		}
		if opts.AgentPlacement.HostLock != "" {
			hostLock = opts.AgentPlacement.HostLock
		}
	}
	return journalDir, hostLock, stateDir, nil
}

// accountStateDir finds the kit's private state folder of the account and
// resolves links in its path. It creates the folder only when create is set,
// so a read-only command leaves nothing behind. XDG_STATE_HOME counts only while
// HOME is the home of the account: with HOME missing or elsewhere, the command
// reads the account's own folder, as its note says (checkAccountHome).
func accountStateDir(opts Options, override, home string, create bool) (string, error) {
	stateDir := override
	if stateDir == "" {
		ownHome := home == "" || cleanResolvedHome(opts.Getenv(homeEnv)) == cleanResolvedHome(home)
		if base := opts.Getenv(xdgStateHomeEnv); filepath.IsAbs(base) && ownHome {
			stateDir = filepath.Join(base, kitFolderName)
		} else if home != "" {
			stateDir = filepath.Join(home, ".local", "state", kitFolderName)
		} else {
			stateDir = envStateDir(opts)
		}
	}
	if stateDir == "" {
		return "", fmt.Errorf("%w has no place, because the account has no home folder", errStateFolder)
	}
	if create {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return "", fmt.Errorf("%w cannot be made: %w", errStateFolder, err)
		}
	}
	resolved, err := filepath.EvalSymlinks(stateDir)
	if err == nil {
		return resolved, nil
	}
	if !create && errors.Is(err, fs.ErrNotExist) {
		return filepath.Clean(stateDir), nil
	}
	return "", fmt.Errorf("%w cannot be read: %w", errStateFolder, err)
}

func runAgentPlacementApply(cmd *cobra.Command, opts Options, flags *sharedFlags, topologyFlag, planFile string) error {
	resolve := readAgentPlacement
	if flags.apply { // a change needs the options
		resolve = resolveAgentPlacement
	}
	r, err := resolve(cmd.Context(), opts, flags, topologyFlag, planFile)
	if err != nil {
		return err
	}
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: r.osName}, Topology: r.topology}
	handover := r.unit.AgentManagerHandover(r.machine, r.account)
	handoverText := r.unit.HandoverText(r.machine, r.account)

	if !flags.apply {
		p, text, err := placementPreview(cmd.Context(), opts, r)
		if err != nil {
			return err
		}
		doc, err := makeUnitPlanDocument(p)
		if err != nil {
			return err
		}
		text += apPreviewNotice + "\n\n" + handoverText
		res := agentPlacementApplyDocument{
			SchemaVersion: apSchemaVersion,
			Unit:          contract.UnitAgentPlacement,
			Applied:       false,
			Plan:          doc,
			Handover:      handover,
		}
		out := configRenderer(cmd, flags.json)
		if err := out.WriteResult(res, strings.TrimSuffix(text, "\n")); err != nil {
			return fmt.Errorf("write agent-placement preview: %w", err)
		}
		return nil
	}

	if err := interruptedFirst(cmd.Context(), opts, contract.UnitAgentPlacement, nil); err != nil {
		return err
	}
	foreign, err := foreignToPlacement(cmd.Context(), opts, r)
	if err == nil && len(foreign) > 0 {
		err = NewRefusal(rulePartBlocked, fmt.Errorf("agent-placement was not applied, and wskit changed nothing: %s", strings.Join(foreign, "; ")))
	}
	if err != nil {
		return interruptedFirst(cmd.Context(), opts, contract.UnitAgentPlacement, err)
	}
	journalDir, hostLock, stateDir, err := ensureAgentPlacementStatePaths(opts, r.home)
	if err != nil {
		return err
	}
	eng, err := newUserEngine(cmd.Context(), opts, recoveryJournal{
		unit: contract.UnitAgentPlacement, dir: journalDir, hostLock: hostLock, stateDir: stateDir,
		applied: func(run contract.RunID) {
			if err := rememberPlacement(stateDir, run, r); err != nil {
				cmd.PrintErrln("The change is made, but the next command needs the same options again: " + err.Error())
			}
		},
	})
	if err != nil {
		return err
	}
	ep, err := eng.Plan(cmd.Context(), r.unit, in)
	if err != nil {
		return interruptedFirst(cmd.Context(), opts, contract.UnitAgentPlacement, mapAgentPlacementError(err))
	}
	if err := eng.RecordAccountBaseline(cmd.Context(), r.unit); err != nil {
		return rootStepError(err)
	}
	st, err := eng.Status(cmd.Context(), r.unit)
	if err != nil {
		return rootStepError(err)
	}
	if err := eng.ApplyWithDrift(cmd.Context(), r.unit, ep, choiceForMissing(st.Drift, ep.Changes)); err != nil {
		return rootStepError(wayOnForWrapper(err, r.unit.WrapperPath()))
	}
	verifyRes, err := r.unit.Verify(cmd.Context(), ep)
	if err != nil {
		return mapAgentPlacementError(err)
	}
	outside, err := r.unit.Outside(cmd.Context())
	if err != nil {
		return mapAgentPlacementError(err)
	}
	doc, err := makeUnitPlanDocument(ep)
	if err != nil {
		return err
	}
	var text strings.Builder
	text.WriteString("Applied agent-placement (plan " + string(doc.ID) + ").\n")
	text.WriteString(formatPlanChanges(ep.Changes))
	text.WriteString("Verify: " + string(verifyRes.Outcome) + ". " + outside.Summary() + "\n")
	if len(outside.Groups) > 0 {
		text.WriteString(apMoveHint + "\n")
	}
	text.WriteString("\n" + handoverText)
	res := agentPlacementApplyDocument{
		SchemaVersion: apSchemaVersion,
		Unit:          contract.UnitAgentPlacement,
		Applied:       true,
		Plan:          doc,
		Result:        &verifyRes,
		Handover:      handover,
		Outside:       &outside,
	}
	out := configRenderer(cmd, flags.json)
	if err := out.WriteResult(res, strings.TrimSuffix(text.String(), "\n")); err != nil {
		return fmt.Errorf("write agent-placement apply result: %w", err)
	}
	return nil
}

// choiceForMissing lets an apply write a file again that is gone since the last
// apply: that replaces nothing. The unit stops if the file is back by then. Every
// other difference stops the apply.
func choiceForMissing(drift []string, changes []contract.Change) engine.DriftChoice {
	for _, path := range drift {
		if !slices.ContainsFunc(changes, func(ch contract.Change) bool {
			return ch.Target == path && ch.Action == contract.ActionCreate
		}) {
			return ""
		}
	}
	if len(drift) == 0 {
		return ""
	}
	return engine.DriftReapply
}

// wayOnForWrapper adds what a person can do about a changed wrapper.
func wayOnForWrapper(err error, wrapper string) error {
	var drift *engine.DriftError
	if errors.As(err, &drift) && slices.Contains(drift.Details, wrapper) {
		return fmt.Errorf("%w. If you do not need what is in it, delete %s and run the same command again. wskit then writes it anew", err, wrapper)
	}
	return err
}

func runAgentPlacementVerify(cmd *cobra.Command, opts Options, flags *sharedFlags, topologyFlag string, moveFlag bool) error {
	resolve := readAgentPlacement
	if moveFlag { // which programs to move depends on the topology
		resolve = resolveAgentPlacement
	}
	r, err := resolve(cmd.Context(), opts, flags, topologyFlag, "")
	if err != nil {
		return err
	}
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: r.osName}, Topology: r.topology}
	p, err := r.unit.Plan(cmd.Context(), in)
	if err != nil {
		return mapAgentPlacementError(err)
	}
	outside, err := r.unit.Outside(cmd.Context())
	if err != nil {
		return mapAgentPlacementError(err)
	}

	var (
		movedItems []agentPlacementMoveItem
		moveErr    error
	)
	if moveFlag && len(outside.Groups) > 0 {
		moveResults, err := r.unit.Move(cmd.Context(), outside)
		moveErr = err
		for _, mr := range moveResults {
			item := agentPlacementMoveItem{
				Where:    mr.Group.Where,
				PIDs:     mr.Group.PIDs,
				Commands: mr.Group.Commands,
			}
			if mr.Err != nil {
				item.Error = mr.Err.Error()
			}
			movedItems = append(movedItems, item)
		}
		outside, err = r.unit.Outside(cmd.Context())
		if err != nil {
			return mapAgentPlacementError(err)
		}
	}

	verifyRes, err := verifyPlacement(cmd.Context(), opts, r, p)
	if err != nil {
		return err
	}

	var text strings.Builder
	text.WriteString("Verify agent-placement: " + string(verifyRes.Outcome) + "\n")
	for _, ch := range verifyRes.Checks {
		mark := statusLabelPass
		if !ch.OK {
			mark = statusLabelFail
		}
		text.WriteString("  " + mark + " " + string(ch.Name) + ": " + ch.Detail + "\n")
	}
	if len(movedItems) > 0 {
		text.WriteString("Moved running agent processes:\n")
		for _, item := range movedItems {
			pidText := joinInts(item.PIDs)
			if item.Error != "" {
				text.WriteString("  FAIL " + item.Where + " (PIDs " + pidText + "): " + item.Error + "\n")
			} else {
				text.WriteString("  MOVED " + item.Where + " (PIDs " + pidText + ")\n")
			}
		}
		switch r.osName {
		case platform.Linux:
			text.WriteString("  " + agentplacement.MemoryNote + "\n")
		case platform.Darwin:
			text.WriteString("  Applied Darwin background policy (taskpolicy -b -p, PRIO_DARWIN_BG) and nice 5.\n")
		}
	}
	if len(outside.Groups) > 0 {
		text.WriteString("Outside processes:\n")
		for _, g := range outside.Groups {
			text.WriteString("  " + g.Where + ": PIDs " + joinInts(g.PIDs) + " (" + strings.Join(g.Commands, ", ") + ")\n")
		}
		text.WriteString(apMoveHint + "\n")
	}

	doc := agentPlacementVerifyDocument{
		SchemaVersion: apSchemaVersion,
		Unit:          contract.UnitAgentPlacement,
		Outcome:       verifyRes.Outcome,
		Checks:        verifyRes.Checks,
		Outside:       outside,
		Moved:         movedItems,
	}
	out := configRenderer(cmd, flags.json)
	if err := out.WriteResult(doc, strings.TrimSuffix(text.String(), "\n")); err != nil {
		return fmt.Errorf("write agent-placement verify result: %w", err)
	}
	if moveErr != nil {
		return NewError(ClassFailed, errNextReported)
	}
	if verifyRes.Outcome == contract.OutcomeStale {
		return NewError(ClassDrift, errNextReported)
	}
	if r.lost != "" {
		return NewError(ClassPersonMustAct, errNextReported)
	}
	return nil
}

func runAgentPlacementStatus(cmd *cobra.Command, opts Options, flags *sharedFlags, topologyFlag string) error {
	// As for the other parts: while a run is open, "applied" or "drifted" would mislead.
	if err := interruptedFirst(cmd.Context(), opts, contract.UnitAgentPlacement, nil); err != nil {
		return err
	}
	r, err := readAgentPlacement(cmd.Context(), opts, flags, topologyFlag, "")
	if err != nil {
		return err
	}
	st, err := placementStatus(cmd.Context(), opts, r)
	if err != nil {
		return err
	}
	outside, err := r.unit.Outside(cmd.Context())
	if err != nil {
		return mapAgentPlacementError(err)
	}
	drift := st.Drift
	if drift == nil {
		drift = []string{}
	}
	var lastReceipt *contract.Receipt
	if journalDir, _, _, perr := resolveAgentPlacementStatePaths(opts, r.home); perr == nil {
		if rec, found, _ := latestAgentPlacementApplyReceipt(journalDir, r.unit.WrapperPath()); found {
			lastReceipt = &rec
		}
	}
	doc := unitStatusDocument{
		SchemaVersion: apSchemaVersion,
		Unit:          contract.UnitAgentPlacement,
		Applied:       st.Applied,
		Drift:         drift,
		LastReceipt:   lastReceipt,
		NotKnown:      r.notKnown(),
	}
	stateWord := "applied"
	switch {
	case st.Applied && doc.NotKnown != "":
		stateWord = "applied, but not fully checked"
	case st.Applied:
	case lastReceipt == nil:
		// Nothing differs from what the kit left when it left nothing.
		stateWord, drift, doc.Drift = "not in place", nil, []string{}
	default:
		stateWord = "drifted"
	}
	var text strings.Builder
	text.WriteString("Status agent-placement: " + stateWord + "\n")
	for _, path := range drift {
		text.WriteString(lineDrift + path + "\n")
	}
	if doc.NotKnown != "" {
		text.WriteString("  not known: " + doc.NotKnown + "\n")
	}
	text.WriteString("  " + outside.Summary() + "\n")
	if len(outside.Groups) > 0 {
		text.WriteString("  " + apMoveHint + "\n")
	}
	out := configRenderer(cmd, flags.json)
	if err := out.WriteResult(doc, strings.TrimSuffix(text.String(), "\n")); err != nil {
		return fmt.Errorf("write agent-placement status: %w", err)
	}
	return nil
}

func runAgentPlacementExplain(cmd *cobra.Command, opts Options, flags *sharedFlags, topologyFlag string) error {
	r, err := readAgentPlacement(cmd.Context(), opts, flags, topologyFlag, "")
	if err != nil {
		return err
	}
	if r.lost != "" {
		cmd.PrintErrln("The settings below are the defaults, not those of this account: " + r.lost)
	}
	settings := r.unit.Settings()
	optList := make([]string, 0, len(settings))
	defaults := make(map[string]string, len(settings))
	for _, s := range settings {
		optList = append(optList, string(s.Key)+"="+s.Value)
		defaults[string(s.Key)] = s.Value
	}
	rawDefault, err := json.Marshal(defaults)
	if err != nil {
		return fmt.Errorf("encode agent-placement defaults: %w", err)
	}
	explain := contract.Explain{
		SchemaVersion: apSchemaVersion,
		Subject:       contract.UnitAgentPlacement.String(),
		What:          "Puts agent shells and configured apps inside the agent-work ceiling (agent-work.slice on Linux; utility QoS and nice 5 on macOS).",
		Why:           "Terminals opened outside the agent manager, SSH sessions and GUI agent apps otherwise escape the agent-work resource boundary.",
		Options:       optList,
		Default:       rawDefault,
		Risk:          "low",
		Undo:          "wskit agent-placement revert shows the undo. With --apply and --approve-plan it removes the hook block, wrapper, drop-ins, desktop overrides and LaunchAgents while keeping your own shell startup lines.",
		ManualEquivalent: "Install " + r.unit.WrapperPath() + ", add the guarded hook block to your shell startup files, " +
			"and point the agent manager terminal shell at " + r.unit.WrapperPath() + ".",
		Sources: []contract.ExplainSource{
			{
				URL:          "https://www.freedesktop.org/software/systemd/man/latest/systemd-run.html",
				Purpose:      "Linux user-manager transient scope placement into agent-work.slice",
				LastVerified: "2026-11-24",
			},
			{
				URL:          "https://keith.github.io/xcode-man-pages/taskpolicy.8.html",
				Purpose:      "macOS taskpolicy QoS clamping for new processes and background policy for running PIDs",
				LastVerified: sourcesCheckedOn20261220,
			},
		},
	}
	var text strings.Builder
	text.WriteString(r.unit.PlanText())
	text.WriteString("\n")
	text.WriteString(r.unit.HandoverText(r.machine, r.account))
	out := configRenderer(cmd, flags.json)
	if err := out.WriteResult(explain, strings.TrimSuffix(text.String(), "\n")); err != nil {
		return fmt.Errorf("write agent-placement explanation: %w", err)
	}
	return nil
}

type agentPlacementRevertStep struct {
	*agentplacement.Unit
	receipts []contract.Receipt
}

func (s agentPlacementRevertStep) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	if err := s.RevertReceipts(ctx, tx, s.receipts); err != nil {
		return fmt.Errorf("revert agent-placement: %w", err)
	}
	return nil
}

func (s agentPlacementRevertStep) Describe(ctx context.Context) (contract.Description, error) {
	desc, err := s.DescribeRevertReceipts(ctx, s.receipts)
	if err != nil {
		return desc, fmt.Errorf("describe agent-placement revert: %w", err)
	}
	return desc, nil
}

func (s agentPlacementRevertStep) Verify(ctx context.Context, _ contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeFailed}, fmt.Errorf("verify agent-placement revert: %w", err)
	}
	return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeVerified}, nil
}

// placementUndo is what an undo would do now.
type placementUndo struct {
	active []contract.Receipt
	steps  []agentplacement.RevertStep
	digest contract.Digest
}

func planPlacementUndo(ctx context.Context, u *agentplacement.Unit, journalDir string) (placementUndo, error) {
	var p placementUndo
	var err error
	if p.active, err = activeAgentPlacementReceipts(journalDir, u.WrapperPath()); err != nil {
		return p, err
	}
	if len(uniqueActiveRevertTargets(p.active)) == 0 {
		p.active = nil
		return p, nil
	}
	saved := func(run contract.RunID, path string) ([]byte, error) {
		return engine.ReadSavedCopy(journalDir, contract.UnitAgentPlacement, run, path)
	}
	if p.steps, err = u.PlanRevert(ctx, p.active, saved); err != nil {
		return p, mapAgentPlacementError(err)
	}
	if err := refuseChangedPlacement(p.steps); err != nil {
		return p, err
	}
	p.digest, err = placementUndoDigest(p.active, p.steps)
	return p, err
}

func runAgentPlacementRevert(cmd *cobra.Command, opts Options, flags *sharedFlags, topologyFlag string) error {
	r, err := resolveAgentPlacement(cmd.Context(), opts, flags, topologyFlag, "")
	if errors.Is(err, errChoiceLost) { // the journal alone says what goes back
		r, err = resolveAgentPlacement(cmd.Context(), opts, flags, contract.TopologySeparate.String(), "")
	}
	if err != nil {
		return err
	}
	// Before anything else: a run that was cut off is the answer, also when no
	// finished one is recorded.
	if err := interruptedFirst(cmd.Context(), opts, contract.UnitAgentPlacement, nil); err != nil {
		return err
	}
	journalDir, _, _, err := resolveAgentPlacementStatePaths(opts, r.home)
	if err != nil {
		return err
	}
	undo, err := planPlacementUndo(cmd.Context(), r.unit, journalDir)
	if err != nil {
		return err
	}
	otherJournals := otherPlacementJournals(opts, r.home, journalDir)
	active, steps := undo.active, undo.steps
	if len(active) == 0 {
		if len(otherJournals) > 0 {
			return NewRefusal(ruleJournalFolder, fmt.Errorf("no changes of agent-placement are recorded under %s.\n%s", r.home, strings.TrimSuffix(formatOtherPlacementJournals(otherJournals), "\n")))
		}
		doc := agentPlacementRevertDocument{SchemaVersion: apSchemaVersion, Unit: contract.UnitAgentPlacement, Targets: []string{}}
		nothing := strings.TrimSuffix(partUndoCommand(contract.UnitAgentPlacement).nothing, "\n")
		if err := configRenderer(cmd, flags.json).WriteResult(doc, nothing); err != nil {
			return fmt.Errorf("write agent-placement revert result: %w", err)
		}
		return nil
	}
	doc := agentPlacementRevertDocument{
		SchemaVersion: apSchemaVersion,
		Unit:          contract.UnitAgentPlacement,
		ReceiptRunID:  active[len(active)-1].RunID,
		Targets:       uniqueActiveRevertTargets(active),
		Steps:         steps,
		Digest:        undo.digest,
		OtherJournals: otherJournals,
	}
	phrase := engine.ApprovalPhrase(doc.Digest)
	if !flags.apply {
		warnLooseFolders(cmd, journalDir)
		text := formatPlacementUndo("Undo all changes of agent-placement:", steps, false) +
			formatOtherPlacementJournals(otherJournals) +
			"Nothing was changed yet. To do this, run:\n  " + programName + " " + partUndoCommand(contract.UnitAgentPlacement).args +
			" " + strings.Join(approveArgs(phrase), " ")
		if err := configRenderer(cmd, flags.json).WriteResult(doc, text); err != nil {
			return fmt.Errorf("write agent-placement revert preview: %w", err)
		}
		return nil
	}
	changed := engineCLIError(fmt.Errorf("%w. Read the new preview: run the command without --%s", engine.ErrApprovalChanged, flagApply))
	switch flags.approvePlan {
	case phrase:
	case "":
		return approvalMissing()
	default:
		return changed
	}

	journalDir, hostLock, stateDir, err := ensureAgentPlacementStatePaths(opts, r.home)
	if err != nil {
		return err
	}
	eng, err := newUserEngine(cmd.Context(), opts, recoveryJournal{
		unit: contract.UnitAgentPlacement, dir: journalDir, hostLock: hostLock, stateDir: stateDir,
		// Another command can have made a change since the approval was checked. An
		// undo of the old list would then leave that change behind.
		underLock: func(ctx context.Context) error {
			now, err := planPlacementUndo(ctx, r.unit, journalDir)
			if err == nil && now.digest != undo.digest {
				return changed
			}
			return err
		},
	})
	if err != nil {
		return err
	}
	step := agentPlacementRevertStep{Unit: r.unit, receipts: active}
	if err := eng.RecordAccountBaseline(cmd.Context(), step); err != nil {
		return rootStepError(err)
	}
	if err := eng.Apply(cmd.Context(), step, contract.Plan{Unit: r.unit.ID()}); err != nil {
		return rootStepError(err)
	}
	doc.Applied = true
	text := formatPlacementUndo("Reverted agent-placement:", steps, true) + formatOtherPlacementJournals(otherJournals)
	if err := configRenderer(cmd, flags.json).WriteResult(doc, strings.TrimSuffix(text, "\n")); err != nil {
		return fmt.Errorf("write agent-placement revert result: %w", err)
	}
	return nil
}

// refuseChangedPlacement stops an undo that could not put a file back, because
// somebody changed a file that belongs to the kit as a whole, or the block of the kit
// in a startup file.
func refuseChangedPlacement(steps []agentplacement.RevertStep) error {
	var changed, blocks []string
	for _, s := range steps {
		switch s.Effect {
		case agentplacement.RevertRefuse:
			changed = append(changed, s.Path)
		case agentplacement.RevertRefuseBlock:
			blocks = append(blocks, s.Path)
		}
	}
	if len(blocks) > 0 {
		return NewError(ClassDrift, fmt.Errorf("nothing was undone, because somebody edited the block of wskit in %s. Copy what you need from it to another place in the file, "+
			"delete everything from the line \"# BEGIN wskit agent-placement\" to the line \"# END wskit agent-placement\" with both lines, and run the undo again", strings.Join(blocks, ", ")))
	}
	if len(changed) == 0 {
		return nil
	}
	return NewError(ClassDrift, fmt.Errorf("nothing was undone, because this is not as wskit left it: %s. If you do not need what is in it, "+
		"delete it and run: %s agent-placement apply --%s. That writes it anew, and then the undo works", strings.Join(changed, ", "), programName, flagApply))
}

// placementUndoDigest binds the approval to the runs that the undo takes back, to
// what it does with each file and to what the file holds now.
func placementUndoDigest(active []contract.Receipt, steps []agentplacement.RevertStep) (contract.Digest, error) {
	runs := make([]contract.RunID, 0, len(active))
	for _, r := range active {
		runs = append(runs, r.RunID)
	}
	raw, err := json.Marshal(struct {
		Runs  []contract.RunID            `json:"runs"`
		Steps []agentplacement.RevertStep `json:"steps"`
	}{runs, steps})
	if err != nil {
		return "", fmt.Errorf("encode the undo of agent-placement: %w", err)
	}
	sum := sha256.Sum256(raw)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}

// formatPlacementUndo uses the words of the undo of every other account part.
func formatPlacementUndo(title string, steps []agentplacement.RevertStep, done bool) string {
	var b strings.Builder
	b.WriteString(title + "\n")
	for _, s := range steps {
		switch s.Effect {
		case agentplacement.RevertRemove:
			switch {
			case s.Block && done:
				b.WriteString("  removed   the file " + s.Path + ", which held only the block of the kit\n")
			case s.Block:
				b.WriteString("  remove    the file " + s.Path + ", which holds only the block of the kit\n")
			case done:
				b.WriteString("  removed   " + s.Path + "\n")
			default:
				b.WriteString("  remove    " + s.Path + " (it did not exist before)\n")
			}
		case agentplacement.RevertTakeOut:
			word := "take out "
			if done {
				word = "taken out"
			}
			b.WriteString("  " + word + " the block of the kit in " + s.Path + "; your other lines stay\n")
		default:
			b.WriteString("  put back  " + s.Path + "\n")
		}
	}
	return b.String()
}

// readVerifiedReceipts returns one unit's verified receipts, oldest first.
func readVerifiedReceipts(journalDir string, unit contract.UnitID) ([]contract.Receipt, error) {
	dir := filepath.Join(journalDir, apReceiptDirName)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read journal receipts: %w", err)
	}
	type entry struct {
		receipt contract.Receipt
		name    string
		modTime time.Time
	}
	var items []entry
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path) //nolint:gosec // private journal receipt
		if err != nil {
			return nil, fmt.Errorf("read receipt %s: %w", e.Name(), err)
		}
		var rec contract.Receipt
		if err := json.Unmarshal(data, &rec); err != nil {
			continue
		}
		if rec.Unit != unit || rec.Outcome != contract.OutcomeVerified || rec.RunID == "" {
			continue
		}
		info, _ := e.Info()
		var mt time.Time
		if info != nil {
			mt = info.ModTime()
		}
		items = append(items, entry{receipt: rec, name: e.Name(), modTime: mt})
	}
	slices.SortFunc(items, func(a, b entry) int {
		if !a.receipt.Time.Equal(b.receipt.Time) {
			if a.receipt.Time.Before(b.receipt.Time) {
				return -1
			}
			return 1
		}
		if !a.modTime.Equal(b.modTime) {
			if a.modTime.Before(b.modTime) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	out := make([]contract.Receipt, len(items))
	for i, item := range items {
		out[i] = item.receipt
	}
	return out, nil
}

type foldedDigest struct {
	before, after contract.Digest
}

func foldReceiptChanges(receipts []contract.Receipt) ([]string, map[string]*foldedDigest) {
	var order []string
	folded := map[string]*foldedDigest{}
	for _, r := range receipts {
		for _, ch := range r.Changes {
			if _, attr, ok := strings.Cut(ch.Target, "#xattr:"); ok && attr != "" {
				continue
			}
			if f, ok := folded[ch.Target]; ok {
				f.after = ch.After
				continue
			}
			folded[ch.Target] = &foldedDigest{before: ch.Before, after: ch.After}
			order = append(order, ch.Target)
		}
	}
	return order, folded
}

// isRevertReceipt recognises a revert by its missing plan digest, or by the
// removal of keyFile, a file that every apply of the unit leaves in place.
// An empty keyFile leaves only the first sign.
func isRevertReceipt(rec contract.Receipt, keyFile string) bool {
	if rec.PlanDigest == "" {
		return true
	}
	_, folded := foldReceiptChanges([]contract.Receipt{rec})
	if f, ok := folded[keyFile]; ok && f.before != "" && f.after == "" {
		return true
	}
	return false
}

func receiptHasContentChange(rec contract.Receipt) bool {
	_, folded := foldReceiptChanges([]contract.Receipt{rec})
	for _, f := range folded {
		if f.before != f.after {
			return true
		}
	}
	return false
}

func isHexDigest(d contract.Digest) bool {
	if len(d) != 64 {
		return false
	}
	_, err := hex.DecodeString(string(d))
	return err == nil && strings.ToLower(string(d)) == string(d)
}

func activeAgentPlacementReceipts(journalDir, wrapperPath string) ([]contract.Receipt, error) {
	return activeReceipts(journalDir, contract.UnitAgentPlacement, wrapperPath)
}

// activeReceipts returns the unit's receipts since its last revert that
// changed something.
func activeReceipts(journalDir string, unit contract.UnitID, keyFile string) ([]contract.Receipt, error) {
	receipts, err := readVerifiedReceipts(journalDir, unit)
	if err != nil {
		return nil, err
	}
	var active []contract.Receipt
	for _, rec := range receipts {
		if isRevertReceipt(rec, keyFile) {
			active = nil
			continue
		}
		if receiptHasContentChange(rec) {
			active = append(active, rec)
		}
	}
	return active, nil
}

func latestAgentPlacementApplyReceipt(journalDir, wrapperPath string) (contract.Receipt, bool, error) {
	return latestApplyReceipt(journalDir, contract.UnitAgentPlacement, wrapperPath)
}

// latestApplyReceipt returns the unit's last apply, unless a revert followed.
func latestApplyReceipt(journalDir string, unit contract.UnitID, keyFile string) (contract.Receipt, bool, error) {
	receipts, err := readVerifiedReceipts(journalDir, unit)
	if err != nil {
		return contract.Receipt{}, false, err
	}
	var latest *contract.Receipt
	for i := range receipts {
		rec := receipts[i]
		if isRevertReceipt(rec, keyFile) {
			latest = nil
			continue
		}
		if isHexDigest(rec.PlanDigest) {
			rCopy := rec
			if rCopy.Changes == nil {
				rCopy.Changes = []contract.AppliedChange{}
			}
			latest = &rCopy
		}
	}
	if latest == nil {
		return contract.Receipt{}, false, nil
	}
	return *latest, true, nil
}

func uniqueActiveRevertTargets(receipts []contract.Receipt) []string {
	order, folded := foldReceiptChanges(receipts)
	var targets []string
	for _, target := range order {
		if f := folded[target]; f.before != f.after {
			targets = append(targets, target)
		}
	}
	return targets
}

func joinInts(nums []int) string {
	parts := make([]string, 0, len(nums))
	for _, n := range nums {
		parts = append(parts, strconv.Itoa(n))
	}
	return strings.Join(parts, ", ")
}
