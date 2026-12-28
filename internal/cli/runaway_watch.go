package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runawaywatch"
)

const (
	rwSchemaVersion = 1
	rwCopyDirName   = "launchd"
	rwForeignRule   = "foreign-file"
	// rwShownEntries bounds the plain list; --json on verify has all.
	rwShownEntries = 20
)

// RunawayWatchHooks lets tests run the runaway-watch commands on made-up
// folders and a made-up launchctl. A nil pointer on Options uses the real ones.
type RunawayWatchHooks struct {
	Home      string
	OS        string
	UID       *int
	Runner    platform.CommandRunner
	Pythons   []string
	Now       func() time.Time
	ReadyWait time.Duration
	Poll      time.Duration
}

type runawayWatchApplyDocument struct {
	SchemaVersion int                  `json:"schema_version"`
	Unit          contract.UnitID      `json:"unit"`
	Applied       bool                 `json:"applied"`
	Plan          unitPlanDocument     `json:"plan"`
	Report        *runawaywatch.Report `json:"report,omitempty"`
}

type runawayWatchReportDocument struct {
	SchemaVersion int                  `json:"schema_version"`
	Unit          contract.UnitID      `json:"unit"`
	Outcome       contract.Outcome     `json:"outcome"`
	Report        runawaywatch.Report  `json:"report"`
	Log           string               `json:"log"`
	Entries       []runawaywatch.Entry `json:"entries"`
	// UnreadableLines counts log lines this version does not understand.
	UnreadableLines int `json:"unreadable_lines"`
}

func wireRunawayWatchUnit(unitCmd *cobra.Command, opts Options, f *sharedFlags) {
	for _, c := range []struct {
		verb     contract.Verb
		short    string
		readOnly bool
		run      func(*cobra.Command, Options, *sharedFlags) error
	}{
		{contract.VerbPlan, "show the limits of the watch, what it can stop and what would change", true, runRunawayWatchPlan},
		{contract.VerbApply, "install the watch for memory and disk", false, runRunawayWatchApply},
		{contract.VerbVerify, "check that the watch runs now and after a sign-in", true, runRunawayWatchVerify},
		{contract.VerbRevert, "remove the watch", false, runRunawayWatchRevert},
		{contract.VerbStatus, "show whether the watch runs and what it stopped", true, runRunawayWatchStatus},
		{contract.VerbExplain, "explain the runaway-watch unit", true, runRunawayWatchExplain},
	} {
		unitCmd.AddCommand(&cobra.Command{
			Use:   c.verb.String(),
			Short: c.short,
			Args:  cobra.NoArgs,
			RunE: runE(func(cmd *cobra.Command, _ []string) error {
				if c.readOnly && f.apply {
					return NewRefusal(ruleReadOnlyVerb, fmt.Errorf("runaway-watch %s does not accept --apply", c.verb))
				}
				return c.run(cmd, opts, f)
			}),
		})
	}
}

func resolveRunawayWatch(ctx context.Context, opts Options, f *sharedFlags) (*runawaywatch.Unit, error) {
	cfg, err := readPlanningConfig(f.config)
	if err != nil {
		return nil, err
	}
	o := runawayWatchOptions(opts)
	o.Limits = runawaywatch.Limits{
		Role:            runawaywatch.Role(cfg.RunawayWatch.Role),
		ProgramMemory:   cfg.RunawayWatch.ProgramMemoryGiB,
		FreeMemoryFloor: cfg.RunawayWatch.FreeMemoryFloorGiB,
		FreeDiskFloor:   cfg.RunawayWatch.FreeDiskFloorGiB,
	}
	u, err := runawaywatch.New(ctx, o)
	return u, runawayWatchError(err)
}

// runawayWatchOptions are the options of this account without its limits.
func runawayWatchOptions(opts Options) runawaywatch.Options {
	home := ""
	if h := opts.RunawayWatch; h != nil && h.Home != "" {
		home = h.Home
	} else if sysHome, err := systemAccountHome(opts); err == nil {
		home = sysHome
	}
	stateDir, err := accountStateDir(opts, "", home, false)
	if err != nil {
		stateDir = planStateDir(opts)
	}
	o := runawaywatch.Options{
		Home: home, CopyDir: filepath.Join(stateDir, rwCopyDirName), HeavyJobsDir: filepath.Join(stateDir, heavyJobStateDir),
	}
	if h := opts.RunawayWatch; h != nil {
		o.OS, o.UID, o.Runner, o.Pythons = h.OS, h.UID, h.Runner, h.Pythons
		o.Now, o.ReadyWait, o.Poll = h.Now, h.ReadyWait, h.Poll
	}
	if o.Home != "" {
		if resolved, rerr := filepath.EvalSymlinks(o.Home); rerr == nil {
			o.Home = resolved
		}
	}
	return o
}

