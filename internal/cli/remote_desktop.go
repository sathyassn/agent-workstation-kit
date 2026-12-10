package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/units/remotedesktop"
)

var (
	_ engine.RootUnit = (*remotedesktop.Unit)(nil)
	_ engine.RootUnit = (*cliRevertUnit)(nil)
)

const (
	ruleRemoteDesktopConfig = "remote-desktop-config"
	ruleRemoteDesktopRevert = "remote-desktop-revert"

	rdSchemaVersion = 1
	rdPlatformMacOS = "macos"
	rdPlatformLinux = "linux"
)

// RemoteDesktopOptions optionally overrides unit and engine dependencies when
// running `wskit remote-desktop` (used by tests for hermetic execution).
type RemoteDesktopOptions struct {
	UnitOptions remotedesktop.Options
	JournalDir  string
	HostLock    string
	Root        string
	Scope       contract.Scope
	Containment engine.Containment
	Inspector   engine.ProcessInspector
	Sink        contract.Sink
}

type versionedPlanJSON struct {
	SchemaVersion int `json:"schema_version"`
	contract.Plan
}

type versionedStatusJSON struct {
	SchemaVersion int `json:"schema_version"`
	contract.Status
}

type explainSourceJSON struct {
	URL          string `json:"url"`
	Purpose      string `json:"purpose"`
	LastVerified string `json:"last_verified"`
}

type versionedExplainJSON struct {
	SchemaVersion    int                 `json:"schema_version"`
	Subject          string              `json:"subject"`
	What             string              `json:"what"`
	Why              string              `json:"why"`
	Options          []string            `json:"options"`
	Default          any                 `json:"default"`
	Risk             string              `json:"risk"`
	Undo             string              `json:"undo"`
	ManualEquivalent string              `json:"manual_equivalent"`
	Sources          []explainSourceJSON `json:"sources"`
}

type remoteDesktopVerifyJSON struct {
	SchemaVersion int `json:"schema_version"`
	remotedesktop.VerifyReport
}

type remoteDesktopApplyJSON struct {
	SchemaVersion     int              `json:"schema_version"`
	Applied           bool             `json:"applied"`
	Plan              contract.Plan    `json:"plan"`
	Outcome           contract.Outcome `json:"outcome"`
	FilesOK           bool             `json:"files_ok"`
	Activated         bool             `json:"activated"`
	ActivationPending bool             `json:"activation_pending,omitempty"`
	LiveObserved      bool             `json:"live_observed"`
}

type remoteDesktopRevertJSON struct {
	SchemaVersion int             `json:"schema_version"`
	Applied       bool            `json:"applied"`
	Unit          contract.UnitID `json:"unit"`
	PlanDigest    contract.Digest `json:"plan_digest"`
	Files         []string        `json:"files"`
}

func addRemoteDesktopVerbs(unit *cobra.Command, opts Options, shared *sharedFlags) {
	name := contract.UnitRemoteDesktop.String()
	applyCmd := newRemoteDesktopApplyCmd(name, opts, shared)
	wireRootApply(applyCmd, opts, shared, func() RootSelection {
		return RootSelection{
			Units:  []contract.UnitID{contract.UnitRemoteDesktop},
			Verb:   contract.VerbApply,
			Config: shared.config,
		}
	})
	revertCmd := newRemoteDesktopRevertCmd(name, opts, shared)
	wireRootApply(revertCmd, opts, shared, func() RootSelection {
		return RootSelection{
			Units:  []contract.UnitID{contract.UnitRemoteDesktop},
			Verb:   contract.VerbRevert,
			Config: shared.config,
		}
	})
	unit.AddCommand(
		newRemoteDesktopPlanCmd(name, opts, shared),
		applyCmd,
		newRemoteDesktopVerifyCmd(name, opts, shared),
		revertCmd,
		newRemoteDesktopStatusCmd(name, opts, shared),
		newRemoteDesktopExplainCmd(name, opts, shared),
	)
}

