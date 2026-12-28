// Package tools installs the tools of the list config/mise.toml with mise, each in
// its exact version. It writes the list to a file of its own beside the one of the
// part runtimes. It also adds the lines for Git LFS to the Git settings of the
// account. An undo removes the file and those lines, and leaves the tools.
package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/ownfile"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

const (
	// ConfigFilename is the file, below the home folder. mise reads every file in
	// conf.d, and config.toml, the file of the part runtimes, wins over them.
	ConfigFilename = ".config/mise/conf.d/wskit-tools.toml"

	listFile = "config/mise.toml"
	fileHead = "# Written by wskit from its list of tools. Do not edit it: a change here stops the\n" +
		"# next apply and the undo. Your own versions go into ~/.config/mise/config.toml.\n\n"

	claudeTool    = "npm:@anthropic-ai/claude-code"
	claudeProgram = "claude"

	envTool = "/usr/bin/env"
)

// ErrInstall reports an installation that mise did not finish.
var ErrInstall = errors.New("mise did not finish. Read what it said, and run the same command again; what is installed already stays")

// proxies help mise to reach the network. None of them chooses a version. Access
// tokens are left out, because install steps would see them too.
func proxies() []string {
	return []string{
		"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	}
}

// List is the list of tools, config/mise.toml.
type List struct {
	// Text is the whole file, as mise reads it.
	Text []byte
	// MinVersion is the oldest mise that keeps to the list.
	MinVersion string
	// Versions are the versions of each tool.
	Versions map[string][]string
}

// ReadList reads the list that is built into wskit.
func ReadList() (List, error) {
	text, err := fs.ReadFile(wskit.ConfigFS(), listFile)
	if err != nil {
		return List{}, fmt.Errorf("read the list of tools: %w", err)
	}
	return parseList(text)
}

func parseList(text []byte) (List, error) {
	var file struct {
		MinVersion string         `toml:"min_version"`
		Tools      map[string]any `toml:"tools"`
	}
	if err := toml.Unmarshal(text, &file); err != nil {
		return List{}, fmt.Errorf("read the list of tools: %w", err)
	}
	l := List{Text: text, MinVersion: file.MinVersion, Versions: map[string][]string{}}
	for name, value := range file.Tools {
		items, several := value.([]any)
		if !several {
			items = []any{value}
		}
		for _, item := range items {
			if options, ok := item.(map[string]any); ok {
				item = options["version"]
			}
			version, _ := item.(string)
			if _, err := older(version, version); err != nil {
				return List{}, fmt.Errorf("the list of tools: %s: %w", name, err)
			}
			l.Versions[name] = append(l.Versions[name], version)
		}
	}
	return l, nil
}

// Unit is the part. A request to stop ends mise and then the apply.
type Unit struct {
	*ownfile.Unit

	stopper runtimes.Stopper
}

var _ contract.Unit = (*Unit)(nil)

// New returns the part for the account with this home folder. osName is "macos" or
// "linux". find returns the path of mise, or "", and git finds the programs of Git.
// asked is as in runtimes.Watch.Stopped, and can be nil.
func New(osName, home string, find func(context.Context) (string, error), git func() Git, asked func() (<-chan struct{}, func())) *Unit {
	p := part{osName: osName, home: home, find: find, git: git, limit: askTimeout}
	return &Unit{stopper: runtimes.Stopper{Asked: asked}, Unit: ownfile.New(ownfile.Options{
		Unit: contract.UnitTools, DependsOn: []contract.UnitID{contract.UnitRuntimes}, Env: proxies(),
		Path: filepath.Join(home, ConfigFilename), MakeFolder: true,
		BlockPath: filepath.Join(home, GitConfigFilename), Want: p.want,
	})}
}

// Apply writes the file and lets mise install.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	return u.stopper.Apply(ctx, func(ctx context.Context) error { return u.Unit.Apply(ctx, tx, p) }) //nolint:wrapcheck // the file names the part already
}

// Verify checks the file and the installed versions.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	var res contract.Result
	err := u.stopper.Verify(ctx, func(ctx context.Context) (err error) {
		res, err = u.Unit.Verify(ctx, p)
		return err //nolint:wrapcheck // the file names the part already
	})
	return res, err //nolint:wrapcheck // the same
}

// staying says for a person what an undo leaves.
const staying = "the tools that mise installed. `mise prune` removes those that no file names any more"

// UndoNotes are the lines for the preview of the undo.
func UndoNotes(string) ([]string, error) {
	list, err := ReadList()
	if err != nil {
		return nil, err
	}
	names := strings.Join(slices.Sorted(maps.Keys(list.Versions)), ", ")
	return []string{"These stay: " + staying + ". The list names " + names + "."}, nil
}

