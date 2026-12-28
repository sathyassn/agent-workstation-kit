package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	flagDone           = "done"
	setupSchemaVersion = 1
	// stepOtherAccounts is the name of the question about the parts that this
	// account cannot check.
	stepOtherAccounts = "other-accounts"
	// setupTries is how often a part comes again: once to close an interrupted run,
	// once to apply it, and once to see that nothing is left.
	setupTries = 3
	// portableMacNotice goes away when a portable Mac has passed the whole setup.
	portableMacNotice = `Not tested on a real portable Mac yet. What that means: docs/setup.md, "Portable Mac".`
)

// setupHooks replace the terminal and the account in tests.
type setupHooks struct {
	// ask returns what the person types.
	ask func(question string) (string, error)
	// account is the name of the account that runs the command.
	account string
	// sel names another machine.
	sel planner.Selectors
}

// setupPart is one part in the answer of setup.
type setupPart struct {
	health.Report
	Stage contract.Stage `json:"stage,omitempty"`
	// Account runs the part: root, or the name of an account.
	Account string `json:"account,omitempty"`
	// Changes are what an apply would change.
	Changes []string `json:"changes"`
	// Open says that something is left to do.
	Open bool `json:"open"`

	own     bool
	depends []contract.UnitID
	// nothingToDo says that this account found a machine part that has nothing to do here.
	// Then nothing of this account waits for what that part needs.
	nothingToDo bool
}

type setupDocument struct {
	SchemaVersion int `json:"schema_version"`
	// Applied says that the apply of at least one part succeeded in this run.
	Applied bool `json:"applied"`
	// Notices are what a person must know about this machine.
	Notices []string `json:"notices"`
	// Done says that no part of this account is open. A part that does not fit this
	// machine is not open, and its state says so.
	Done  bool        `json:"done"`
	Parts []setupPart `json:"parts"`
	// Steps are what a person does before the next parts.
	Steps []string `json:"steps"`
	// Next are the commands that go on, each with its account.
	Next []setupNext `json:"next"`
}

type setupNext struct {
	Account string `json:"account"`
	Command string `json:"command"`
}

// setupRun is one command. It keeps nothing on the disk: a part without a change
// is done, so the same command goes on after every stop.
type setupRun struct {
	cmd   *cobra.Command
	opts  Options
	flags *sharedFlags
	plan  planner.Plan
	// units are the parts that the person chose.
	units []contract.UnitID
	root  bool
	// done are the steps that the person has confirmed.
	done   map[string]bool
	health map[contract.UnitID]health.Part
	parts  map[contract.UnitID]*setupPart
	order  []contract.UnitID
	// notHere are the parts of this account that do not fit this machine.
	notHere []string
	// refused are the parts that the person chose and the plan left out, such as tools
	// when the file removes runtimes. Nothing was done for them.
	refused []contract.UnitID
	// absent are the parts that the person named and this system does not have, such as
	// indexing on Ubuntu. Nothing was done for them, and nothing needs to be.
	absent []contract.UnitID
	ask    func(question string) (string, error)
	doc    setupDocument
	// code is what the end of the command says about the parts so far.
	code contract.ExitCode
	// failed is the error that ends the command at once.
	failed error
}

func addSetupFlags(setup *cobra.Command) *[]string {
	return setup.Flags().StringArray(flagDone, nil, "say that a step of a person is done, by its name (repeatable)")
}

// setupSteps are the names that --done takes.
func setupSteps() []string {
	return []string{
		string(planner.GateRecovery), string(planner.GateAccess), string(planner.GateDisarm),
		string(planner.GateSession), stepOtherAccounts,
	}
}

func runSetup(cmd *cobra.Command, opts Options, f *sharedFlags, units []contract.UnitID, planFile string, done []string) error {
	if planFile != "" {
		// An exported plan has no options of the parts, so setup would silently use
		// others.
		return NewError(ClassUsage, fmt.Errorf("--%s works only with --%s %s. For every other part run its own command, such as: %s %s %s, or name your options with --%s",
			flagPlanFile, flagUnit, contract.UnitAgentPlacement, programName, contract.UnitShell, contract.VerbApply, flagConfig))
	}
	if f.approvePlan != "" {
		return NewError(ClassUsage, fmt.Errorf("--%s belongs to one part; name it with --%s", flagApprovePlan, flagUnit))
	}
	s := &setupRun{cmd: cmd, opts: opts, flags: f, units: units, root: opts.effectiveUID() == 0, done: map[string]bool{}}
	for _, name := range done {
		if !slices.Contains(setupSteps(), name) {
			return NewError(ClassUsage, fmt.Errorf("--%s %q is not known; want one of %s", flagDone, name, strings.Join(setupSteps(), ", ")))
		}
		s.done[name] = true
	}
	if f.config != "" { // the command for the other account must find the file too
		path, err := filepath.Abs(f.config)
		if err != nil {
			return fmt.Errorf("find the configuration: %w", err)
		}
		f.config = path
	}
	var err error
	if s.plan, err = setupPlan(cmd, opts, f, units); err != nil {
		return err
	}
	if len(units) == 1 {
		return s.onePart(units[0])
	}
	if err := s.collect(); err != nil {
		return err
	}
	if len(units) == 0 && s.hasOwnAccountWork() {
		if err := enforceAccountHome(cmd, opts, f.apply); err != nil {
			return err
		}
	}
	s.ask = s.asker()
	if err := s.notice(); err != nil {
		return err
	}
	switch {
	case !s.closeInterrupted():
	case f.apply:
		s.walk(s.apply)
	default:
		s.walk(s.preview)
	}
	return s.finish()
}

