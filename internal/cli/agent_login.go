package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/ui"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

// The question who uses the login, its answer, and what follows from it for the
// commands of agent-settings.

const (
	flagLoginUsedBy = "login-used-by"
	loginFileName   = "login.toml"
	folderFileName  = "agent-settings-folders.toml"
	ruleLoginAnswer = "login-answer"
	ruleFolderList  = "settings-folder-list"
)

// loginWire is what the JSON output says about the login. UsedBy is empty while
// the question is open.
type loginWire struct {
	Answered bool                `json:"answered"`
	UsedBy   agentsettings.Login `json:"used_by,omitempty"`
	// AnswerProblem says what is wrong with the file with the answer.
	AnswerProblem string   `json:"answer_problem,omitempty"`
	LeftOut       []string `json:"left_out,omitempty"`
	// Programs says for each program whether it asks.
	Programs []agentsettings.ProgramMode `json:"programs,omitempty"`
	// NewFolders are the settings folders that the change makes or made.
	NewFolders []string `json:"new_folders,omitempty"`
}

// agentSettingsRun is one command of agent-settings for one account.
type agentSettingsRun struct {
	opts    Options
	flags   *sharedFlags
	desktop *agentsettings.GnomeNotificationsUnit
	prov    agentsettings.NotificationProvider
	osName  string
	geteuid func() int

	// home is empty when the command has no account with program settings: as
	// root, or without HOME. Then only the desktop settings remain.
	home       string
	loginFile  string
	folderFile string
	homes      agentsettings.Homes
	leftOut    []string
	// notManaged are the programs whose settings folder wskit cannot use.
	notManaged []agentsettings.ProgramMode
	journal    recoveryJournal

	// newFolders are settings folders of installed programs that never started.
	// folders are the ones that wskit made earlier.
	newFolders, folders []string

	// stored is the answer in loginFile.
	stored agentsettings.Login
	// problem says what is wrong with the file with the answer, and stray that no
	// run recorded it.
	problem string
	stray   bool
	// before says that wskit set this account up before the question existed.
	before bool
	// asPerson says that a run without an answer set the programs up, as for a
	// person.
	asPerson bool
	// history is what the runs did. historyErr says why nothing can be read.
	history    engine.History
	historyErr error
	// finished names the runs that had ended before the history was read.
	finished []string

	// login is the answer that this command uses. answered says that somebody
	// gave it, now or earlier.
	login    agentsettings.Login
	answered bool
	// checking: the command only compares.
	checking bool
	// done: the command made the changes of the plan.
	done bool
	// modes are what the plan says about the mode of each program.
	modes func(agentsettings.Moment) ([]agentsettings.ProgramMode, error)
}

func openAgentSettings(ctx context.Context, opts Options, f *sharedFlags) (*agentSettingsRun, error) {
	r := &agentSettingsRun{opts: opts, flags: f, login: agentsettings.LoginPerson}
	var err error
	if r.desktop, r.prov, r.osName, r.geteuid, err = buildAgentSettingsUnit(opts); err != nil {
		return nil, err
	}
	// Without root the home of the account comes from the system, also when HOME is
	// not set: the command that only reads says so (checkAccountHome), and a change
	// stopped there already.
	if r.geteuid() == 0 {
		return r, nil
	}
	if xdg := opts.Getenv(xdgStateHomeEnv); xdg != "" && !filepath.IsAbs(xdg) {
		return nil, NewRefusal(rulePartAccount, fmt.Errorf("%s must be an absolute path", xdgStateHomeEnv))
	}
	if r.home, err = systemAccountHome(opts); err != nil {
		return nil, err
	}
	_, _, stateDir, err := resolveAgentPlacementStatePaths(opts, r.home)
	if err != nil {
		return nil, fmt.Errorf("find the folder for the state of wskit: %w", err)
	}
	if stateDir, err = resolveExisting(stateDir); err != nil {
		return nil, fmt.Errorf("find the folder for the state of wskit: %w", err)
	}
	r.loginFile, r.folderFile = filepath.Join(stateDir, loginFileName), filepath.Join(stateDir, folderFileName)
	r.journal = recoveryJournal{
		unit: contract.UnitAgentSettings, dir: partJournalDir(stateDir, contract.UnitAgentSettings),
		hostLock: filepath.Join(stateDir, hostLockFileName), stateDir: stateDir,
	}
	if err := r.readHistory(ctx); err != nil {
		return nil, err
	}
	if err := r.findHomes(); err != nil {
		return r, err
	}
	return r, r.readStored()
}