type part struct {
	osName, home string
	find         func(context.Context) (string, error)
	git          func() Git
	// limit ends a question to mise or to a program.
	limit time.Duration
}

func (p part) want(ctx context.Context, _ contract.Inputs, _ []byte) (ownfile.Want, error) {
	list, err := ReadList()
	if err != nil {
		return ownfile.Want{}, err
	}
	w := ownfile.Want{
		Data:  append([]byte(fileHead), list.Text...),
		Stays: []string{staying},
	}
	dir := filepath.Dir(filepath.Join(p.home, ConfigFilename))
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		w.Stays = append(w.Stays, "the folder "+dir+", which this part makes")
	}
	lines, ok, note, err := p.lfs(ctx)
	if err != nil {
		return ownfile.Want{}, err
	}
	w.Block, w.Notes = lines, []string{note}
	w.Checks = append(w.Checks, contract.CheckResult{Name: lfsCheck, OK: ok, Detail: note})
	bin, err := p.find(ctx)
	if err != nil {
		return ownfile.Want{}, fmt.Errorf("look for mise: %w", err)
	}
	if bin == "" {
		w.Blocked = []string{"mise is not installed. " + p.installMise()}
		return w, nil
	}
	place, remove, err := p.isolate(list.Text, true)
	if err != nil {
		return ownfile.Want{}, err
	}
	defer remove()
	said, err := place.ask(ctx, bin, "--version")
	if err != nil {
		return ownfile.Want{}, err
	}
	version, _, _ := strings.Cut(strings.TrimSpace(said), " ")
	if old, err := older(version, list.MinVersion); err != nil {
		return ownfile.Want{}, fmt.Errorf("the version of mise: %w", err)
	} else if old {
		w.Blocked = []string{"mise is version " + version + ", and the list needs " + list.MinVersion + " or later. " + p.updateMise()}
		return w, nil
	}
	rows, err := place.installed(ctx, bin)
	if err != nil {
		return ownfile.Want{}, err
	}
	var missing []string
	for _, name := range slices.Sorted(maps.Keys(list.Versions)) {
		for _, version := range list.Versions[name] {
			at := slices.IndexFunc(rows[name], func(r row) bool { return r.Version == version })
			check := contract.CheckResult{Name: contract.CheckName("mise:" + name + "@" + version), OK: at >= 0, Detail: "installed"}
			if at < 0 {
				check.Detail = "not installed"
				missing = append(missing, name+"@"+version)
			} else if name == claudeTool {
				err := place.claude(ctx, bin, rows[name][at].InstallPath, version)
				switch {
				case err == nil:
				case ctx.Err() != nil: // somebody stopped the command
					return ownfile.Want{}, err
				case errors.Is(err, runtimes.ErrNoAnswer):
					check.OK, check.Detail = false, "installed, but "+err.Error()
					w.Blocked = append(w.Blocked, "Claude Code is installed, but it did not answer in time, so wskit cannot tell whether it works. "+
						"The computer may be busy. Start again later: "+err.Error())
				default:
					check.OK, check.Detail = false, err.Error()
					w.Blocked = append(w.Blocked, "Claude Code is there, but it does not start as version "+version+": "+err.Error()+
						". Take it out first with `mise uninstall '"+name+"@"+version+"'`")
				}
			}
			w.Checks = append(w.Checks, check)
		}
	}
	if len(missing) > 0 {
		w.Install = "mise:install " + strings.Join(missing, " ")
		w.Do = func(ctx context.Context, tx contract.Tx) error { return p.install(ctx, tx, bin, list) }
	}
	return w, nil
}

func (p part) installMise() string {
	if p.osName == osMacOS {
		return "The account that owns Homebrew installs it with `wskit packages-user apply`"
	}
	return "`wskit runtimes apply` installs it"
}

func (p part) updateMise() string {
	if p.osName == osMacOS {
		return "The account that owns Homebrew updates it with `brew upgrade mise`"
	}
	return "Move the old one away, then in the folder of the kit run `python3 scripts/install-mise.py --baseline --apply`"
}

// install lets mise install what is missing. Unlike a package manager, mise only fills
// its own folder, so a request to stop or the timeout may end it.
func (p part) install(ctx context.Context, tx contract.Tx, bin string, list List) error {
	place, remove, err := p.isolate(list.Text, false)
	if err != nil {
		return err
	}
	defer remove()
	argv := append(append([]string{envTool}, place.env...), bin, "--yes", "install")
	res, err := tx.Run(ctx, contract.Command{Argv: argv, EnvKeys: proxies(), Dir: place.dir, Timeout: runtimes.InstallTimeout})
	if err != nil {
		return fmt.Errorf("run mise: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: mise install ended with status %d", ErrInstall, res.ExitCode)
	}
	return nil
}