// runawayWatchError gives an error of the unit or the engine its exit code.
func runawayWatchError(err error) error {
	var known *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &known):
		return err
	case errors.Is(err, runawaywatch.ErrConfig):
		return NewError(ClassUsage, err)
	case errors.Is(err, runawaywatch.ErrBlocked):
		return NewError(ClassPersonMustAct, err)
	case errors.Is(err, runawaywatch.ErrForeign):
		return NewRefusal(rwForeignRule, err)
	case errors.Is(err, platform.ErrUnsupported):
		return NewRefusal(ruleSupportedPlatform, err)
	case errors.Is(err, runawaywatch.ErrDrift), errors.Is(err, runawaywatch.ErrEdited):
		return NewError(ClassDrift, err)
	default:
		return rootStepError(err)
	}
}

// runawayWatchJournal is the journal of this part alone, as for every other
// part.
func runawayWatchJournal(opts Options, p contract.StateProvider) (recoveryJournal, error) {
	home := ""
	if h := opts.RunawayWatch; h != nil && h.Home != "" {
		home = h.Home
	} else {
		var herr error
		home, herr = systemAccountHome(opts)
		if herr != nil {
			return recoveryJournal{}, herr
		}
	}
	_, hostLock, stateDir, err := ensureAgentPlacementStatePaths(opts, home)
	if err != nil {
		return recoveryJournal{}, err
	}
	// A restore may have to write a copy of the start file here.
	if err := os.MkdirAll(filepath.Join(stateDir, rwCopyDirName), 0o700); err != nil {
		return recoveryJournal{}, fmt.Errorf("create the state folder: %w", err)
	}
	return recoveryJournal{
		unit: contract.UnitRunawayWatch, dir: partJournalDir(stateDir, contract.UnitRunawayWatch),
		hostLock: hostLock, stateDir: stateDir,
		providers: map[contract.StateProviderName]contract.StateProvider{p.Name(): p},
	}, nil
}

func formatRunawayWatchChanges(u *runawaywatch.Unit, p contract.Plan) string {
	var b strings.Builder
	b.WriteString("Changes:\n")
	for _, ch := range p.Changes {
		if ch.Action != contract.ActionNone {
			b.WriteString("  " + u.ChangeText(ch) + "\n")
		}
	}
	if !planChanges(p) {
		b.WriteString("  none\n")
	}
	return b.String()
}

func formatRunawayWatchPlan(u *runawaywatch.Unit, p contract.Plan) string {
	var b strings.Builder
	b.WriteString("The watch looks at the programs of this account every 3 seconds, stops a runaway one and writes down what it did.\n")
	b.WriteString(u.LimitsText())
	for _, w := range u.Warnings() {
		b.WriteString("Warning: " + w + "\n")
	}
	if len(p.BlockedBy) > 0 {
		b.WriteString("A person has to do this first:\n")
		for _, line := range p.BlockedBy {
			b.WriteString("  " + line + "\n")
		}
	}
	if len(p.Changes) > 0 {
		b.WriteString(formatRunawayWatchChanges(u, p))
	}
	return b.String()
}

func writeRunawayWatch(cmd *cobra.Command, f *sharedFlags, doc any, text string) error {
	if err := configRenderer(cmd, f.json).WriteResult(doc, strings.TrimSuffix(text, "\n")); err != nil {
		return fmt.Errorf("write runaway-watch result: %w", err)
	}
	return nil
}

func runRunawayWatchPlan(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	u, err := resolveRunawayWatch(cmd.Context(), opts, f)
	if err != nil {
		return err
	}
	p, err := u.Plan(cmd.Context(), contract.Inputs{})
	if err != nil {
		return runawayWatchError(err)
	}
	doc, err := makeUnitPlanDocument(p)
	if err != nil {
		return err
	}
	return writeRunawayWatch(cmd, f, doc, formatRunawayWatchPlan(u, p))
}