// resolveExisting resolves the links in the part of a path that exists.
func resolveExisting(path string) (string, error) {
	rest := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(resolved, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || dir == filepath.Dir(dir) {
			return "", fmt.Errorf("resolve %s: %w", path, err)
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// findHomes keeps the settings folders that exist. For a program that is
// installed and never started it plans a new one, because the program would
// start without the mode otherwise.
func (r *agentSettingsRun) findHomes() error {
	r.homes = agentsettings.DefaultHomes(r.home)
	for _, p := range []struct {
		command string
		dirs    *[]string
	}{{"claude", &r.homes.Claude}, {"codex", &r.homes.Codex}, {"grok", &r.homes.Grok}, {"agy", &r.homes.Agy}} {
		var kept []string
		for _, dir := range *p.dirs {
			info, err := os.Lstat(dir)
			link := linkBelow(r.home, dir)
			switch {
			case link != "":
				r.notManaged = append(r.notManaged, agentsettings.NotManaged(p.command, dir, link+" is a link, and wskit writes no settings through a link"))
			case errors.Is(err, fs.ErrNotExist) && r.installed(p.command):
				missing, err := agentsettings.MissingFolders(dir)
				if err != nil {
					return fmt.Errorf("plan the settings folder of %s: %w", p.command, err)
				}
				r.newFolders = append(r.newFolders, missing...)
				kept = append(kept, dir)
			case errors.Is(err, fs.ErrNotExist):
				r.leftOut = append(r.leftOut, dir+" does not exist, and wskit does not find the command "+p.command)
			case err != nil:
				r.notManaged = append(r.notManaged, agentsettings.NotManaged(p.command, dir, dir+" cannot be read"))
			case !info.IsDir():
				r.notManaged = append(r.notManaged, agentsettings.NotManaged(p.command, dir, dir+" is a file, not a folder"))
			default:
				kept = append(kept, dir)
			}
		}
		*p.dirs = kept
	}
	made, err := readFolderList(r.folderFile, r.steps(r.folderFile))
	r.folders = made
	return err
}

// linkBelow returns the link on the way from home to dir, dir included. It is
// empty without one.
func linkBelow(home, dir string) string {
	link := ""
	for ; len(dir) > len(home); dir = filepath.Dir(dir) {
		if info, err := os.Lstat(dir); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			link = dir
		}
	}
	return link
}

// installed reports whether the account has the command of a program: on PATH,
// or where the installers of the programs and mise put it.
func (r *agentSettingsRun) installed(command string) bool {
	dirs := filepath.SplitList(r.opts.Getenv("PATH"))
	for _, own := range []string{".local/bin", ".grok/bin", ".local/share/mise/shims"} {
		dirs = append(dirs, filepath.Join(r.home, own))
	}
	return slices.ContainsFunc(dirs, func(dir string) bool {
		if !filepath.IsAbs(dir) {
			return false
		}
		info, err := os.Stat(filepath.Join(dir, command))
		return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
	})
}

// readFolderList reads which settings folders wskit made. steps are what the runs
// did to the list. A list that no run recorded proves nothing and does not count.
func readFolderList(path string, steps []agentsettings.Step) ([]string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // in the state folder of the account
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(steps) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read which settings folders wskit made: %w", err)
	}
	if !agentsettings.LeftByLastRun(steps, data) {
		return nil, NewRefusal(ruleFolderList, fmt.Errorf("%s is not as wskit wrote it, and nothing was changed. Move the file away and run the command again", path))
	}
	folders, err := agentsettings.ReadFolderFile(data)
	if err != nil {
		return nil, NewRefusal(ruleFolderList, fmt.Errorf("%s: %w. Move the file away and run the command again", path, err))
	}
	return folders, nil
}

// madeFolders returns the settings folders that an undo of j can remove. The
// journal has to prove both: that a run wrote the list, and that a run made a file
// in the folder where there was none.
func madeFolders(ctx context.Context, j recoveryJournal, c recoveryCommand, inspector engine.ProcessInspector) []string {
	if !j.settings() || (c.args != undoCommand.args && c.args != partUndoCommand(j.unit).args) {
		return nil
	}
	// The undo itself names what is wrong with the journal or with the list.
	h, err := engine.ReadHistory(ctx, j.dir, j.access(inspector))
	if err != nil {
		return nil
	}
	stateDir, err := resolveExisting(j.stateDir)
	if err != nil {
		return nil
	}
	file := filepath.Join(stateDir, folderFileName)
	folders, err := readFolderList(file, finishedSteps(h, file))
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(folders, func(dir string) bool {
		for path := range h.Files {
			steps := finishedSteps(h, path)
			if strings.HasPrefix(path, dir+string(filepath.Separator)) && len(steps) > 0 && !steps[0].Existed {
				return false
			}
		}
		return true
	})
}

// sayFolders names the folders that an undo removes.
func sayFolders(cmd *cobra.Command, folders []string) {
	for _, dir := range slices.Backward(folders) {
		cmd.PrintErrln("The undo also removes the folder " + dir + ", which wskit made, if it is empty then.")
	}
}

// removeMadeFolders removes the folders after their files are gone.
func removeMadeFolders(cmd *cobra.Command, folders []string) {
	removed, kept := agentsettings.RemoveFolders(folders)
	for _, dir := range removed {
		cmd.PrintErrln("Removed the folder " + dir + ", which wskit had made.")
	}
	for _, k := range kept {
		cmd.PrintErrln("The folder " + k.Path + " stays, because " + k.Reason + ". wskit had made it.")
	}
}

func (r *agentSettingsRun) readHistory(ctx context.Context) error {
	if err := checkJournalFolder(r.journal.dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return NewRefusal(ruleJournalFolder, fmt.Errorf("journal %s: %w", r.journal.dir, err))
	}
	inspector, err := recoverySelection{opts: r.opts}.inspector()
	if err != nil {
		return err
	}
	if r.finished, err = finishedRuns(r.journal.dir); err != nil {
		return err
	}
	r.history, r.historyErr = engine.ReadHistory(ctx, r.journal.dir, r.journal.access(inspector))
	for path := range r.history.Files {
		// Only a version that asks the question writes the file with the answer.
		if path != r.folderFile {
			r.asPerson = true
		}
	}
	if len(r.steps(r.loginFile)) > 0 {
		// Somebody answered. If the answer is gone, the login counts as a person's,
		// unless nothing tells what the last run did.
		r.asPerson = r.applied() != ""
	}
	r.before = r.historyErr != nil || (r.history.Changed && !r.asPerson)
	return nil
}

// finishedRuns names the finished runs of a journal.
func finishedRuns(journal string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(journal, "receipts"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list the runs of the journal: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}

// noOtherRun fails when another run finished after this command read the history.
// The plan then rests on an old answer and on old settings.
func (r *agentSettingsRun) noOtherRun() error {
	now, err := finishedRuns(r.journal.dir)
	if err != nil {
		return err
	}
	if !slices.Equal(now, r.finished) {
		return fmt.Errorf("%w: another run of wskit finished in the meantime", agentsettings.ErrPlanDrifted)
	}
	return nil
}

func (r *agentSettingsRun) readStored() error {
	data, err := os.ReadFile(r.loginFile)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the answer to who uses this login: %w", err)
	}
	steps := r.steps(r.loginFile)
	switch {
	case !exists && r.applied() == agentsettings.LoginAgentsOnly:
		// The text of each program says whether its mode for agents is still active.
		r.problem = r.loginFile + " is gone. It held the answer that only agents use this login. Until somebody answers again, the login counts as a person's."
		return nil
	case !exists && len(steps) > 0 && r.applied() == "":
		r.problem = fmt.Sprintf("%s is gone, and wskit cannot tell which answer it held. The modes for agents can still be active. To take everything back, run `%s %s %s`.",
			r.loginFile, programName, contract.UnitAgentSettings, contract.VerbRevert)
		return nil
	case !exists:
		return nil
	case r.historyErr != nil:
		r.problem = fmt.Sprintf("wskit cannot check %s, because the journal could not be read: %v", r.loginFile, r.historyErr)
		return nil
	case len(steps) == 0:
		r.stray = true
		r.problem = r.loginFile + " does not count, because no run of wskit recorded this answer. Move the file away before you answer."
		return nil
	case len(steps) > 0 && !agentsettings.LeftByLastRun(steps, data):
		return NewRefusal(ruleLoginAnswer, fmt.Errorf("%s is not as wskit wrote it, and nothing was changed. Move the file away. Then answer again with %s",
			r.loginFile, answerCommands()))
	}
	if r.stored, err = agentsettings.ReadLoginFile(data); err != nil {
		return NewRefusal(ruleLoginAnswer, fmt.Errorf("%s: %w. Move the file away. Then answer again with %s", r.loginFile, err, answerCommands()))
	}
	for path, all := range r.history.Files {
		if last := all[len(all)-1]; r.stored == agentsettings.LoginAgentsOnly && last.Behind && last.Run == steps[len(steps)-1].Run {
			r.problem = fmt.Sprintf("%s still says that only agents use this login, although that change was put back: %s stayed, and its program can still have the mode for agents. To settle it, run %s.",
				r.loginFile, path, settleCommand())
		}
	}
	return nil
}

// settleCommandFor returns the apply command for the given login answer.
func settleCommandFor(l agentsettings.Login) string {
	return "`" + programName + " " + contract.UnitAgentSettings.String() + " " + contract.VerbApply.String() +
		" --" + flagLoginUsedBy + " " + l.String() + " --" + flagApply + "`"
}

// settleCommand takes the modes for agents out and stores the answer "a person".
func settleCommand() string {
	return settleCommandFor(agentsettings.LoginPerson)
}

// answerCommands names one command for each answer. Both are previews.
func answerCommands() string {
	var out []string
	for _, l := range agentsettings.AllLogins() {
		out = append(out, "`"+programName+" "+contract.UnitAgentSettings.String()+" "+contract.VerbApply.String()+" --"+flagLoginUsedBy+" "+l.String()+"`")
	}
	return strings.Join(out, " or ")
}

// answer decides which answer the command uses: the flag, then the file that
// --config names, then the stored answer, then the question. Without any of them
// the login belongs to a person, and the question stays open.
func (r *agentSettingsRun) answer(cmd *cobra.Command, flag string, ask bool) error {
	cfg, err := readPlanningConfig(r.flags.config)
	if err != nil {
		return err
	}
	given := flag
	if given == "" {
		given = cfg.AgentSettings.LoginUsedBy
	}
	if r.home == "" {
		if given != "" {
			return NewRefusal(rulePartAccount, fmt.Errorf("the answer is for one account. Run the command as that account, not as root, and with %s set", homeEnv))
		}
		return nil
	}
	switch {
	case given != "":
		if r.login, err = agentsettings.ParseLogin(given); err != nil {
			return NewError(ClassUsage, fmt.Errorf("%w: %w", ErrUsage, err))
		}
		r.answered = true
	case r.stored != "":
		r.login, r.answered = r.stored, true
	case ask && r.historyErr == nil && !r.stray:
		if err := r.ask(cmd); err != nil {
			return err
		}
	}
	if !r.answered {
		if r.historyErr != nil && r.problem != "" {
			return r.historyError()
		}
		return nil
	}
	if r.historyErr != nil {
		return r.historyError()
	}
	if r.stray {
		return NewRefusal(ruleLoginAnswer, fmt.Errorf("%s holds an answer that no run of wskit recorded, so nothing was changed. Move the file away. Then answer again with %s",
			r.loginFile, answerCommands()))
	}
	if steps := r.steps(r.loginFile); len(steps) > 0 && r.applied() == "" {
		return NewRefusal(ruleLoginAnswer, fmt.Errorf("wskit cannot tell which answer it applied before, so nothing was changed. Undo it first with `%s %s %s`",
			programName, contract.UnitAgentSettings, contract.VerbRevert))
	}
	return nil
}

// historyError says why wskit cannot know the earlier settings, and what a
// person can do.
func (r *agentSettingsRun) historyError() error {
	if !errors.Is(r.historyErr, engine.ErrUndoNotAvailable) && !errors.Is(r.historyErr, engine.ErrSettingsUnknown) {
		return inJournal(r.journal, r.historyErr)
	}
	return NewRefusal(ruleAgentSettingsHistory, fmt.Errorf("nothing was changed, because an earlier version of wskit wrote the journal %s and did not record enough for an undo. "+
		"Run `%s %s %s --%s`, move the folder of the journal away, and then answer again: %w",
		r.journal.dir, programName, contract.UnitAgentSettings, contract.VerbRevert, flagApply, r.historyErr))
}

func (r *agentSettingsRun) steps(path string) []agentsettings.Step {
	return finishedSteps(r.history, path)
}

// finishedSteps leaves out the runs that were put back. The answer and the list
// of folders of such a run do not count, also when their file stayed.
func finishedSteps(h engine.History, path string) []agentsettings.Step {
	return slices.DeleteFunc(settingsSteps(h, path), func(s agentsettings.Step) bool { return s.Behind })
}

func settingsSteps(h engine.History, path string) []agentsettings.Step {
	var out []agentsettings.Step
	for _, s := range h.Files[path] {
		out = append(out, agentsettings.Step(s))
	}
	return out
}

func (r *agentSettingsRun) storedFile() []byte {
	data, err := os.ReadFile(r.loginFile)
	if err != nil {
		return nil
	}
	return data
}

// applied is the answer whose settings the last run wrote.
func (r *agentSettingsRun) applied() agentsettings.Login {
	return agentsettings.AppliedLogin(r.steps(r.loginFile), r.storedFile())
}

// programs says whether the command touches the settings of the programs. In an
// account that was set up before the question existed, they stay as they are
// until somebody answers it.
func (r *agentSettingsRun) programs() bool {
	return r.home != "" && (r.answered || r.asPerson || !r.before)
}

// unit is what the command plans, applies or checks.
func (r *agentSettingsRun) unit() (contract.Unit, error) {
	if !r.programs() {
		return r.desktop, nil
	}
	host, err := agentsettings.NewOSHost(agentsettings.WithOS(r.osName), agentsettings.WithHomes(r.homes))
	if err != nil {
		return nil, fmt.Errorf("prepare the settings of the agent programs: %w", err)
	}
	files := map[string][]agentsettings.Step{}
	for path := range r.history.Files {
		if path != r.loginFile && path != r.folderFile {
			files[path] = settingsSteps(r.history, path)
		}
	}
	earlier := agentsettings.SinceAgentsOnly(r.steps(r.loginFile), r.storedFile(), files)
	if r.answered && r.login == agentsettings.LoginPerson {
		for _, m := range r.notManaged {
			for path := range earlier {
				if filepath.Dir(path) == m.File {
					// The answer would stand beside a mode for agents that nobody takes back.
					return nil, NewRefusal(ruleAgentSettingsFile, fmt.Errorf("nothing was changed, and the answer %q is not stored. wskit wrote the mode for agents into %s and cannot take it back. %s",
						r.login, path, m.Text))
				}
			}
		}
	}
	options := []agentsettings.Option{
		agentsettings.WithEarlier(earlier),
		agentsettings.WithFolders(r.folderFile, r.folders, r.newFolders),
		agentsettings.WithRecheck(r.noOtherRun),
	}
	if r.answered {
		options = append(options, agentsettings.WithLoginFile(r.loginFile))
	}
	return agentsettings.NewAccountUnit(agentsettings.New(host, options...), r.desktop), nil
}

func (r *agentSettingsRun) inputs() contract.Inputs {
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: r.osName}}
	if r.programs() {
		in.Config = map[contract.ConfigKey]string{agentsettings.ConfigKeyLogin: r.login.String()}
	}
	return in
}