func newRemoteDesktopPlanCmd(name string, opts Options, shared *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbPlan.String(),
		Short: fmt.Sprintf("%s the %s unit", contract.VerbPlan, name),
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			u, inputs, err := buildRemoteDesktopUnitAndInputs(opts, shared)
			if err != nil {
				return err
			}
			detail, err := u.PlanDetail(cmd.Context(), inputs)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			staged, err := stageRemoteDesktopRootPreview(cmd.Context(), opts, shared, u, inputs, detail.Plan, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			detail.Plan = staged
			if shared.json {
				return writeJSON(cmd.OutOrStdout(), versionedPlanJSON{
					SchemaVersion: rdSchemaVersion,
					Plan:          detail.Plan,
				})
			}
			return writeRemoteDesktopPlanPlain(cmd.OutOrStdout(), detail, false)
		}),
	}
}

func newRemoteDesktopApplyCmd(name string, opts Options, shared *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbApply.String(),
		Short: fmt.Sprintf("%s the %s unit", contract.VerbApply, name),
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			u, inputs, err := buildRemoteDesktopUnitAndInputs(opts, shared)
			if err != nil {
				return err
			}
			detail, err := u.PlanDetail(cmd.Context(), inputs)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			if !shared.apply {
				staged, err := stageRemoteDesktopRootPreview(cmd.Context(), opts, shared, u, inputs, detail.Plan, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				detail.Plan = staged
				if shared.json {
					return writeJSON(cmd.OutOrStdout(), versionedPlanJSON{
						SchemaVersion: rdSchemaVersion,
						Plan:          detail.Plan,
					})
				}
				return writeRemoteDesktopPlanPlain(cmd.OutOrStdout(), detail, true)
			}

			eng, err := buildRemoteDesktopEngine(opts, shared, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			plan, err := eng.Plan(cmd.Context(), u, inputs)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			if err := eng.Apply(cmd.Context(), u, plan); err != nil {
				return mapRemoteDesktopError(err)
			}
			rep, err := u.VerifyDetail(cmd.Context(), plan)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			if shared.json {
				return writeJSON(cmd.OutOrStdout(), remoteDesktopApplyJSON{
					SchemaVersion:     rdSchemaVersion,
					Applied:           true,
					Plan:              plan,
					Outcome:           rep.Result.Outcome,
					FilesOK:           rep.FilesOK,
					Activated:         rep.Activated,
					ActivationPending: rep.ActivationPending,
					LiveObserved:      rep.LiveObserved,
				})
			}
			return writeRemoteDesktopApplyPlain(cmd.OutOrStdout(), detail, plan, rep)
		}),
	}
}

func newRemoteDesktopVerifyCmd(name string, opts Options, shared *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbVerify.String(),
		Short: fmt.Sprintf("%s the %s unit", contract.VerbVerify, name),
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			u, inputs, err := buildRemoteDesktopUnitAndInputs(opts, shared)
			if err != nil {
				return err
			}
			detail, err := u.PlanDetail(cmd.Context(), inputs)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			rep, err := u.VerifyDetail(cmd.Context(), detail.Plan)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			if shared.json {
				if err := writeJSON(cmd.OutOrStdout(), remoteDesktopVerifyJSON{
					SchemaVersion: rdSchemaVersion,
					VerifyReport:  rep,
				}); err != nil {
					return err
				}
			} else if err := writeRemoteDesktopVerifyPlain(cmd.OutOrStdout(), rep); err != nil {
				return err
			}
			if rep.Result.Outcome != contract.OutcomeVerified {
				return &Error{Class: ClassFailed, Err: errors.New("remote-desktop verification failed")}
			}
			return nil
		}),
	}
}