// setupPlan builds the plan of setup. With a single part it refuses that part when
// the planning configuration leaves it out, before anything changes; every way of
// setup with one part comes here first.
func setupPlan(cmd *cobra.Command, opts Options, f *sharedFlags, units []contract.UnitID) (planner.Plan, error) {
	cfg, err := readPlanningConfig(f.config)
	if err != nil {
		return planner.Plan{}, err
	}
	sel := planner.Selectors{}
	if opts.setup != nil {
		sel = opts.setup.sel
	}
	sel.Units, sel.Stage = units, f.stage.stage
	plan, err := planner.Build(cmd.Context(), cfg, sel)
	if err != nil {
		return planner.Plan{}, planningError(err)
	}
	if len(units) == 1 {
		for _, u := range plan.Units {
			if u.ID == units[0] && leftOut(u, units) {
				return planner.Plan{}, NewError(ClassUsage, fmt.Errorf("the plan leaves out %s, so setup does nothing for it: %s", u.ID, u.Reason))
			}
		}
	}
	return plan, nil
}

// setupNotice is a line of its own on standard error. With --json the answer comes
// only after the changes, and a person reads the notices before them.
type setupNotice struct {
	SchemaVersion int      `json:"schema_version"`
	Notices       []string `json:"notices"`
}

// notice says before the first change what a person must know about this machine.
// It asks nothing.
func (s *setupRun) notice() error {
	s.doc.Notices = []string{}
	if s.plan.Target.OS != platform.Darwin || s.plan.FormFactor != contract.FormFactorPortable {
		return nil
	}
	s.doc.Notices = append(s.doc.Notices, portableMacNotice)
	if !s.flags.json {
		s.say(portableMacNotice)
		return s.failed
	}
	if !s.flags.apply { // the answer has it, and nothing changes
		return nil
	}
	return noticeFirst(s.cmd, true)
}

// noticeFirst writes the notice on standard error, before the command does anything.
func noticeFirst(cmd *cobra.Command, asJSON bool) error {
	line := []byte(portableMacNotice)
	if asJSON {
		var err error
		if line, err = json.Marshal(setupNotice{SchemaVersion: setupSchemaVersion, Notices: []string{portableMacNotice}}); err != nil {
			return fmt.Errorf("write the notice: %w", err)
		}
	}
	if _, err := cmd.ErrOrStderr().Write(append(line, '\n')); err != nil {
		return fmt.Errorf("write the notice: %w", err)
	}
	return nil
}

// noticeOfOnePart is the notice of setup with a single --unit. The answer is the one
// of the part, so the notice does not stand in it.
func noticeOfOnePart(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	mac, factor := runtime.GOOS == platform.Darwin, contract.FormFactor("")
	if opts.setup != nil {
		mac, factor = strings.HasPrefix(opts.setup.sel.Platform, osMacOS), opts.setup.sel.FormFactor
	}
	if mac && factor == "" {
		factor = platform.DetectFormFactor(cmd.Context())
	}
	if !mac || factor != contract.FormFactorPortable {
		return nil
	}
	return noticeFirst(cmd, f.json)
}

// onePart does what the command of the part does.
func (s *setupRun) onePart(id contract.UnitID) error {
	args := []string{id.String(), contract.VerbApply.String()}
	if s.flags.apply {
		args = append(args, "--"+flagApply)
	}
	if s.flags.json {
		args = append(args, "--"+flagJSON)
	}
	err := s.runPart(s.cmd.OutOrStdout(), s.cmd.ErrOrStderr(), append(args, s.config(id)...)...)
	return reported(err)
}

