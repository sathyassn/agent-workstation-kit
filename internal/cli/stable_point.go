package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/asaccount"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/units/auditagent"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
)

const (
	cmdMarkStable = "mark-stable"
	ruleNotStable = "not-stable"
	// agentCheckLimit is more than the four parts of the check may take together.
	agentCheckLimit = 2 * time.Minute
	// maxForeignText is how much of a text from another account a person sees.
	maxForeignText = 400
)

// StablePointHost is what mark-stable needs from the machine. All of it is called only
// with administrator rights.
type StablePointHost struct {
	// Ready refuses while a change of an administrator part is open. It creates nothing.
	Ready func(ctx context.Context) error
	// Open opens the journal of the administrator parts.
	Open func(ctx context.Context) (*engine.Engine, error)
	// OpenToRead is Open for a command that changes nothing. It returns nil where no
	// administrator part has run yet.
	OpenToRead func(ctx context.Context) (*engine.Engine, error)
	// Machine tells this machine from another one.
	Machine func(ctx context.Context) (contract.Digest, error)
	// State reads the state of the machine that a point describes.
	State func(ctx context.Context) (contract.StateView, error)
	// Release is the file of the release that runs now.
	Release string
	// AgentAccount returns the name of the account in which the agents work. config is
	// the value of --config, or empty.
	AgentAccount func(ctx context.Context, config string) (string, error)
	// Ask runs a program as an account and returns what it says.
	Ask func(ctx context.Context, account string, argv ...string) (asaccount.Answer, error)
}

// StablePointHost connects mark-stable to the shared path of the administrator parts.
func (r RootParts) StablePointHost(
	state func(context.Context) (contract.StateView, error), machine func(context.Context) (contract.Digest, error), release string,
) *StablePointHost {
	return &StablePointHost{
		Ready: r.noOpenChange,
		Open:  func(ctx context.Context) (*engine.Engine, error) { return r.open(ctx, nil) },
		OpenToRead: func(ctx context.Context) (*engine.Engine, error) {
			eng, _, err := r.openToRead(ctx, nil)
			return eng, err
		},
		Machine: machine,
		State:   state,
		Release: release,
		AgentAccount: func(ctx context.Context, config string) (string, error) {
			return agentAccountOfPlan(ctx, config, planner.Selectors{})
		},
		Ask: askAccount,
	}
}

// noOpenChange refuses while the safety timer guards a change, and while a run of an
// administrator part is open. On a fresh machine there is none.
func (r RootParts) noOpenChange(ctx context.Context) error {
	if _, fresh, err := r.openToRead(ctx, nil); fresh || err != nil {
		return err
	}
	if r.TimerToRead != nil {
		r.Timer = r.TimerToRead
	}
	if err := r.timer(ctx, func(t *safetytimer.Timer) error { return t.RefuseWhileActive(ctx) }); err != nil {
		return err
	}
	if open := r.OpenRun(ctx, nil); open != "" {
		return NewError(ClassRecovery, errors.New(open))
	}
	return nil
}

func askAccount(ctx context.Context, name string, argv ...string) (asaccount.Answer, error) {
	a, err := asaccount.Lookup(name)
	if err != nil {
		return asaccount.Answer{}, err //nolint:wrapcheck // the caller names the account
	}
	return asaccount.Run(ctx, a, argv...) //nolint:wrapcheck // the caller names the account
}

// agentAccountOfPlan takes the name from the plan, as the part accounts does. sel names
// another machine only in tests.
func agentAccountOfPlan(ctx context.Context, config string, sel planner.Selectors) (string, error) {
	p, err := planPart(ctx, config, contract.UnitAuditAgent, sel)
	if err != nil {
		return "", err
	}
	if _, err := p.admitted(); err != nil {
		return "", err
	}
	name := p.accounts[keyAgent]
	if name == "" {
		return "", NewError(ClassUsage, fmt.Errorf("%w: nothing names the account of the agents. Write it under [accounts] in a file, "+
			"as agent, or as setup when one account does everything, and give the file with --%s", ErrUsage, flagConfig))
	}
	return name, nil
}

// stableDocument says what the mark stands for.
type stableDocument struct {
	SchemaVersion int    `json:"schema_version"`
	Marked        bool   `json:"marked"`
	AgentAccount  string `json:"agent_account"`
	// AgentRun is the apply of audit-agent that the point names.
	AgentRun contract.RunID `json:"agent_run"`
	// InPlace are the parts of the administrator, and AgentParts those for which the
	// account of the agents answered.
	InPlace    []contract.UnitID `json:"in_place"`
	AgentParts []contract.UnitID `json:"agent_parts"`
	NotApplied []contract.UnitID `json:"not_applied"`
	// NotAsked are the parts of accounts that nobody asked.
	NotAsked     []contract.UnitID    `json:"not_asked"`
	Hints        []string             `json:"hints"`
	ApplyCommand string               `json:"apply_command,omitempty"`
	Point        *engine.RestorePoint `json:"point,omitempty"`
}