func newRemoteDesktopRevertCmd(name string, opts Options, shared *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbRevert.String(),
		Short: fmt.Sprintf("%s the %s unit", contract.VerbRevert, name),
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			u, inputs, err := buildRemoteDesktopUnitAndInputs(opts, shared)
			if err != nil {
				return err
			}
			snap, err := readRemoteDesktopSnapshot(cmd.Context(), opts, inputs)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			filePaths := make([]string, 0, len(snap.Files))
			for _, f := range snap.Files {
				filePaths = append(filePaths, f.Path)
			}
			if !shared.apply {
				planDigest := snap.PlanDigest
				if shouldStageRemoteDesktopRoot(opts) {
					eng, err := buildRemoteDesktopEngine(opts, shared, cmd.ErrOrStderr())
					if err != nil {
						return err
					}
					ru := newCLIRevertUnit(u, opts, inputs, snap, filePaths)
					staged, err := eng.StageRootPlan(cmd.Context(), ru, inputs, "")
					if err != nil {
						return mapRemoteDesktopError(err)
					}
					planDigest = staged.Digest
				}
				if shared.json {
					return writeJSON(cmd.OutOrStdout(), remoteDesktopRevertJSON{
						SchemaVersion: rdSchemaVersion,
						Applied:       false,
						Unit:          contract.UnitRemoteDesktop,
						PlanDigest:    planDigest,
						Files:         filePaths,
					})
				}
				return writeRemoteDesktopRevertPlain(cmd.OutOrStdout(), false, planDigest, filePaths)
			}

			eng, err := buildRemoteDesktopEngine(opts, shared, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			ru := newCLIRevertUnit(u, opts, inputs, snap, filePaths)
			revPlan, err := eng.Plan(cmd.Context(), ru, inputs)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			if err := eng.Apply(cmd.Context(), ru, revPlan); err != nil {
				return mapRemoteDesktopError(err)
			}
			if shared.json {
				return writeJSON(cmd.OutOrStdout(), remoteDesktopRevertJSON{
					SchemaVersion: rdSchemaVersion,
					Applied:       true,
					Unit:          contract.UnitRemoteDesktop,
					PlanDigest:    snap.PlanDigest,
					Files:         filePaths,
				})
			}
			return writeRemoteDesktopRevertPlain(cmd.OutOrStdout(), true, snap.PlanDigest, filePaths)
		}),
	}
}

func newRemoteDesktopStatusCmd(name string, opts Options, shared *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbStatus.String(),
		Short: fmt.Sprintf("%s the %s unit", contract.VerbStatus, name),
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			u, _, err := buildRemoteDesktopUnitAndInputs(opts, shared)
			if err != nil {
				return err
			}
			st, err := u.Status(cmd.Context())
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			if st.Drift == nil {
				st.Drift = []string{}
			}
			if shared.json {
				return writeJSON(cmd.OutOrStdout(), versionedStatusJSON{
					SchemaVersion: rdSchemaVersion,
					Status:        st,
				})
			}
			lines := []string{
				fmt.Sprintf("Unit: %s", st.Unit),
				fmt.Sprintf("  Applied: %t", st.Applied),
				fmt.Sprintf("  Drift: %d", len(st.Drift)),
			}
			for _, d := range st.Drift {
				lines = append(lines, "  - "+d)
			}
			if _, err := io.WriteString(cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n"); err != nil {
				return fmt.Errorf("write status output: %w", err)
			}
			return nil
		}),
	}
}

func newRemoteDesktopExplainCmd(name string, opts Options, shared *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbExplain.String(),
		Short: fmt.Sprintf("%s the %s unit", contract.VerbExplain, name),
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			u, inputs, err := buildRemoteDesktopUnitAndInputs(opts, shared)
			if err != nil {
				return err
			}
			detail, err := u.PlanDetail(cmd.Context(), inputs)
			if err != nil {
				return mapRemoteDesktopError(err)
			}
			if shared.json {
				srcs := make([]explainSourceJSON, 0, len(detail.Sources))
				for _, s := range detail.Sources {
					srcs = append(srcs, explainSourceJSON{
						URL:          s.URL,
						Purpose:      s.Purpose,
						LastVerified: s.LastVerified,
					})
				}
				return writeJSON(cmd.OutOrStdout(), versionedExplainJSON{
					SchemaVersion: rdSchemaVersion,
					Subject:       contract.UnitRemoteDesktop.String(),
					What:          "Configure remote desktop session mode (physical console share or headless Linux virtual desktop), screen blanking without fade, lock on disconnect, and single-keyring posture.",
					Why:           "Sharing the physical console prevents duplicate desktop sessions, audio stacks and login keyring daemons, while screen blanking and lock on disconnect protect work desks.",
					Options: []string{
						"remote_desktop.mode = physical | virtual (virtual requires remote_desktop.headless = true on Linux; refused on macOS)",
						"remote_desktop.privacy = true | false (defaults to true on work profiles and false on personal profiles)",
						"remote_desktop.headless = false | true",
						"remote_desktop.activate = restart | handover",
					},
					Default: map[string]any{
						"mode":     detail.Settings.Mode.String(),
						"privacy":  detail.Settings.Privacy,
						"headless": detail.Settings.Headless,
						"activate": detail.Settings.Activate.String(),
					},
					Risk:             "Restarting NoMachine disconnects active remote sessions; virtual mode leaves the login keyring locked until unlocked in-session; macOS Standard Screen Sharing lacks built-in curtain mode.",
					Undo:             "Run `wskit remote-desktop revert --apply` to restore server.cfg and node.cfg byte-for-byte with original ownership and permissions.",
					ManualEquivalent: "Configure CreateDisplay and EnableLockScreen in /usr/NX/etc/server.cfg, EnableScreenBlanking and EnableScreenBlankingEffect in /usr/NX/etc/node.cfg, restart nxserver, or configure macOS Screen Sharing.",
					Sources:          srcs,
				})
			}
			return writeRemoteDesktopExplainPlain(cmd.OutOrStdout(), detail)
		}),
	}
}