// reported says that the command of a part has printed its error already.
func reported(err error) error {
	var e *Error
	if err == nil || !errors.As(err, &e) {
		return err
	}
	return &Error{Class: e.Class, Rule: e.Rule, Err: errResultReported}
}

// runPart runs a command of wskit as a person types it.
func (s *setupRun) runPart(out, errOut io.Writer, args ...string) error {
	opts := s.opts
	opts.Stdout, opts.Stderr = out, errOut
	return Execute(s.cmd.Context(), append(args, "--"+flagPlain), opts)
}

// config is --config for a part that takes options from it.
func (s *setupRun) config(id contract.UnitID) []string {
	if s.flags.config == "" {
		return nil
	}
	if part, shared := findAccountPart(id); shared && part.options == nil && !s.root {
		return nil
	}
	return []string{"--" + flagConfig, s.flags.config}
}

// collect puts the parts of the plan in their order and decides which of them
// belong to this command.
func (s *setupRun) collect() error {
	account := ""
	if s.opts.setup != nil {
		account = s.opts.setup.account
	} else if me, err := user.Current(); err == nil {
		account = me.Username
	} else {
		return fmt.Errorf("find the name of this account: %w", err)
	}
	s.health = map[contract.UnitID]health.Part{}
	for _, part := range healthParts(s.opts, s.plan.Target.OS) {
		s.health[part.ID()] = part
	}
	s.parts = map[contract.UnitID]*setupPart{}
	agent := s.plan.Accounts.Agent
	for _, unit := range s.plan.Units {
		p := &setupPart{Report: health.Report{Unit: unit.ID, State: health.NotAvailable, Findings: []string{}}, Changes: []string{}, depends: unit.Depends}
		if unit.Outcome != nil {
			p.Findings = []string{unit.Reason}
			s.parts[unit.ID] = p
			if leftOut(unit, s.units) {
				p.Open = true
				s.refused = append(s.refused, unit.ID)
			} else if slices.Contains(s.units, unit.ID) {
				s.absent = append(s.absent, unit.ID)
			}
			continue
		}
		if unit.Stage == nil || unit.Privilege == nil || unit.ID == contract.UnitDoctor { // doctor changes nothing
			continue
		}
		owner := s.plan.Accounts.Owner(*unit.Privilege)
		p.Stage, p.Account = *unit.Stage, owner
		forRoot := *unit.Privilege == contract.PrivilegeRoot
		// With separate accounts one of them is the account of the agents, and every
		// other person has the rest.
		p.own = forRoot == s.root && (forRoot || s.plan.Topology == contract.TopologySingle || (owner == agent) == (account == agent))
		s.parts[unit.ID] = p
	}
	return nil
}

// hasOwnAccountWork reports whether the built plan holds any active unit that
// belongs to this non-root account.
func (s *setupRun) hasOwnAccountWork() bool {
	if s.root {
		return false
	}
	for _, p := range s.parts {
		if p.own {
			return true
		}
	}
	return false
}

// leftOut says whether the person asked for u and the planning configuration leaves
// it out: the file removes it, or a part that it needs. A part that this system does
// not have is not left out in this sense; setup shows it as not available and it
// changes nothing. With a list of parts (asked), each part of it counts. With a stage
// or no choice the person asked for the parts of the preset: a part that the file
// removes is not asked, but one that needs such a part is, and nothing is in place
// for it. Every way to choose parts asks this one function.
func leftOut(u planner.Unit, asked []contract.UnitID) bool {
	switch {
	case u.Outcome == nil || *u.Outcome != contract.OutcomeSkipped:
		return false
	case !strings.HasSuffix(u.Reason, planner.ReasonRemoved):
		return false
	case len(asked) > 0:
		return slices.Contains(asked, u.ID)
	}
	return u.Reason != planner.ReasonRemoved
}

// walk goes through the phases of the plan. A gate comes before the first open
// part after it.
func (s *setupRun) walk(visit func(p *setupPart, gate *planner.Phase)) {
	var gate *planner.Phase
	for _, phase := range s.plan.Phases {
		if phase.Gate != nil {
			// The sign-ins of the agents hold no later part up.
			if gate = nil; phase.Outcome == nil && *phase.Gate != planner.GateSignIns {
				gate = &phase
			}
			continue
		}
		for _, id := range phase.Units {
			p, ok := s.parts[id]
			if err := s.cmd.Context().Err(); err != nil && s.failed == nil {
				s.failed = err
			}
			if !ok || s.failed != nil {
				continue
			}
			s.order = append(s.order, id)
			s.look(p)
			visit(p, gate)
		}
	}
}