// changeRunawayWatch runs step, an install or a removal, through the engine. A
// step without changes writes nothing.
func changeRunawayWatch(ctx context.Context, opts Options, u *runawaywatch.Unit, step contract.Unit) (p contract.Plan, err error) {
	j, err := runawayWatchJournal(opts, u.Provider())
	if err != nil {
		return p, err
	}
	failed := func(err error) error { return runawayWatchError(partChangeError(j, err)) }
	eng, err := newUserEngine(ctx, opts, j)
	if err != nil {
		return p, err
	}
	if err := refuseInterrupted(ctx, opts, j); err != nil {
		return p, err
	}
	if p, err = eng.Plan(ctx, step, contract.Inputs{}); err != nil {
		return p, failed(err)
	}
	if len(p.BlockedBy) > 0 {
		return p, NewError(ClassPersonMustAct, fmt.Errorf("%w: %s", runawaywatch.ErrBlocked, strings.Join(p.BlockedBy, " ")))
	}
	if !planChanges(p) {
		return p, nil
	}
	if err := eng.RecordAccountBaseline(ctx, step); err != nil {
		return p, failed(err)
	}
	return p, failed(eng.Apply(ctx, step, p))
}

func runRunawayWatchApply(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	u, err := resolveRunawayWatch(cmd.Context(), opts, f)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	res := runawayWatchApplyDocument{SchemaVersion: rwSchemaVersion, Unit: contract.UnitRunawayWatch}
	if !f.apply {
		p, err := u.Plan(ctx, contract.Inputs{})
		if err != nil {
			return runawayWatchError(err)
		}
		if res.Plan, err = makeUnitPlanDocument(p); err != nil {
			return err
		}
		return writeRunawayWatch(cmd, f, res, formatRunawayWatchPlan(u, p)+apPreviewNotice)
	}
	p, err := changeRunawayWatch(ctx, opts, u, u)
	if err != nil {
		return err
	}
	if res.Plan, err = makeUnitPlanDocument(p); err != nil {
		return err
	}
	rep, err := u.Check(ctx)
	if err != nil {
		return runawayWatchError(err)
	}
	res.Applied, res.Report = planChanges(p), &rep
	text := "Nothing to change.\n"
	if res.Applied {
		text = "The watch is installed.\n" + formatRunawayWatchChanges(u, p)
	}
	if !rep.Healthy() {
		if res.Applied {
			text = "The watch was installed, but its check failed.\n" + formatRunawayWatchChanges(u, p)
		} else {
			text = "Nothing to change, but the watch check failed.\n"
		}
	}
	if err := writeRunawayWatch(cmd, f, res, text+formatRunawayWatchChecks(rep)+
		"To see what it stopped, run: wskit runaway-watch status\nTo remove it, run: wskit runaway-watch revert --apply"); err != nil {
		return err
	}
	if !rep.Healthy() {
		return NewError(ClassFailed, errResultReported)
	}
	return nil
}

func formatRunawayWatchChecks(rep runawaywatch.Report) string {
	var b strings.Builder
	for _, c := range rep.Checks {
		label := statusLabelPass
		if !c.OK {
			label = statusLabelFail
		}
		b.WriteString(label + " " + c.Detail + "\n")
	}
	return b.String()
}

func runRunawayWatchRevert(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	u, err := resolveRunawayWatch(cmd.Context(), opts, f)
	if err != nil {
		return err
	}
	removal := runawaywatch.Removal{Unit: u}
	var p contract.Plan
	if f.apply {
		p, err = changeRunawayWatch(cmd.Context(), opts, u, removal)
	} else {
		p, err = removal.Plan(cmd.Context(), contract.Inputs{})
		err = runawayWatchError(err)
	}
	if err != nil {
		return err
	}
	res := runawayWatchApplyDocument{SchemaVersion: rwSchemaVersion, Unit: contract.UnitRunawayWatch, Applied: f.apply && planChanges(p)}
	if res.Plan, err = makeUnitPlanDocument(p); err != nil {
		return err
	}
	kept := "The log of stopped programs stays: " + u.LogPath() + "\n"
	text := ""
	switch {
	case !planChanges(p):
		text += "The watch is not installed; there is nothing to remove.\n"
	case f.apply:
		text += "The watch is removed.\n" + formatRunawayWatchChanges(u, p) + kept
	default:
		text += formatRunawayWatchChanges(u, p) + kept + apRevertPreview
	}
	return writeRunawayWatch(cmd, f, res, text)
}

func runRunawayWatchVerify(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	u, err := resolveRunawayWatch(cmd.Context(), opts, f)
	if err != nil {
		return err
	}
	rep, err := u.Check(cmd.Context())
	if err != nil {
		return runawayWatchError(err)
	}
	entries, unreadable, err := u.Entries()
	if err != nil {
		return runawayWatchError(err)
	}
	if entries == nil {
		entries = []runawaywatch.Entry{}
	}
	doc := runawayWatchReportDocument{
		SchemaVersion: rwSchemaVersion, Unit: contract.UnitRunawayWatch, Outcome: rep.Result().Outcome,
		Report: rep, Log: u.LogPath(), Entries: entries, UnreadableLines: unreadable,
	}
	if err := writeRunawayWatch(cmd, f, doc, formatRunawayWatchChecks(rep)); err != nil {
		return err
	}
	if !rep.Healthy() {
		return NewError(ClassDrift, errResultReported)
	}
	return nil
}