func (r *agentSettingsRun) plan(ctx context.Context) (contract.Unit, contract.Plan, error) {
	u, err := r.unit()
	if err != nil {
		return nil, contract.Plan{}, err
	}
	p, err := u.Plan(ctx, r.inputs())
	if err != nil {
		return nil, contract.Plan{}, planError(fmt.Errorf("preview agent-settings: %w", err))
	}
	if account, ok := u.(*agentsettings.AccountUnit); ok {
		r.modes = func(when agentsettings.Moment) ([]agentsettings.ProgramMode, error) { return account.Modes(p, when) }
	}
	return u, p, nil
}

// programModes says for each program whether it asks.
func (r *agentSettingsRun) programModes() []agentsettings.ProgramMode {
	if r.modes == nil {
		return nil
	}
	when := agentsettings.MomentPreview
	switch {
	case r.done:
		when = agentsettings.MomentDone
	case r.checking:
		when = agentsettings.MomentCheck
	}
	modes, err := r.modes(when)
	if err != nil {
		return nil // the plan read the same files without an error
	}
	return append(modes, r.notManaged...)
}

// notSetUp says which programs wskit left alone although they are there.
func (r *agentSettingsRun) notSetUp() []string {
	var out []string
	for _, m := range r.programModes() {
		if m.State == agentsettings.ModeNotManaged {
			out = append(out, m.Text)
		}
	}
	return out
}