func buildRemoteDesktopUnitAndInputs(opts Options, shared *sharedFlags) (*remotedesktop.Unit, contract.Inputs, error) {
	resOpts := schema.ResolveOptions{Getenv: opts.Getenv}
	var stagedFiles map[string][]byte
	if shared.config != "" {
		raw, err := schema.LoadRawFile(shared.config)
		if err != nil {
			return nil, contract.Inputs{}, NewRefusal(ruleSchemaValidation, err)
		}
		if issues, err := schema.CheckRawFileLayer(schema.LayerMachine, raw); err != nil {
			return nil, contract.Inputs{}, mapSchemaError(err)
		} else if len(issues) > 0 {
			return nil, contract.Inputs{}, NewRefusal(ruleSchemaValidation, &schema.ValidationError{Issues: issues})
		}
		rawBytes, err := os.ReadFile(shared.config) //nolint:gosec // user-supplied --config path already validated above
		if err != nil {
			return nil, contract.Inputs{}, NewRefusal(ruleSchemaValidation, err)
		}
		stagedFiles = map[string][]byte{filepath.Clean(shared.config): rawBytes}
		resOpts.Machine = &schema.LayerSource{Path: shared.config, Data: raw}
	}

	resolved, err := schema.Resolve(resOpts)
	if err != nil {
		return nil, contract.Inputs{}, mapSchemaError(err)
	}
	if shared.config != "" {
		explicit := resolved.ToExplicitRawMap()
		if issues := schema.ValidateRaw(explicit, false); len(issues) > 0 {
			return nil, contract.Inputs{}, NewRefusal(ruleSchemaValidation, &schema.ValidationError{Issues: issues})
		}
	}

	cfg := make(map[contract.ConfigKey]string)
	if rv, ok := resolved.Get(schema.KeyProfile); ok {
		if s, isStr := rv.Value.(string); isStr && s != "" {
			cfg[remotedesktop.KeyProfile] = s
		}
	}
	if rv, ok := resolved.Get(schema.KeyRemoteDesktopMode); ok {
		if s, isStr := rv.Value.(string); isStr && s != "" {
			cfg[remotedesktop.KeyMode] = s
		}
	}
	if rv, ok := resolved.Get(schema.KeyRemoteDesktopPrivacy); ok {
		if b, isBool := rv.Value.(bool); isBool {
			cfg[remotedesktop.KeyPrivacy] = strconv.FormatBool(b)
		}
	}
	if rv, ok := resolved.Get(schema.KeyRemoteDesktopHeadless); ok && rv.IsOverride {
		if b, isBool := rv.Value.(bool); isBool {
			cfg[remotedesktop.KeyHeadless] = strconv.FormatBool(b)
		}
	}
	if rv, ok := resolved.Get(schema.KeyRemoteDesktopActivate); ok && rv.IsOverride {
		if s, isStr := rv.Value.(string); isStr && s != "" {
			cfg[remotedesktop.KeyActivate] = s
		}
	}

	var unitOpts remotedesktop.Options
	if opts.RemoteDesktop != nil {
		unitOpts = opts.RemoteDesktop.UnitOptions
		if unitOpts.Root == "" && unitOpts.Inspector == nil && opts.RemoteDesktop.Root != "" {
			unitOpts.Root = opts.RemoteDesktop.Root
		}
	}
	if unitOpts.Getenv == nil {
		unitOpts.Getenv = opts.Getenv
	}

	platOS := resolveRemoteDesktopPlatformOS(unitOpts.Platform, resolved)
	if unitOpts.Platform == "" {
		unitOpts.Platform = remotedesktop.Platform(platOS)
	}

	u, err := remotedesktop.New(unitOpts)
	if err != nil {
		return nil, contract.Inputs{}, mapRemoteDesktopError(err)
	}
	inputs := contract.Inputs{
		Config: cfg,
		Files:  stagedFiles,
		Platform: contract.PlatformFacts{
			OS:   platOS,
			Arch: runtime.GOARCH,
		},
	}
	return u, inputs, nil
}