func newMarkStableCommand(opts Options, f *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   cmdMarkStable,
		Short: "Mark the present state as stable (a person runs it as administrator)",
		Long: cmdMarkStable + " records a restore point and marks it as stable. A person runs it as administrator, with the staged program:\n\n" +
			"  " + markStableCommand("") + "\n\n" +
			"It first asks everything live. `" + programName + " " + contract.VerbDoctor.String() + "` must find nothing wrong with the parts of the administrator, and `" +
			programName + " " + contract.UnitAuditAgent.String() + " " + contract.VerbVerify.String() + "` must pass in the account of the agents. " +
			"The administrator's program starts that check as the account. The record that the account keeps does not count, and neither does a missing or unreadable answer.\n\n" +
			"Without --" + flagApply + " it only shows what it found. With --" + flagApply + " it asks everything again and then writes the point. " +
			"It changes no part and no account. If anything is not in place, it writes nothing and says why (exit 2).\n\n" +
			"--" + flagConfig + " names the file with the account of the agents, agent under [accounts].\n\n" +
			"`" + programName + " " + contract.VerbRevert.String() + " --" + flagTo + " " + string(engine.PointStable) + "` lists the way back to the newest mark.",
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error { return markStable(cmd, opts, f) }),
	}
}

// markStableCommand is the command that an administrator types.
func markStableCommand(config string, more ...string) string {
	args := []string{"sudo " + stagedExecutable, cmdRestorePoints, cmdMarkStable}
	if config != "" {
		if path, err := filepath.Abs(config); err == nil {
			config = path
		}
		args = append(args, "--"+flagConfig, "'"+strings.ReplaceAll(config, "'", `'\''`)+"'")
	}
	return strings.Join(append(args, more...), " ")
}

func markStable(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	ctx, host := cmd.Context(), opts.StablePoint
	switch {
	case opts.effectiveUID() != 0:
		return NewError(ClassPersonMustAct, fmt.Errorf("this needs an administrator; nothing was marked. Start with the preview: %s", markStableCommand(f.config)))
	case f.approvePlan != "":
		return NewError(ClassUsage, fmt.Errorf("%w: %s takes no --%s, because it asks everything again before it writes", ErrUsage, cmdMarkStable, flagApprovePlan))
	case host == nil:
		return NewError(ClassNotImplemented, fmt.Errorf("%s on this system: %w", cmdMarkStable, ErrNotImplemented))
	}
	account, err := host.AgentAccount(ctx, f.config)
	if err != nil {
		return err
	}
	var doc stableDocument
	// With --apply all of this runs under the host lock, so no change starts between
	// the question and the write.
	look := func(ctx context.Context, spec *engine.PointSpec) (err error) {
		if err := host.Ready(ctx); err != nil {
			return err
		}
		if doc, err = lookForStable(ctx, opts, account); err != nil {
			return err
		}
		if spec.Options, err = rememberedOptions(opts.MachineParts, doc.InPlace); err != nil {
			return NewError(ClassFailed, fmt.Errorf("no point was marked as stable, because the options of a part could not be read: %w", err))
		}
		state, err := host.State(ctx)
		if err == nil {
			spec.Machine, err = host.Machine(ctx)
		}
		if err != nil {
			return NewError(ClassFailed, fmt.Errorf("no point was marked as stable, because the state of the machine could not be read: %w", err))
		}
		spec.State = &state
		spec.AccountRefs = []engine.CrossAccountRef{{Account: account, Scope: contract.ScopeUser, Receipts: []contract.RunID{doc.AgentRun}}}
		return nil
	}
	if !f.apply {
		if err := look(ctx, &engine.PointSpec{}); err != nil {
			return err
		}
		doc.ApplyCommand = markStableCommand(f.config, "--"+flagApply)
		return writeStable(cmd, f, doc)
	}
	eng, err := host.Open(ctx)
	if err != nil {
		return err
	}
	if eng == nil {
		return NewError(ClassPersonMustAct, errors.New("the journal opens only for an administrator; nothing was marked"))
	}
	point, err := eng.RecordPoint(ctx, engine.PointSpec{
		Stage: contract.StageAuditAgent, Stable: true, KitVersion: opts.Version, ReleaseBinary: host.Release, Prepare: look,
	})
	if err != nil {
		return underLockError(err)
	}
	doc.Marked, doc.Point = true, &point
	return writeStable(cmd, f, doc)
}