// planError gives an error of the plan its exit code.
func planError(err error) error {
	for _, refused := range []error{agentsettings.ErrSettingsUnreadable, agentsettings.ErrUntrustedPath, agentsettings.ErrWrongAccount} {
		if errors.Is(err, refused) {
			return NewRefusal(ruleAgentSettingsFile, err)
		}
	}
	return err
}

// wire is the login in the JSON output. It is nil when the command has no
// account to speak of.
func (r *agentSettingsRun) wire() *loginWire {
	if r.home == "" {
		return nil
	}
	w := &loginWire{Answered: r.answered, AnswerProblem: r.problem}
	if r.answered {
		w.UsedBy = r.login
	}
	if r.programs() {
		w.LeftOut, w.Programs = r.leftOut, r.programModes()
		if !r.checking {
			w.NewFolders = r.newFolders
		}
	}
	return w
}

// describe says in the plain output what the answer means for this command.
func (r *agentSettingsRun) describe() string {
	if r.home == "" {
		return ""
	}
	var b strings.Builder
	switch {
	case !r.answered:
		b.WriteString("\nOpen question: who uses this login, a person or only agents? ")
		if r.before {
			b.WriteString("Until you answer it, wskit leaves the settings of the agent programs as they are.")
		} else {
			b.WriteString("Until you answer it, wskit takes it for the login of a person and stores the asking mode of each program.")
		}
		if r.problem != "" {
			b.WriteString("\n  " + r.problem)
		}
		b.WriteString("\n  To answer: " + answerCommands())
	case r.login == agentsettings.LoginAgentsOnly:
		b.WriteString("\nLogin: only agents use it. wskit stores the mode for agents of each program.")
		if r.problem != "" {
			b.WriteString("\n  " + r.problem)
		}
	default:
		b.WriteString("\nLogin: a person uses it. wskit stores the asking mode of each program, and leaves a mode that it did not write.")
	}
	if r.programs() {
		for _, m := range r.programModes() {
			b.WriteString("\n  " + m.Text)
		}
		if !r.checking {
			for _, dir := range r.newFolders {
				b.WriteString("\n  new folder: " + dir + ", because the program has never started")
			}
		}
		for _, dir := range r.leftOut {
			b.WriteString("\n  left out: " + dir)
		}
	}
	return b.String()
}