// look finds out how a part is. It changes nothing.
func (s *setupRun) look(p *setupPart) {
	ctx := s.cmd.Context()
	stage, account, own, depends := p.Stage, p.Account, p.own, p.depends
	*p = setupPart{Report: health.Ask(ctx, s.health[p.Unit]), Stage: stage, Account: account, Changes: []string{}, own: own, depends: depends}
	if p.State == health.NotAvailable {
		return
	}
	if !own {
		s.lookFrom(p)
		return
	}
	changes, blocked, skip, err := s.changes(p.Unit)
	switch {
	case err != nil:
		p.State, p.Findings, p.Open = health.Unknown, []string{err.Error()}, true
		if stops(err) {
			s.failed = err
		}
		s.worse(ExitCodeFor(err))
	case skip != "":
		p.State, p.Findings = health.NotAvailable, []string{skip}
	case len(blocked) > 0:
		p.State, p.Findings, p.Open = health.WaitsForPerson, blocked, true
	default:
		p.Changes = changes
		p.Open = len(changes) > 0 || !slices.Contains([]health.State{health.InPlace, health.NotApplied}, p.State)
	}
}

// lookFrom says what this account knows about a part of another one. Every account
// may see that a part of the machine is there or not. An answer about a part of an
// account is always about the account that asks.
func (s *setupRun) lookFrom(p *setupPart) {
	machine := p.Account == contract.PrivilegeRoot.String()
	switch {
	case machine && p.State == health.InPlace:
		return
	case machine && p.State == health.NotApplied:
		// A machine part with nothing to do here writes no record, so it never becomes in
		// place. Its own plan, which needs no administrator, says so, as on the machine side.
		if reason, skipped := s.skipsHere(p.Unit); skipped {
			p.State, p.Findings, p.nothingToDo = health.NotAvailable, []string{reason}, true
			return
		}
	case machine && p.State != health.NotApplied:
		p.State, p.Findings = health.NeedsAdministrator, []string{}
	case !machine:
		p.State, p.Findings = health.NeedsOtherAccount, []string{}
	}
	p.Open = true
}

// skipsHere asks the plan of a machine part whether the part has nothing to do on this
// machine, and why. It is the plan that the machine side asks too (rootAnswer), with the same
// options, and it needs no administrator. Any error leaves the part open, as before.
func (s *setupRun) skipsHere(id contract.UnitID) (string, bool) {
	part, ok := s.opts.MachineParts[id]
	if !ok || part.New == nil || part.Inputs == nil {
		return "", false
	}
	u, err := part.New()
	if err != nil {
		return "", false
	}
	in, err := part.Inputs(s.cmd.Context(), s.flags.config)
	if err != nil {
		return "", false
	}
	p, err := u.Plan(s.cmd.Context(), in)
	if err != nil || p.Outcome == nil || *p.Outcome != contract.OutcomeSkipped {
		return "", false
	}
	return skipReason(p.BlockedBy), true
}

// skipReason is why a part does nothing on this machine, in the words of its plan.
func skipReason(blocked []string) string {
	return strings.Join(append(slices.Clone(blocked), "there is nothing to do here")[:max(1, len(blocked))], "; ")
}

// closeInterrupted closes an interrupted run of a machine part. It keeps every
// other part out, and only its own preview says how to close it. It says whether
// setup can go on.
func (s *setupRun) closeInterrupted() bool {
	if !s.root {
		return true
	}
	// Two parts with a preview mean that no run is open.
	var free contract.UnitID
	var kept error
	for _, id := range contract.AllUnitIDs() {
		if _, connected := s.opts.MachineParts[id]; !connected || (free != "" && kept != nil) {
			continue
		}
		_, err := s.rootPreview(id, RootPlan)
		switch {
		case ExitCodeFor(err) == contract.ExitRecoveryBlocks:
			kept = err
		case err == nil && free != "":
			return true
		case err == nil:
			free = id
		}
	}
	if kept == nil {
		return true
	}
	if free != "" && s.flags.apply && s.change(&setupPart{Report: health.Report{Unit: free}, own: true}) {
		return true
	}
	if s.failed == nil {
		s.failed = kept
		s.doc.Next = append(s.doc.Next, setupNext{Account: s.me(), Command: s.command(true)})
	}
	return false
}

// stops says whether err ends the command, because no other part can go on.
func stops(err error) bool {
	return slices.Contains([]contract.ExitCode{contract.ExitRecoveryBlocks, contract.ExitNotStagedRoot, contract.ExitCancelled}, ExitCodeFor(err))
}

// partAnswer is what the previews of all parts have in common.
type partAnswer struct {
	Changes    []contract.Change `json:"changes"`
	BlockedBy  []string          `json:"blocked_by"`
	Outcome    *contract.Outcome `json:"outcome"`
	PersonStep string            `json:"person_step"`
}