// underLockError is engineCLIError for a command that also hears the safety timer
// under the host lock.
func underLockError(err error) error {
	if errors.Is(err, guard.ErrActive) {
		return keepClass(err)
	}
	return engineCLIError(err)
}

// rememberedOptions are the options of the last apply of each part. After a later apply
// or an undo, nothing else knows them.
func rememberedOptions(parts map[contract.UnitID]RootPart, ids []contract.UnitID) (map[contract.UnitID]map[contract.ConfigKey]string, error) {
	out := map[contract.UnitID]map[contract.ConfigKey]string{}
	for _, id := range ids {
		part, ok := parts[id]
		if !ok || part.Remembered == nil {
			continue
		}
		u, err := part.New()
		if err != nil {
			return nil, err
		}
		options, err := part.Remembered(u)
		if err != nil {
			return nil, err
		}
		if options != nil {
			out[id] = options
		}
	}
	return out, nil
}

// publishPoints makes the list for every account agree with the journal of the
// administrator, after a mark that was cut off between the two.
func publishPoints(ctx context.Context, host *StablePointHost) error {
	eng, err := host.OpenToRead(ctx)
	if err != nil || eng == nil {
		return err
	}
	return engineCLIError(eng.PublishPoints(ctx))
}

// lookForStable asks the parts of the administrator and the account of the agents. It
// changes nothing. When anything is not in place, the error names all of it.
func lookForStable(ctx context.Context, opts Options, account string) (stableDocument, error) {
	doc := stableDocument{
		SchemaVersion: rootReportSchemaVersion, AgentAccount: account,
		InPlace: []contract.UnitID{}, AgentParts: []contract.UnitID{}, NotApplied: []contract.UnitID{}, NotAsked: []contract.UnitID{}, Hints: []string{},
	}
	h, err := readHealth(ctx, opts)
	if err != nil {
		return doc, err
	}
	reasons := doc.machine(h)
	reasons = append(reasons, doc.agent(ctx, opts.StablePoint.Ask)...)
	if len(reasons) == 0 {
		// The account can take minutes to answer. No lock keeps a hand away from the
		// files in that time, so the machine is asked once more.
		if h, err = readHealth(ctx, opts); err != nil {
			return doc, err
		}
		var later stableDocument
		reasons = later.machine(h)
		doc.InPlace, doc.NotApplied = orEmpty(later.InPlace), orEmpty(later.NotApplied)
	}
	if err := ctx.Err(); err != nil {
		return doc, NewError(ClassCancelled, fmt.Errorf("no point was marked as stable: %w", err))
	}
	if len(reasons) > 0 {
		return doc, NewRefusal(ruleNotStable, fmt.Errorf("no point was marked as stable. %s", strings.Join(reasons, ". ")))
	}
	return doc, nil
}

// machine takes what the health check says to an administrator, and returns what is
// not in place. A part of an account is no fault here: its account answers for it.
func (d *stableDocument) machine(h doctor.Health) (reasons []string) {
	for _, c := range h.Checks {
		switch c.State {
		case doctor.CheckOK, doctor.CheckSkipped:
		case doctor.CheckWarns:
			d.Hints = append(d.Hints, string(c.Name)+": "+c.Detail)
		default:
			reasons = append(reasons, fmt.Sprintf("The check %s is %s: %s", c.Name, c.State, c.Detail))
		}
	}
	for _, p := range h.Parts {
		switch p.State {
		case health.InPlace:
			d.InPlace = append(d.InPlace, p.Unit)
		case health.NotApplied:
			d.NotApplied = append(d.NotApplied, p.Unit)
		case health.NeedsOtherAccount:
			d.NotAsked = append(d.NotAsked, p.Unit)
		case health.NotAvailable:
		default:
			reasons = append(reasons, fmt.Sprintf("%s is %s: %s", p.Unit, p.State, strings.Join(p.Findings, "; ")))
		}
	}
	if len(reasons) > 0 {
		reasons[len(reasons)-1] += ". See `sudo " + stagedExecutable + " " + contract.VerbDoctor.String() + "`"
	}
	if !slices.Contains(d.InPlace, contract.UnitBaseline) {
		reasons = append(reasons, "The baseline is not in place, and every point needs it. Start with: "+rootCommand(contract.UnitBaseline, contract.VerbApply))
	}
	return reasons
}