// applyCommand is the command that makes the changes of a preview.
func (r *agentSettingsRun) applyCommand() string {
	cmd := programName + " " + contract.UnitAgentSettings.String() + " " + contract.VerbApply.String()
	if r.answered && r.login != r.stored {
		cmd += " --" + flagLoginUsedBy + " " + r.login.String()
	}
	return cmd + " --" + flagApply
}

const loginQuestionID = "agent_settings.login_used_by"

// loginQuestion is the one question of agent-settings. "A person" is chosen
// before the person moves.
func loginQuestion() schema.QuestionSet {
	return schema.QuestionSet{Groups: []schema.QuestionGroup{{
		ID: contract.UnitAgentSettings.String(), Title: "Agent settings",
		Questions: []schema.Question{{
			ID: loginQuestionID, Title: "Who uses this login?", Kind: schema.KindSelect,
			Default: agentsettings.LoginPerson.String(),
			Options: []schema.Option{
				{Value: agentsettings.LoginPerson.String(), Label: "A person, alone or together with agents"},
				{Value: agentsettings.LoginAgentsOnly.String(), Label: "Agents only"},
			},
			Required: true, Quick: true,
			Why:  "In a login that only agents use, the agent programs run commands without a question first. In the login of a person, wskit stores the mode in which they ask.",
			Risk: "With \"Agents only\", an agent can change or delete everything that this login can reach, and nobody is asked.",
			Undo: "Run wskit agent-settings apply --login-used-by person --apply. It puts the earlier modes back.",
		}},
	}}}
}