// changes asks the part for its preview. skip is the reason why it does nothing
// on this machine.
func (s *setupRun) changes(id contract.UnitID) (changes, blocked []string, skip string, err error) {
	var answer partAnswer
	if s.root {
		answer, err = s.rootAnswer(id)
	} else {
		var out, errOut bytes.Buffer
		args := append([]string{id.String(), contract.VerbPlan.String(), "--" + flagJSON}, s.config(id)...)
		if err = s.runPart(&out, &errOut, args...); err == nil {
			if err = json.Unmarshal(out.Bytes(), &answer); err != nil {
				err = fmt.Errorf("read the preview of %s: %w", id, err)
			}
		}
	}
	if err != nil {
		return nil, nil, "", err
	}
	for _, ch := range answer.Changes {
		if ch.Action != contract.ActionNone {
			changes = append(changes, string(ch.Action)+" "+ch.Target)
		}
	}
	blocked = answer.BlockedBy
	if answer.PersonStep != "" {
		blocked = append(blocked, answer.PersonStep)
	}
	if answer.Outcome != nil && *answer.Outcome == contract.OutcomeSkipped {
		return nil, nil, skipReason(blocked), nil
	}
	return changes, blocked, "", nil
}

func (s *setupRun) rootAnswer(id contract.UnitID) (partAnswer, error) {
	report, err := s.rootPreview(id, RootPlan)
	if err != nil {
		return partAnswer{}, err
	}
	doc, ok := report.Document.(rootChangeDocument)
	if !ok {
		return partAnswer{}, fmt.Errorf("the preview of %s is a %T", id, report.Document)
	}
	answer := partAnswer{Changes: doc.Changes, BlockedBy: doc.BlockedBy, PersonStep: doc.PersonStep}
	if len(doc.BlockedBy) == 0 {
		return answer, nil
	}
	// The preview does not say whether the part does nothing here or waits for a
	// person. Its plan does.
	part := s.opts.MachineParts[id]
	u, err := part.New()
	if err != nil {
		return partAnswer{}, fmt.Errorf("set up %s: %w", id, err)
	}
	in, err := part.Inputs(s.cmd.Context(), s.flags.config)
	if err != nil {
		return partAnswer{}, err
	}
	p, err := u.Plan(s.cmd.Context(), in)
	if err != nil {
		return partAnswer{}, fmt.Errorf("plan %s: %w", id, err)
	}
	answer.Outcome = p.Outcome
	return answer, nil
}

// rootPreview is the preview of a machine part, as its own command shows it. With
// RootPreview it is saved and has an approval value.
func (s *setupRun) rootPreview(id contract.UnitID, purpose RootPurpose) (*RootReport, error) {
	if s.opts.ResolveRootStep == nil {
		return nil, NewError(ClassNotImplemented, fmt.Errorf("%s: %w", id, ErrNotImplemented))
	}
	step, err := s.opts.ResolveRootStep(s.cmd.Context(), RootSelection{
		Units: []contract.UnitID{id}, Config: s.flags.config, Purpose: purpose,
	})
	if err != nil {
		return nil, err
	}
	if step == nil || step.Report == nil {
		return nil, NewError(ClassNotImplemented, fmt.Errorf("%s: %w", id, ErrNotImplemented))
	}
	return step.Report, nil
}

// worse keeps the status that says most: a failure, then a change by somebody,
// then a step of a person.
func (s *setupRun) worse(code contract.ExitCode) {
	rank := []contract.ExitCode{contract.ExitDone, contract.ExitPersonMustAct, contract.ExitDriftFound, contract.ExitFailed}
	if slices.Index(rank, code) > slices.Index(rank, s.code) {
		s.code = code
	}
}

// say prints a line for a person. With --json only the answer at the end counts.
func (s *setupRun) say(text string) {
	if s.flags.json {
		return
	}
	if _, err := io.WriteString(s.cmd.OutOrStdout(), strings.TrimSuffix(text, "\n")+"\n"); err != nil && s.failed == nil {
		s.failed = fmt.Errorf("write the setup: %w", err)
	}
}

func (s *setupRun) preview(p *setupPart, gate *planner.Phase) {
	if p.own && p.Open && gate != nil && !slices.Contains(s.doc.Steps, gate.Reason) {
		s.doc.Steps = append(s.doc.Steps, gate.Reason)
		s.say("A person does this first: " + gate.Reason)
	}
	s.say(p.line())
	if !s.flags.verbose && len(p.Changes) > 5 {
		s.say("    " + strings.Join(p.Changes[:5], "\n    ") + fmt.Sprintf("\n    and %d more; see them with: %s", len(p.Changes)-5, healthCommand(s.plan.Target.OS, p.Unit, contract.VerbApply)))
	} else if len(p.Changes) > 0 {
		s.say("    " + strings.Join(p.Changes, "\n    "))
	}
}