func resolveRemoteDesktopPlatformOS(explicit remotedesktop.Platform, resolved *schema.ResolvedConfig) string {
	if rv, ok := resolved.Get(schema.KeyMachinePlatform); ok && rv.IsOverride {
		if s, isStr := rv.Value.(string); isStr && s != "" {
			return s
		}
	}
	if explicit != "" {
		return explicit.String()
	}
	if runtime.GOOS == "darwin" {
		return rdPlatformMacOS
	}
	return rdPlatformLinux
}

func buildRemoteDesktopEngine(opts Options, shared *sharedFlags, stderr io.Writer) (*engine.Engine, error) {
	journalDir, hostLock := defaultRootEnginePaths()
	var root string
	var cont engine.Containment
	var insp engine.ProcessInspector
	var sink contract.Sink

	if opts.RemoteDesktop != nil {
		if opts.RemoteDesktop.JournalDir != "" {
			journalDir = opts.RemoteDesktop.JournalDir
		}
		if opts.RemoteDesktop.HostLock != "" {
			hostLock = opts.RemoteDesktop.HostLock
		}
		root = opts.RemoteDesktop.Root
		cont = opts.RemoteDesktop.Containment
		insp = opts.RemoteDesktop.Inspector
		sink = opts.RemoteDesktop.Sink
	}
	if cont == nil || insp == nil {
		defCont, defInsp, err := defaultRootEnginePlatform(journalDir)
		if err != nil {
			return nil, &Error{Class: ClassFailed, Err: err}
		}
		if cont == nil {
			cont = defCont
		}
		if insp == nil {
			insp = defInsp
		}
	}
	if sink == nil && shared.json {
		sink = &jsonEventSink{w: stderr}
	}
	scope := remoteDesktopEngineScope(opts)
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    hostLock,
		Root:        root,
		Scope:       scope,
		Containment: cont,
		Inspector:   insp,
		Sink:        sink,
	})
	if err != nil {
		return nil, &Error{Class: ClassFailed, Err: fmt.Errorf("create engine: %w", err)}
	}
	return eng, nil
}

func remoteDesktopEngineScope(opts Options) contract.Scope {
	if opts.RemoteDesktop != nil {
		if opts.RemoteDesktop.Scope != "" {
			return opts.RemoteDesktop.Scope
		}
		if opts.RemoteDesktop.Root != "" {
			// Hermetic test root runs non-root; real hosts (root == "") keep ScopeRoot
			// so Wave 1 TSK-024 root admission gates unapproved mutations.
			return contract.ScopeUser
		}
	}
	return contract.ScopeRoot
}

func shouldStageRemoteDesktopRoot(opts Options) bool {
	return remoteDesktopEngineScope(opts) == contract.ScopeRoot && os.Geteuid() == 0
}

func stageRemoteDesktopRootPreview(
	ctx context.Context,
	opts Options,
	shared *sharedFlags,
	u engine.RootUnit,
	inputs contract.Inputs,
	fallback contract.Plan,
	stderr io.Writer,
) (contract.Plan, error) {
	if !shouldStageRemoteDesktopRoot(opts) {
		return fallback, nil
	}
	eng, err := buildRemoteDesktopEngine(opts, shared, stderr)
	if err != nil {
		return contract.Plan{}, err
	}
	staged, err := eng.StageRootPlan(ctx, u, inputs, "")
	if err != nil {
		return contract.Plan{}, mapRemoteDesktopError(err)
	}
	return staged, nil
}