// ask puts the question to the person at the terminal. Without a terminal, or
// with --json or --plain, it asks nothing.
func (r *agentSettingsRun) ask(cmd *cobra.Command) error {
	set := loginQuestion()
	var answers map[string]string
	var err error
	if r.opts.askLogin != nil {
		answers, err = r.opts.askLogin(set)
	} else {
		profile := ui.DetectProfile(r.flags.json, r.flags.plain, cmd.OutOrStdout(), cmd.ErrOrStderr(), r.opts.Getenv)
		in, isFile := cmd.InOrStdin().(*os.File)
		if !profile.Accessibility.Prompts || !isFile || !ui.IsTerminal(in) {
			return nil
		}
		answers, err = askInTerminal(cmd.Context(), set, in, cmd.ErrOrStderr(), profile)
	}
	switch {
	case errors.Is(err, ui.ErrInterviewAborted):
		return NewError(ClassCancelled, errors.New("you left the question open, so nothing was changed"))
	case err != nil:
		return fmt.Errorf("ask who uses this login: %w", err)
	case answers == nil:
		return nil
	}
	if r.login, err = agentsettings.ParseLogin(answers[loginQuestionID]); err != nil {
		return fmt.Errorf("ask who uses this login: %w", err)
	}
	r.answered = true
	return nil
}

func askInTerminal(ctx context.Context, set schema.QuestionSet, in io.Reader, out io.Writer, profile ui.Profile) (map[string]string, error) {
	form, err := ui.NewInterview(set, ui.InterviewOptions{Mode: schema.InterviewQuick, Width: profile.Accessibility.Width, NoColour: profile.Accessibility.NoColour})
	if err != nil {
		return nil, fmt.Errorf("prepare the question: %w", err)
	}
	if _, err := ui.NewProgram(form, ui.ProgramOptions{Context: ctx, Input: in, Output: out}).Run(); err != nil {
		return nil, fmt.Errorf("show the question: %w", err)
	}
	answers, err := form.Answers()
	if errors.Is(err, ui.ErrInterviewOpen) {
		err = ui.ErrInterviewAborted // the terminal went away
	}
	return answers, err
}