// line is a part in one line, with what was found below it.
func (p *setupPart) line() string {
	state := strings.ReplaceAll(string(p.State), "-", " ")
	switch {
	case p.State == health.InPlace && len(p.Changes) > 0:
		state = "in place, with other options now"
	case p.State == health.NotApplied && !p.Open:
		state = "nothing to change"
	case p.State == health.NotApplied && !p.own:
		state = "not applied, belongs to the administrator"
	case p.State == health.NeedsAdministrator:
		state = "belongs to the administrator"
	case p.State == health.NeedsOtherAccount:
		state = "belongs to the account " + p.Account
	}
	text := "  " + p.Unit.String() + ": " + state
	for _, finding := range p.Findings {
		text += "\n    " + finding
	}
	return text
}

// apply does one part. A part that stays open stops only the parts that need it.
func (s *setupRun) apply(p *setupPart, gate *planner.Phase) {
	if !p.own || !p.Open {
		return
	}
	if p.State != health.Unknown && s.mayStart(p, gate) {
		for try := 0; try < setupTries && s.failed == nil && len(p.Changes) > 0; try++ {
			if !s.change(p) {
				break
			}
			s.look(p)
		}
	}
	if s.failed != nil || !p.Open {
		return
	}
	switch p.State {
	case health.Failing, health.Unknown:
		s.worse(contract.ExitFailed)
	case health.Changed:
		s.worse(contract.ExitDriftFound)
	default:
		s.worse(contract.ExitPersonMustAct)
	}
}

// needs are the open parts that p needs. foreign says that this account cannot
// check one of them. A part that is not available here passes on what it needs. A
// machine part that has nothing to do passes nothing on to an account: with one
// account for everything, no part of it waits for the name of the machine.
func (s *setupRun) needs(p *setupPart, missing []string) (_ []string, foreign bool) {
	for _, id := range p.depends {
		need, ok := s.parts[id]
		switch {
		case !ok, need.nothingToDo:
		case need.State == health.NotAvailable:
			var more bool
			missing, more = s.needs(need, missing)
			foreign = foreign || more
		case !need.Open:
		case !need.own && need.State != health.NotApplied:
			foreign = true
		case !slices.Contains(missing, id.String()):
			missing = append(missing, id.String())
		}
	}
	return missing, foreign
}

// mayStart asks what comes before the part.
func (s *setupRun) mayStart(p *setupPart, gate *planner.Phase) bool {
	missing, foreign := s.needs(p, nil)
	if len(missing) > 0 {
		p.Findings = append(p.Findings, "waits for "+strings.Join(missing, ", "))
		return false
	}
	if len(p.Changes) == 0 {
		return false
	}
	if gate != nil && !s.confirmed(p, string(*gate.Gate), gate.Reason) {
		return false
	}
	return !foreign || s.confirmed(p, stepOtherAccounts, "Do the parts of the other accounts first: "+s.others())
}

// confirmed asks once whether a step of a person is done that nothing can check.
func (s *setupRun) confirmed(p *setupPart, name, step string) bool {
	done, asked := s.done[name]
	if done {
		return true
	}
	if !asked {
		if s.ask == nil {
			s.stopAt(p, step, s.command(s.root, "--"+flagDone, name))
			return false
		}
		s.say(step)
		answer, err := s.ask("Is this done? Type yes, or press Enter to leave it open: ")
		if err != nil {
			s.failed = err
			return false
		}
		if s.done[name] = strings.EqualFold(strings.TrimSpace(answer), "yes"); s.done[name] {
			return true
		}
		s.doc.Steps = append(s.doc.Steps, step)
	}
	p.State, p.Findings = health.WaitsForPerson, append(p.Findings, step)
	return false
}

// stopAt ends the command at a question that nobody can answer here.
func (s *setupRun) stopAt(p *setupPart, step, command string) {
	p.State, p.Findings = health.WaitsForPerson, append(p.Findings, step)
	s.doc.Steps = append(s.doc.Steps, step)
	s.doc.Next = append(s.doc.Next, setupNext{Account: s.me(), Command: command})
	s.failed = NewError(ClassPersonMustAct, errResultReported)
}

func (s *setupRun) me() string {
	if s.root {
		return contract.PrivilegeRoot.String()
	}
	return "this account"
}