func resolveRemoteDesktopRootStep(ctx context.Context, opts Options, sel RootSelection) (*RootStep, error) {
	if remoteDesktopEngineScope(opts) != contract.ScopeRoot {
		return nil, nil
	}
	shared := &sharedFlags{
		config:      sel.Config,
		json:        sel.JSON,
		apply:       true,
		approvePlan: sel.ApprovePlan,
	}
	u, inputs, err := buildRemoteDesktopUnitAndInputs(opts, shared)
	if err != nil {
		return nil, err
	}
	eng, err := buildRemoteDesktopEngine(opts, shared, opts.Stderr)
	if err != nil {
		if os.Geteuid() != 0 && (opts.RemoteDesktop == nil || opts.RemoteDesktop.JournalDir == "") {
			return nil, NewError(ClassPersonMustAct, fmt.Errorf("%w: root privileges required to open root journal for %s", engine.ErrRootApprovalRequired, contract.UnitRemoteDesktop))
		}
		return nil, err
	}

	if sel.Verb == contract.VerbRevert {
		snap, err := readRemoteDesktopSnapshot(ctx, opts, inputs)
		if err != nil {
			return nil, mapRemoteDesktopError(err)
		}
		filePaths := make([]string, 0, len(snap.Files))
		for _, f := range snap.Files {
			filePaths = append(filePaths, f.Path)
		}
		ru := newCLIRevertUnit(u, opts, inputs, snap, filePaths)
		plan, err := eng.FindRootPlan(sel.ApprovePlan)
		if err != nil || plan.Unit != contract.UnitRemoteDesktop {
			plan = contract.Plan{Unit: contract.UnitRemoteDesktop}
		}
		afterRevert := func(context.Context) error {
			if sel.JSON {
				return writeJSON(opts.Stdout, remoteDesktopRevertJSON{
					SchemaVersion: rdSchemaVersion,
					Applied:       true,
					Unit:          contract.UnitRemoteDesktop,
					PlanDigest:    snap.PlanDigest,
					Files:         filePaths,
				})
			}
			return writeRemoteDesktopRevertPlain(opts.Stdout, true, snap.PlanDigest, filePaths)
		}
		return &RootStep{
			Engine:     eng,
			Unit:       ru,
			Plan:       plan,
			AfterApply: afterRevert,
		}, nil
	}

	plan, err := eng.FindRootPlan(sel.ApprovePlan)
	if err != nil || plan.Unit != contract.UnitRemoteDesktop {
		plan = contract.Plan{Unit: contract.UnitRemoteDesktop}
	}
	afterApply := func(applyCtx context.Context) error {
		detail, err := u.PlanDetail(applyCtx, inputs)
		if err != nil {
			return mapRemoteDesktopError(err)
		}
		rep, err := u.VerifyDetail(applyCtx, plan)
		if err != nil {
			return mapRemoteDesktopError(err)
		}
		if sel.JSON {
			return writeJSON(opts.Stdout, remoteDesktopApplyJSON{
				SchemaVersion:     rdSchemaVersion,
				Applied:           true,
				Plan:              plan,
				Outcome:           rep.Result.Outcome,
				FilesOK:           rep.FilesOK,
				Activated:         rep.Activated,
				ActivationPending: rep.ActivationPending,
				LiveObserved:      rep.LiveObserved,
			})
		}
		return writeRemoteDesktopApplyPlain(opts.Stdout, detail, plan, rep)
	}
	return &RootStep{
		Engine:     eng,
		Unit:       u,
		Plan:       plan,
		AfterApply: afterApply,
	}, nil
}

func readRemoteDesktopSnapshot(ctx context.Context, opts Options, inputs contract.Inputs) (*remotedesktop.RevertSnapshot, error) {
	var insp remotedesktop.HostInspector
	var paths remotedesktop.ConfigPaths
	if inputs.Platform.OS == rdPlatformMacOS {
		paths = remotedesktop.DefaultMacOSPaths()
	} else {
		paths = remotedesktop.DefaultLinuxPaths()
	}
	if opts.RemoteDesktop != nil {
		if opts.RemoteDesktop.UnitOptions.Paths != nil && opts.RemoteDesktop.UnitOptions.Paths.SnapshotFile != "" {
			paths.SnapshotFile = opts.RemoteDesktop.UnitOptions.Paths.SnapshotFile
		}
		if opts.RemoteDesktop.UnitOptions.Inspector != nil {
			insp = opts.RemoteDesktop.UnitOptions.Inspector
		} else {
			root := opts.RemoteDesktop.UnitOptions.Root
			if root == "" {
				root = opts.RemoteDesktop.Root
			}
			insp = &remotedesktop.FSInspector{Root: root}
		}
	} else {
		insp = &remotedesktop.FSInspector{}
	}

	fi, err := insp.ReadFile(ctx, paths.SnapshotFile)
	if err != nil {
		return nil, fmt.Errorf("read revert snapshot: %w", err)
	}
	if !fi.Exists {
		return nil, remotedesktop.ErrRevertSnapshotMissing
	}
	var snap remotedesktop.RevertSnapshot
	if err := json.Unmarshal(fi.Data, &snap); err != nil {
		return nil, fmt.Errorf("decode revert snapshot: %w", err)
	}
	return &snap, nil
}

