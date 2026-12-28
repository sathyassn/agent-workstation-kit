package linux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	aptGetTool   = "/usr/bin/apt-get"
	aptCacheTool = "/usr/bin/apt-cache"
	dpkgDebTool  = "/usr/bin/dpkg-deb"

	aptUpdateTimeout = 10 * time.Minute

	aptPreferencesFolder = "/etc/apt/preferences.d"
	// aptPinPriority holds a version also when apt offers a newer one. A priority
	// above 1000 would also take a newer installed version back.
	aptPinPriority = "1000"

	dpkgInstalled = "installed"
	// dpkgArchAll is the architecture of a package that runs on every type.
	dpkgArchAll = "all"
)

// Errors of Apt. Each text says what a person does next.
var (
	// ErrAptName reports a name or version that is none, such as an option.
	ErrAptName = errors.New("this is not the name or version of an Ubuntu package")
	// ErrAptOtherVersion reports an installed package in another version.
	ErrAptOtherVersion = errors.New("another version is installed, and the kit does not change it")
	// ErrAptFile reports a package file that is not the approved one.
	ErrAptFile = errors.New("this package file is not the approved one, so it was not installed")
)

var (
	aptNamePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+(:[a-z0-9]+)?$`)
	aptVersionPattern = regexp.MustCompile(`^[0-9][0-9A-Za-z.+:~-]*$`)
)

// AptPackage is a package of Ubuntu, or of another source that apt knows.
type AptPackage struct {
	// Name is as apt prints it. A package of another processor type has it in its
	// name, such as "libc6:i386".
	Name string
	// Version is exact. Empty takes the version that apt offers on that day.
	Version string
}

// ParseAptPackage reads "name" or "name=version".
func ParseAptPackage(text string) (AptPackage, error) {
	name, version, exact := strings.Cut(text, "=")
	p := AptPackage{Name: name, Version: version}
	if exact && version == "" {
		return AptPackage{}, fmt.Errorf("%w: %q", ErrAptName, text)
	}
	return p, p.check()
}

func (p AptPackage) check() error {
	if !aptNamePattern.MatchString(p.Name) || (p.Version != "" && !aptVersionPattern.MatchString(p.Version)) {
		return fmt.Errorf("%w: %q", ErrAptName, p.String())
	}
	return nil
}

// String is the form that apt-get takes.
func (p AptPackage) String() string {
	if p.Version == "" {
		return p.Name
	}
	return p.Name + "=" + p.Version
}

// AptState is what dpkg says about the packages of this machine.
type AptState struct {
	installed map[string]string
	// native is the processor type of this machine, such as "amd64".
	native string
	// Unfinished are packages that an earlier installation left half done.
	// InstallCommands begin with finishing them. If that fails, a person runs
	// `sudo apt-get --fix-broken install`; say so in the preview.
	Unfinished []string
}

// Version is the installed version of a package, or "".
func (s AptState) Version(name string) string { return s.installed[s.key(name)] }

// key is name as dpkg lists it: a package of the processor type of this machine, or of
// every type ("all"), has no type in its name there, also when a person wrote one.
func (s AptState) key(name string) string {
	if base, arch, ok := strings.Cut(name, ":"); ok && (arch == dpkgArchAll || (arch == s.native && s.native != "")) {
		return base
	}
	return name
}

// Missing compares want with the machine. missing is not installed. other has a
// sentence for each package that is installed in another version than want names;
// a person decides about those.
func (s AptState) Missing(want ...AptPackage) (missing []AptPackage, other []string) {
	for _, p := range want {
		switch found := s.installed[s.key(p.Name)]; {
		case found == "":
			missing = append(missing, p)
		case p.Version != "" && found != p.Version:
			other = append(other, fmt.Sprintf("%s is installed in version %s, not %s", p.Name, found, p.Version))
		}
	}
	return missing, other
}

// Apt reads packages and gives the commands that install them. It never removes
// one and never puts an older version in place of a newer one. An undo of the kit
// leaves packages installed; say so in managed.Work.Stays.
type Apt struct {
	Host platform.HostReader
}

// State reads the packages of the machine. It needs no administrator.
func (a Apt) State(ctx context.Context) (AptState, error) {
	entries, err := dpkgList(ctx, a.Host)
	if err != nil {
		return AptState{}, err
	}
	s := AptState{installed: map[string]string{}}
	for _, e := range entries {
		s.native = e.native
		switch e.status {
		case dpkgInstalled:
			s.installed[e.name] = e.version
		case "half-installed", "unpacked", "half-configured", "triggers-awaited", "triggers-pending":
			s.Unfinished = append(s.Unfinished, e.name)
		}
	}
	slices.Sort(s.Unfinished)
	return s, nil
}

// dpkgEntry is one package. native is the processor type of the machine.
type dpkgEntry struct{ status, name, version, native string }

// dpkgList reads every package that dpkg knows, also one that is only half
// installed or removed. A package of another processor type has it in its name, as
// apt prints it.
func dpkgList(ctx context.Context, r platform.HostReader) ([]dpkgEntry, error) {
	native, err := r.Tool(ctx, dpkgTool, "--print-architecture")
	if err != nil {
		return nil, fmt.Errorf("read packages: %w", err)
	}
	native = strings.TrimSpace(native)
	text, err := r.Tool(ctx, dpkgQueryTool, "-W", "-f=${db:Status-Status}\t${Package}\t${Architecture}\t${Version}\n")
	if err != nil {
		return nil, fmt.Errorf("read packages: %w", err)
	}
	var entries []dpkgEntry
	installed := false
	for line := range strings.Lines(text) {
		f := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
		if len(f) != 4 {
			return nil, fmt.Errorf("read packages: %w: dpkg-query printed %q", platform.ErrProviderCommandFailed, strings.TrimSpace(line))
		}
		e := dpkgEntry{status: f[0], name: f[1], version: f[3], native: native}
		if f[2] != native && f[2] != dpkgArchAll {
			e.name += ":" + f[2]
		}
		installed = installed || e.status == dpkgInstalled
		entries = append(entries, e)
	}
	if !installed {
		return nil, fmt.Errorf("read packages: %w: dpkg lists no package", platform.ErrProviderCommandFailed)
	}
	return entries, nil
}

// Offered are the versions of a package that the sources of this machine offer,
// newest first. It reads the lists of the last `apt-get update` and changes
// nothing, so on a new machine, or before the kit adds a source, it can be empty.
func (a Apt) Offered(ctx context.Context, name string) ([]string, error) {
	if err := (AptPackage{Name: name}).check(); err != nil {
		return nil, err
	}
	text, err := a.Host.Tool(ctx, aptCacheTool, "madison", name)
	if err != nil {
		return nil, fmt.Errorf("look up %s: %w", name, err)
	}
	var versions []string
	for line := range strings.Lines(text) {
		f := strings.Split(line, "|")
		if len(f) < 3 {
			continue
		}
		if v := strings.TrimSpace(f[1]); v != "" && !slices.Contains(versions, v) {
			versions = append(versions, v)
		}
	}
	return versions, nil
}

// InstallCommands are the commands that install what is missing of want, in one
// run of apt, for managed.Work. The first ones finish installations that an
// earlier run left half done and read the package lists again. If one package is
// not offered, apt installs none. Files under /etc that somebody edited stay. With
// nothing missing there is no command. Look at State again afterwards.
func (s AptState) InstallCommands(want ...AptPackage) ([]contract.Command, error) {
	missing, err := s.toInstall(want)
	if err != nil || len(missing) == 0 {
		return nil, err
	}
	specs := make([]string, 0, len(missing))
	for _, p := range missing {
		specs = append(specs, p.String())
	}
	update := contract.Command{Argv: aptGet("update"), Dir: "/", EnvKeys: []string{}, Timeout: aptUpdateTimeout}
	return append(s.repair(), update, aptInstall(specs)), nil
}

// FinishCommands are the commands that finish the packages that an earlier run left
// half done, for managed.Work. Without any there is no command. InstallCommands
// begin with them already.
func (s AptState) FinishCommands() []contract.Command { return s.repair() }

// ConfiguredBefore says that dpkg configured a package once before, so that a half done
// installation of it is an update that was cut off, not a new installation.
func (a Apt) ConfiguredBefore(ctx context.Context, name string) (bool, error) {
	if err := (AptPackage{Name: name}).check(); err != nil {
		return false, err
	}
	text, err := a.Host.Tool(ctx, dpkgQueryTool, "-W", "-f=${Config-Version}", name)
	if err != nil {
		return false, fmt.Errorf("ask dpkg about %s: %w", name, err)
	}
	return strings.TrimSpace(text) != "", nil
}

// WouldInstall are the packages that apt would install new for want, with those that
// they need, as `apt-get --simulate` says. An upgrade of an installed package is not one
// of them: apt prints its installed version in brackets ("Inst NAME [OLD] (NEW ...)").
// It changes nothing and needs no administrator. known is false when apt cannot say it,
// such as before the first `apt-get update`.
func (a Apt) WouldInstall(ctx context.Context, want ...AptPackage) (names []string, known bool, err error) {
	specs := make([]string, 0, len(want))
	for _, p := range want {
		if err := p.check(); err != nil {
			return nil, false, err
		}
		specs = append(specs, p.String())
	}
	if len(specs) == 0 {
		return nil, true, nil
	}
	res, err := a.Host.RunTool(ctx, aptGet("install", append([]string{"--simulate", "--no-remove", "--"}, specs...)...)...)
	if err != nil {
		return nil, false, fmt.Errorf("ask apt what it would install: %w", err)
	}
	if res.ExitCode != 0 {
		return nil, false, nil
	}
	for line := range strings.Lines(res.Stdout) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "Inst" && (len(f) < 3 || !strings.HasPrefix(f[2], "[")) {
			names = append(names, f[1])
		}
	}
	return names, true, nil
}

// NotOffered are the packages of want that no source of this machine offers under
// this name, in any version. known is false when the machine has not read its package
// lists yet, and then it says nothing about a name. A package of another processor
// type is left out.
func (a Apt) NotOffered(ctx context.Context, want ...AptPackage) (none []string, known bool, err error) {
	const always = "apt" // every Ubuntu offers it
	argv := []string{aptCacheTool, "madison", always}
	for _, p := range want {
		if err := p.check(); err != nil {
			return nil, false, err
		}
		if !strings.Contains(p.Name, ":") {
			argv = append(argv, p.Name)
		}
	}
	res, err := a.Host.RunTool(ctx, argv...)
	if err != nil {
		return nil, false, fmt.Errorf("look up the packages: %w", err)
	}
	offered := map[string]bool{}
	for line := range strings.Lines(res.Stdout) {
		name, _, _ := strings.Cut(line, "|")
		offered[strings.TrimSpace(name)] = true
	}
	if !offered[always] {
		return nil, false, nil
	}
	for _, name := range argv[3:] {
		if !offered[name] {
			none = append(none, name)
		}
	}
	return none, true, nil
}

// toInstall are the packages of want that are missing. It refuses one that is
// installed in another version.
func (s AptState) toInstall(want []AptPackage) ([]AptPackage, error) {
	for _, p := range want {
		if err := p.check(); err != nil {
			return nil, err
		}
	}
	missing, other := s.Missing(want...)
	if len(other) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrAptOtherVersion, strings.Join(other, "; "))
	}
	return missing, nil
}

// repair is the command that finishes half finished packages, if there are any.
func (s AptState) repair() []contract.Command {
	if len(s.Unfinished) == 0 {
		return nil
	}
	return []contract.Command{{
		Argv: []string{dpkgTool, "--force-confdef", "--force-confold", "--configure", "-a"},
		Dir:  "/", EnvKeys: []string{}, PackageTransaction: true,
	}}
}

// AptFile is a package file from its maker, for a program that no source offers.
type AptFile struct {
	AptPackage
	// Path is a file that only administrators can change.
	Path   string
	SHA256 contract.Digest
}

// InstallFileCommands are the commands that install a package file, when it is the
// approved one. With the package installed there is no command. Name, version and
// checksum are all needed.
func (a Apt) InstallFileCommands(ctx context.Context, s AptState, f AptFile) ([]contract.Command, error) {
	if f.Version == "" || !filepath.IsAbs(f.Path) || filepath.Clean(f.Path) != f.Path {
		return nil, fmt.Errorf("%w: %s needs a version and an absolute path", ErrAptFile, f.Name)
	}
	missing, err := s.toInstall([]AptPackage{f.AptPackage})
	if err != nil || len(missing) == 0 {
		return nil, err
	}
	if err := a.checkFile(ctx, f); err != nil {
		return nil, err
	}
	return append(s.repair(), aptInstall([]string{f.Path})), nil
}

// checkFile compares the file with f. Only administrators can write to it, so it
// stays the same until apt reads it.
func (a Apt) checkFile(ctx context.Context, f AptFile) error {
	if err := platform.CheckTrustedAncestors(filepath.Dir(a.Host.Path(f.Path))); err != nil {
		return fmt.Errorf("%w: %w", ErrAptFile, err)
	}
	entry, found, err := a.Host.File(f.Path)
	if err != nil {
		return fmt.Errorf("read %s: %w", f.Path, err)
	}
	switch {
	case !found || entry.Kind != contract.StateFileRegular:
		return fmt.Errorf("%w: %s is not a file", ErrAptFile, f.Path)
	case entry.UID != os.Geteuid() || entry.Mode&0o022 != 0:
		return fmt.Errorf("%w: other accounts can change %s", ErrAptFile, f.Path)
	case f.SHA256 == "" || entry.Digest != f.SHA256:
		return fmt.Errorf("%w: the SHA-256 of %s is %s, not %s", ErrAptFile, f.Path, entry.Digest, f.SHA256)
	}
	for field, want := range map[string]string{"Package": f.Name, "Version": f.Version} {
		text, err := a.Host.Tool(ctx, dpkgDebTool, "-f", f.Path, field)
		if err != nil {
			return fmt.Errorf("read %s: %w", f.Path, err)
		}
		if got := strings.TrimSpace(text); got != want {
			return fmt.Errorf("%w: its %s is %q, not %q", ErrAptFile, field, got, want)
		}
	}
	return nil
}

func aptInstall(specs []string) contract.Command {
	argv := append(aptGet("install", "--yes", "--no-remove",
		"-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "--"), specs...)
	return contract.Command{Argv: argv, Dir: "/", EnvKeys: []string{}, PackageTransaction: true}
}

// aptGet is apt-get with the options that every call has. Ubuntu installs its
// security updates in the background; the kit waits up to five minutes for them.
func aptGet(verb string, more ...string) []string {
	return append([]string{aptGetTool, "-q", "-o", "DPkg::Lock::Timeout=300", "-o", "Dpkg::Use-Pty=0", verb}, more...)
}

// AptPinPath is the file with the fixed versions of one part.
func AptPinPath(unit contract.UnitID) string {
	return filepath.Join(aptPreferencesFolder, "90-agent-workstation-kit-"+unit.String())
}

// AptPins is the content of that file: apt keeps these packages at their version.
// It returns nil when none has a version. A package with a fixed version gets no
// security updates either, so fix only what must not move, and say so.
func AptPins(packages ...AptPackage) ([]byte, error) {
	var b strings.Builder
	for _, p := range packages {
		if err := p.check(); err != nil {
			return nil, err
		}
		if p.Version != "" {
			b.WriteString("\nPackage: " + p.Name + "\nPin: version " + p.Version + "\nPin-Priority: " + aptPinPriority + "\n")
		}
	}
	if b.Len() == 0 {
		return nil, nil
	}
	return []byte("# Written by wskit. These packages stay at one version.\n" + b.String()), nil
}