// change runs the command of the part. It says whether to look at the part again.
func (s *setupRun) change(p *setupPart) bool {
	args := []string{p.Unit.String(), contract.VerbApply.String(), "--" + flagApply}
	if s.root {
		value, ok := s.approval(p)
		if !ok {
			return false
		}
		args = append(args, "--"+flagApprovePlan, value)
	}
	var out, errOut bytes.Buffer
	err := s.runPart(&out, &errOut, append(args, s.config(p.Unit)...)...)
	s.say(out.String())
	if err == nil {
		s.doc.Applied = true
		return true
	}
	if stops(err) {
		s.failed = err
	}
	message := strings.TrimSpace(errOut.String())
	if message == "" { // its answer is above
		message = "ended with status " + fmt.Sprint(int(ExitCodeFor(err)))
	}
	s.say(p.Unit.String() + ": " + message)
	s.look(p)
	p.Findings, p.Open = append([]string{message}, p.Findings...), true
	switch ExitCodeFor(err) {
	case contract.ExitDriftFound:
		p.State = health.Changed
	case contract.ExitPersonMustAct, contract.ExitRefused:
		p.State = health.WaitsForPerson
	default:
		p.State = health.Failing
	}
	return false
}

// approval shows the preview of a machine part and returns what the person types.
// The command of the part checks it.
func (s *setupRun) approval(p *setupPart) (string, bool) {
	report, err := s.rootPreview(p.Unit, RootPreview)
	if err != nil {
		p.State, p.Findings = health.Unknown, []string{err.Error()}
		if stops(err) {
			s.failed = err
		}
		return "", false
	}
	doc, _ := report.Document.(rootChangeDocument)
	s.say("\n" + report.Text)
	const step = "Approve this part, or leave it open."
	if s.ask == nil {
		s.stopAt(p, "Read the preview of "+p.Unit.String()+". To approve it, run its command. Then start setup again.", doc.ApplyCommand)
		s.doc.Next = append(s.doc.Next, setupNext{Account: s.me(), Command: s.command(s.root)})
		return "", false
	}
	// The preview can also be the one that puts an interrupted apply back.
	value, err := s.ask("Type the approval value to do what this preview of " + p.Unit.String() + " shows, or press Enter to leave it open: ")
	if err != nil {
		s.failed = err
		return "", false
	}
	if value = strings.TrimSpace(value); value == "" {
		p.State, p.Findings = health.WaitsForPerson, append(p.Findings, step)
		return "", false
	}
	return value, true
}

// asker returns nil when nobody can answer.
func (s *setupRun) asker() func(string) (string, error) {
	if s.opts.setup != nil {
		return s.opts.setup.ask
	}
	in, ok := s.opts.Stdin.(io.Writer) // a file, which is what a terminal is
	plain := s.flags.plain || s.opts.Getenv(envPlain) == envPlainOn || s.opts.Getenv(envTerm) == termDumb
	if !ok || plain || s.flags.json || !isTerminal(in) || !isTerminal(s.opts.Stdout) {
		return nil
	}
	lines := bufio.NewReader(s.opts.Stdin)
	return func(question string) (string, error) {
		if _, err := io.WriteString(s.opts.Stdout, question); err != nil {
			return "", fmt.Errorf("ask: %w", err)
		}
		text, err := lines.ReadString('\n')
		if err != nil {
			return "", NewError(ClassCancelled, fmt.Errorf("read the answer: %w", err))
		}
		return text, nil
	}
}

// command is setup for this account or for an administrator. It keeps the choice of
// the person, so that it never reaches more parts than this run. The plan of the
// choice also has the parts that it needs, those of the other accounts too.
func (s *setupRun) command(root bool, more ...string) string {
	args := []string{programName}
	if root {
		args = []string{"sudo " + stagedExecutable}
	}
	args = append(args, contract.CmdSetup.String())
	if len(s.units) > 0 {
		names := make([]string, 0, len(s.units))
		for _, id := range s.units {
			names = append(names, id.String())
		}
		args = append(args, "--"+flagUnit, strings.Join(names, ","))
	}
	if s.flags.stage.stage != "" {
		args = append(args, "--"+flagStage, s.flags.stage.stage.String())
	}
	if s.flags.config != "" {
		args = append(args, "--"+flagConfig, "'"+strings.ReplaceAll(s.flags.config, "'", `'\''`)+"'")
	}
	for _, name := range setupSteps() {
		if s.done[name] && root == s.root { // each account answers for its own parts
			args = append(args, "--"+flagDone, name)
		}
	}
	return strings.Join(append(append(args, more...), "--"+flagApply), " ")
}