func mapRemoteDesktopError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, remotedesktop.ErrInvalidConfig),
		errors.Is(err, remotedesktop.ErrVirtualRequiresHeadless),
		errors.Is(err, remotedesktop.ErrVirtualUnsupportedOnMacOS),
		errors.Is(err, remotedesktop.ErrUnsupportedPlatform):
		return NewRefusal(ruleRemoteDesktopConfig, err)
	case errors.Is(err, remotedesktop.ErrRevertSnapshotMissing),
		errors.Is(err, remotedesktop.ErrRevertDigestMismatch),
		errors.Is(err, remotedesktop.ErrInterveningEdit):
		return NewRefusal(ruleRemoteDesktopRevert, err)
	case errors.Is(err, engine.ErrRootApprovalRequired):
		return NewError(ClassPersonMustAct, err)
	default:
		return &Error{Class: ClassFailed, Err: err}
	}
}

func writeRemoteDesktopPlanPlain(w io.Writer, detail remotedesktop.PlanDetail, previewApply bool) error {
	var lines []string
	if previewApply {
		lines = append(lines, "PREVIEW (pass --apply to make changes)")
	}
	lines = append(lines, strings.TrimRight(detail.Text, "\n"))
	lines = append(lines, fmt.Sprintf("  Plan ID: %s", detail.Plan.ID))
	lines = append(lines, fmt.Sprintf("  Digest:  %s", detail.Plan.Digest))
	lines = append(lines, fmt.Sprintf("  Changes: %d", len(detail.Plan.Changes)))
	for _, ch := range detail.Plan.Changes {
		lines = append(lines, fmt.Sprintf("    - %s %s (risk=%s)", ch.Action, ch.Target, ch.Risk))
	}
	if _, err := io.WriteString(w, strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write remote-desktop plan output: %w", err)
	}
	return nil
}

func writeRemoteDesktopApplyPlain(w io.Writer, detail remotedesktop.PlanDetail, plan contract.Plan, rep remotedesktop.VerifyReport) error {
	lines := []string{
		fmt.Sprintf("APPLIED %s (plan=%s digest=%s outcome=%s)", plan.Unit, plan.ID, plan.Digest, rep.Result.Outcome),
	}
	for _, dc := range rep.Checks {
		lines = append(lines, fmt.Sprintf("  %s: ok=%t %s", dc.Result.Name, dc.Result.OK, dc.Result.Detail))
	}
	if rep.ActivationPending && detail.ActivationHandover != "" {
		lines = append(lines, "  HAND-OVER: run "+detail.ActivationHandover)
	}
	if _, err := io.WriteString(w, strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write remote-desktop apply output: %w", err)
	}
	return nil
}

func writeRemoteDesktopVerifyPlain(w io.Writer, rep remotedesktop.VerifyReport) error {
	lines := []string{
		fmt.Sprintf("Unit: %s (outcome=%s files_ok=%t activated=%t activation_pending=%t live_observed=%t)",
			rep.Result.Unit, rep.Result.Outcome, rep.FilesOK, rep.Activated, rep.ActivationPending, rep.LiveObserved),
	}
	for _, dc := range rep.Checks {
		lines = append(lines, fmt.Sprintf("  %s [%s]: ok=%t %s", dc.Result.Name, dc.Category, dc.Result.OK, dc.Result.Detail))
	}
	if _, err := io.WriteString(w, strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write remote-desktop verify output: %w", err)
	}
	return nil
}

func writeRemoteDesktopRevertPlain(w io.Writer, applied bool, digest contract.Digest, files []string) error {
	verb := "PREVIEW REVERT (pass --apply to restore files)"
	if applied {
		verb = "REVERTED"
	}
	lines := []string{
		fmt.Sprintf("%s %s (plan_digest=%s)", verb, contract.UnitRemoteDesktop, digest),
	}
	for _, f := range files {
		lines = append(lines, "  - restore "+f)
	}
	if _, err := io.WriteString(w, strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write remote-desktop revert output: %w", err)
	}
	return nil
}