// agent asks the account of the agents for its check, and returns what is not in place.
// An answer that is missing or that cannot be read is a reason too.
func (d *stableDocument) agent(ctx context.Context, ask func(context.Context, string, ...string) (asaccount.Answer, error)) []string {
	verify := []string{contract.UnitAuditAgent.String(), contract.VerbVerify.String()}
	ctx, cancel := context.WithTimeout(ctx, agentCheckLimit)
	defer cancel()
	who := "The check of the account " + d.AgentAccount
	a, err := ask(ctx, d.AgentAccount, append(append([]string{stagedExecutable}, verify...), "--json")...)
	if err != nil {
		return []string{who + " did not answer: " + foreignText(err.Error())}
	}
	var wire unitVerifyWire
	if err := json.Unmarshal(a.Stdout, &wire); err != nil || wire.SchemaVersion != unitSchemaVersion || wire.Unit != contract.UnitAuditAgent {
		said := a.Stderr
		var refused contract.CLIError
		if json.Unmarshal(a.Stdout, &refused) == nil && refused.Message != "" {
			said = refused.Message
		}
		if said = foreignText(said); said != "" {
			said = ": " + said
		}
		return []string{fmt.Sprintf("%s ended with status %d and without an answer that can be read%s", who, a.ExitCode, said)}
	}
	var wrong []string
	compared := false
	for _, c := range wire.Checks {
		switch {
		case !c.OK:
			wrong = append(wrong, foreignText(c.Detail))
		case c.Name == auditagent.CheckLastApply:
			compared = true
		case c.Name == auditagent.CheckNotChecked:
			d.Hints = append(d.Hints, foreignText(c.Detail))
		default:
			// Only a name that this program knows as a part of an account counts.
			if i := slices.Index(d.NotAsked, contract.UnitID(c.Name)); i >= 0 {
				d.AgentParts = append(d.AgentParts, d.NotAsked[i])
				d.NotAsked = slices.Delete(d.NotAsked, i, i+1)
			}
		}
	}
	switch {
	case len(wrong) > 0:
		return []string{who + " finds: " + strings.Join(wrong, "; ")}
	case a.ExitCode != int(contract.ExitDone) || wire.Outcome != contract.OutcomeVerified:
		return []string{fmt.Sprintf("%s ended with status %d and the result %q", who, a.ExitCode, foreignText(string(wire.Outcome)))}
	case !compared || platform.ValidateRunID(wire.LastRun) != nil:
		return []string{who + " names no apply. Run `" + programName + " " + contract.UnitAuditAgent.String() + " " + contract.VerbApply.String() + "` as that account"}
	case len(d.AgentParts) == 0:
		return []string{who + " names no part that it asked"}
	}
	d.NotAsked = slices.DeleteFunc(d.NotAsked, func(id contract.UnitID) bool { return id == contract.UnitAuditAgent })
	d.AgentRun = wire.LastRun
	return nil
}

// foreignText puts a text of another account on one short line that cannot change what
// the terminal shows around it.
func foreignText(text string) string {
	runes := []rune(strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, redact.String(text))), " "))
	if len(runes) > maxForeignText {
		return string(runes[:maxForeignText]) + "…"
	}
	return string(runes)
}

func writeStable(cmd *cobra.Command, f *sharedFlags, doc stableDocument) error {
	var b strings.Builder
	if doc.Marked {
		b.WriteString("Marked " + string(doc.Point.ID) + " as stable.\n")
	} else {
		b.WriteString("Everything that the mark needs is in place.\n")
	}
	line := func(before string, ids []contract.UnitID) {
		if len(ids) == 0 {
			return
		}
		names := make([]string, len(ids))
		for i, id := range ids {
			names[i] = id.String()
		}
		b.WriteString("  " + before + strings.Join(names, ", ") + "\n")
	}
	line("In place, asked as administrator: ", doc.InPlace)
	line("In place, asked as "+doc.AgentAccount+": ", doc.AgentParts)
	line("Not applied, so the point says nothing about them: ", doc.NotApplied)
	line("Not asked, because each account checks its own parts with `"+programName+" "+contract.VerbDoctor.String()+"`: ", doc.NotAsked)
	for _, hint := range doc.Hints {
		b.WriteString("  Hint: " + hint + "\n")
	}
	if doc.Marked {
		b.WriteString("`" + programName + " " + cmdRestorePoints + "` lists it.\n")
	} else {
		b.WriteString("Nothing was written. To ask everything again and mark the point, run:\n  " + doc.ApplyCommand + "\n")
	}
	if err := configRenderer(cmd, f.json).WriteResult(doc, b.String()); err != nil {
		return fmt.Errorf("write the result of %s: %w", cmdMarkStable, err)
	}
	return nil
}