// others are the commands for the parts of the other accounts that are open.
func (s *setupRun) others() string {
	var lines []string
	for _, next := range s.otherCommands() {
		lines = append(lines, "as "+next.Account+": "+next.Command)
	}
	return strings.Join(lines, "; ")
}

func (s *setupRun) otherCommands() []setupNext {
	found := []setupNext{}
	for _, unit := range s.plan.Units {
		p, ok := s.parts[unit.ID]
		if !ok || p.own || !p.Open || (s.done[stepOtherAccounts] && p.State != health.NotApplied) {
			continue
		}
		next := setupNext{Account: p.Account, Command: s.command(p.Account == contract.PrivilegeRoot.String())}
		if !slices.Contains(found, next) {
			found = append(found, next)
		}
	}
	return found
}

// finish prints the answer and chooses the exit status.
func (s *setupRun) finish() error {
	if len(s.refused) > 0 && s.failed == nil {
		// Nothing is in place for a part that the person chose and the plan left out, and
		// the same command leaves it out again.
		s.failed = NewError(ClassUsage, errResultReported)
	}
	s.doc.SchemaVersion, s.doc.Done = setupSchemaVersion, s.failed == nil
	s.doc.Parts = []setupPart{}
	s.doc.Steps, s.doc.Next = orEmpty(s.doc.Steps), orEmpty(s.doc.Next)
	if s.flags.apply {
		s.say("\nThe parts of " + s.me() + ":")
	}
	for _, id := range s.order {
		p := s.parts[id]
		s.doc.Parts = append(s.doc.Parts, *p)
		if p.own && p.State == health.NotAvailable {
			s.notHere = append(s.notHere, id.String())
		}
		if s.doc.Done = s.doc.Done && (!p.own || !p.Open); s.flags.apply && p.own {
			s.say(p.line())
		}
	}
	for _, id := range slices.Concat(s.refused, s.absent) {
		s.doc.Parts = append(s.doc.Parts, *s.parts[id])
	}
	if len(s.doc.Next) == 0 && !s.doc.Done && s.failed == nil {
		s.doc.Next = append(s.doc.Next, setupNext{Account: s.me(), Command: s.command(s.root)})
	}
	stopped := s.failed != nil
	if !stopped {
		s.doc.Next = append(s.doc.Next, s.otherCommands()...)
	}
	s.close()
	if s.flags.json {
		if err := configRenderer(s.cmd, true).WriteResult(s.doc, ""); err != nil {
			return fmt.Errorf("write the setup: %w", err)
		}
	}
	if stopped {
		return s.failed
	}
	if !s.flags.apply && s.code != contract.ExitFailed {
		return nil // a preview
	}
	for _, class := range []Class{ClassFailed, ClassDrift, ClassPersonMustAct} {
		if class.ExitCode() == s.code {
			return NewError(class, errResultReported)
		}
	}
	return nil
}

// close says what comes next.
func (s *setupRun) close() {
	notHere := slices.Clone(s.notHere)
	for _, id := range s.absent {
		s.say("Not available on this machine, so setup did nothing for " + id.String() + ": " + strings.Join(s.parts[id].Findings, " "))
		notHere = append(notHere, id.String())
	}
	fits := slices.ContainsFunc(s.order, func(id contract.UnitID) bool {
		return s.parts[id].State != health.NotAvailable // also a part of another account
	})
	switch {
	case s.doc.Done && !fits && len(notHere) > 0:
		s.say("None of these parts is on this machine, so setup did nothing: " + strings.Join(notHere, ", ") + ". The lines above say why.")
	case s.doc.Done && len(notHere) > 0:
		s.say("Every part of " + s.me() + " that fits this machine is in place. Not on this machine: " + strings.Join(notHere, ", ") + ". The lines above say why.")
	case s.doc.Done:
		s.say("Every part of " + s.me() + " is in place.")
	case !s.flags.apply:
		s.say("Nothing was changed.")
	}
	for _, id := range s.refused {
		s.say("Left out by the plan, so setup did nothing for " + id.String() + ": " + strings.Join(s.parts[id].Findings, " "))
	}
	for _, step := range s.doc.Steps {
		s.say("A person does this: " + step)
	}
	for _, next := range s.doc.Next {
		s.say("Next, as " + next.Account + ": " + next.Command)
	}
	if s.doc.Done && len(s.doc.Next) == 0 {
		s.say("To check everything: " + programName + " " + contract.VerbDoctor.String())
	}
	for _, phase := range s.plan.Phases {
		if phase.Gate != nil && *phase.Gate == planner.GateSignIns && phase.Outcome == nil && !s.root && s.doc.Done {
			s.say("The kit cannot check this: " + phase.Reason)
		}
	}
}