func writeRemoteDesktopExplainPlain(w io.Writer, detail remotedesktop.PlanDetail) error {
	lines := []string{
		strings.TrimRight(detail.Text, "\n"),
		"  Sources:",
	}
	for _, s := range detail.Sources {
		lines = append(lines, fmt.Sprintf("    - %s (%s, verified %s)", s.URL, s.Purpose, s.LastVerified))
	}
	if _, err := io.WriteString(w, strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write remote-desktop explain output: %w", err)
	}
	return nil
}

type jsonEventSink struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *jsonEventSink) Deliver(e contract.Event) {
	if s.w == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(struct {
		SchemaVersion int `json:"schema_version"`
		contract.Event
	}{
		SchemaVersion: rdSchemaVersion,
		Event:         e,
	})
	if err != nil {
		return
	}
	_, _ = s.w.Write(append(raw, '\n'))
}

// cliRevertUnit runs remotedesktop.Unit.Revert inside an engine transaction so
// backups, journal locking and containment cover the revert cleanly.
type cliRevertUnit struct {
	inner   *remotedesktop.Unit
	opts    Options
	inputs  contract.Inputs
	receipt contract.Receipt
	files   []string
}

func newCLIRevertUnit(u *remotedesktop.Unit, opts Options, inputs contract.Inputs, snap *remotedesktop.RevertSnapshot, files []string) *cliRevertUnit {
	return &cliRevertUnit{
		inner:  u,
		opts:   opts,
		inputs: inputs,
		receipt: contract.Receipt{
			RunID:      "cli-revert",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: snap.PlanDigest,
			Outcome:    contract.OutcomeVerified,
		},
		files: files,
	}
}

func (r *cliRevertUnit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	snap, err := readRemoteDesktopSnapshot(ctx, r.opts, r.inputs)
	if err != nil {
		return err
	}
	if snap.PlanDigest != r.receipt.PlanDigest {
		return fmt.Errorf("%w: snapshot digest changed since revert preview", remotedesktop.ErrRevertDigestMismatch)
	}
	files := make([]string, 0, len(snap.Files))
	for _, f := range snap.Files {
		files = append(files, f.Path)
	}
	if !slices.Equal(files, r.files) {
		return fmt.Errorf("%w: snapshot target list changed since revert preview", remotedesktop.ErrRevertDigestMismatch)
	}
	fresh, err := r.Plan(ctx, r.inputs)
	if err != nil {
		return err
	}
	if fresh.ID != p.ID || !slices.Equal(fresh.Changes, p.Changes) {
		return fmt.Errorf("%w: revert plan changed since preview", remotedesktop.ErrRevertDigestMismatch)
	}
	return nil
}

func (r *cliRevertUnit) ID() contract.UnitID { return r.inner.ID() }

func (r *cliRevertUnit) Describe(ctx context.Context) (contract.Description, error) {
	desc, err := r.inner.Describe(ctx)
	if err != nil {
		return contract.Description{}, fmt.Errorf("describe revert unit: %w", err)
	}
	return desc, nil
}

func (r *cliRevertUnit) Plan(_ context.Context, _ contract.Inputs) (contract.Plan, error) {
	changes := make([]contract.Change, 0, len(r.files))
	for _, f := range r.files {
		changes = append(changes, contract.Change{
			Target: f,
			Action: contract.ActionReplace,
			Risk:   contract.RiskMedium,
		})
	}
	return contract.Plan{
		ID:          "plan-remote-desktop-revert",
		Unit:        r.inner.ID(),
		Changes:     changes,
		NonDefaults: []contract.ConfigKey{},
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}, nil
}

func (r *cliRevertUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	if err := r.inner.Revert(ctx, tx, r.receipt); err != nil {
		return fmt.Errorf("revert %s: %w", r.inner.ID(), err)
	}
	return nil
}

func (r *cliRevertUnit) Verify(_ context.Context, _ contract.Plan) (contract.Result, error) {
	return contract.Result{
		Unit:    r.inner.ID(),
		Outcome: contract.OutcomeVerified,
		Checks:  []contract.CheckResult{},
	}, nil
}

func (r *cliRevertUnit) Revert(_ context.Context, _ contract.Tx, _ contract.Receipt) error {
	return nil
}

func (r *cliRevertUnit) Status(ctx context.Context) (contract.Status, error) {
	st, err := r.inner.Status(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", r.inner.ID(), err)
	}
	return st, nil
}