func runRunawayWatchStatus(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	u, err := resolveRunawayWatch(cmd.Context(), opts, f)
	if err != nil {
		return err
	}
	if f.json {
		st, err := u.Status(cmd.Context())
		if err != nil {
			return runawayWatchError(err)
		}
		return writeRunawayWatch(cmd, f, unitStatusDocument{
			SchemaVersion: rwSchemaVersion, Unit: st.Unit, Applied: st.Applied, Drift: st.Drift,
		}, "")
	}
	rep, err := u.Check(cmd.Context())
	if err != nil {
		return runawayWatchError(err)
	}
	entries, unreadable, err := u.Entries()
	if err != nil {
		return runawayWatchError(err)
	}
	return writeRunawayWatch(cmd, f, nil, formatRunawayWatchStatus(u, rep, entries, unreadable))
}

func formatRunawayWatchStatus(u *runawaywatch.Unit, rep runawaywatch.Report, entries []runawaywatch.Entry, unreadable int) string {
	var b strings.Builder
	for _, c := range rep.Checks {
		b.WriteString(c.Detail + "\n")
	}
	floor := strconv.FormatFloat(rep.DiskFloorGiB, 'f', -1, 64) + " GiB"
	if rep.FreeDiskGiB != nil {
		b.WriteString("Free disk space: " + strconv.FormatFloat(*rep.FreeDiskGiB, 'f', 1, 64) + " GiB. The floor is " + floor + ".\n")
		if *rep.FreeDiskGiB < rep.DiskFloorGiB {
			b.WriteString("Warning: free disk space is below the floor. Delete what you do not need; the watch never deletes anything.\n")
		}
	}
	b.WriteString("\n")
	shown := entries[:min(len(entries), rwShownEntries)]
	switch {
	case len(entries) == 0:
		b.WriteString("The watch has stopped nothing and written no warning so far.\n")
	case len(shown) < len(entries):
		b.WriteString("Last " + strconv.Itoa(len(shown)) + " of " + strconv.Itoa(len(entries)) + " log entries, newest first:\n")
	default:
		b.WriteString("Log entries, newest first:\n")
	}
	for _, e := range shown {
		b.WriteString("  " + e.Text() + "\n")
	}
	if unreadable > 0 {
		b.WriteString(strconv.Itoa(unreadable) + " log lines could not be read.\n")
	}
	b.WriteString("Log file: " + u.LogPath() + "\n")
	return b.String()
}

func runRunawayWatchExplain(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	u, err := resolveRunawayWatch(cmd.Context(), opts, f)
	if err != nil {
		return err
	}
	settings := u.Settings()
	options := make([]string, 0, len(settings))
	defaults := make(map[string]string, len(settings))
	for _, s := range settings {
		options = append(options, string(s.Key)+"="+s.Value)
		defaults[string(s.Key)] = s.Value
	}
	raw, err := json.Marshal(defaults)
	if err != nil {
		return fmt.Errorf("encode runaway-watch limits: %w", err)
	}
	doc := contract.Explain{
		SchemaVersion: rwSchemaVersion,
		Subject:       contract.UnitRunawayWatch.String(),
		What:          "Installs a watch in this account that stops a runaway build, test or tool program, warns when the disk gets full, and writes down what it did.",
		Why:           "macOS has no memory limit for a group of programs, so one runaway program can make a Mac that runs agents all day unusable.",
		Options:       options,
		Default:       raw,
		Risk:          string(contract.RiskMedium),
		Undo:          "wskit runaway-watch revert --apply stops the watch and removes its files. The log of stopped programs stays.",
		ManualEquivalent: "Copy scripts/agent-runaway-watchdog.py into the account, fill in config/launchd/agent-runaway-watchdog.plist.tmpl " +
			"as ~/Library/LaunchAgents/" + runawaywatch.Label + ".plist, and load it with launchctl bootstrap.",
		Sources: []contract.ExplainSource{},
	}
	text := doc.What + "\n" + doc.Why + "\n" + u.LimitsText() + "Undo: " + doc.Undo + "\nBy hand: " + doc.ManualEquivalent
	return writeRunawayWatch(cmd, f, doc, text)
}
