package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
)

// Server kinds and transports.
const (
	KindCoding        = "coding"
	KindChatConnector = "chat-connector"

	TransportStdio = "stdio"
	TransportHTTP  = "http"

	defaultCatalogFile = "registry/mcp.toml"

	// The two names of the option with which npx loads a package.
	npxPackage      = "--package"
	npxPackageShort = "-p"
)

var (
	serverIDPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	exactSemverRegex    = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?$`)
	npmPackageNameRegex = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	programNamePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	floatingTagTokens   = []string{"@latest", "@next", "@canary", "@beta", "@alpha"}
)

// Server describes one reviewed MCP server entry in registry/mcp.toml.
type Server struct {
	ID        string   `toml:"id"`
	Kind      string   `toml:"kind"`
	Transport string   `toml:"transport"`
	Command   string   `toml:"command"`
	Args      []string `toml:"args"`
	URL       string   `toml:"url"`
	Version   string   `toml:"version"`
	// EarlierVersions are the versions that an earlier wskit wrote. An entry with
	// one of them is still known as an entry of the kit.
	EarlierVersions []string `toml:"earlier_versions"`
	DefaultEnabled  bool     `toml:"default_enabled"`
	RequiresSignIn  bool     `toml:"requires_signin"`
	SignInNote      string   `toml:"signin_note"`
	Source          string   `toml:"source"`
	Purpose         string   `toml:"purpose"`
}

// entry is what the kit writes about a server, whatever the program calls it.
type entry struct {
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	URL     string   `json:"url,omitempty"`
}

// value is the entry as one text, for the journal.
func (e entry) value() string { return string(encodeJSON(e)) }

// encodeJSON is the JSON of texts and of maps and lists of them. Nothing in them
// can fail to encode.
func encodeJSON(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}

// entry is the entry with the version of the catalog.
func (s Server) entry() entry { return s.entryAt(s.Version) }

func (s Server) entryAt(version string) entry {
	if s.Transport == TransportHTTP {
		return entry{URL: s.URL}
	}
	e := entry{Command: s.Command}
	for _, arg := range s.Args {
		if name, ok := strings.CutSuffix(arg, "@"+s.Version); ok {
			arg = name + "@" + version
		}
		e.Args = append(e.Args, arg)
	}
	return e
}

// entries are the entry that the kit writes now, and then those of earlier versions.
func (s Server) entries() []entry {
	out := []entry{s.entry()}
	for _, version := range s.EarlierVersions {
		out = append(out, s.entryAt(version))
	}
	return out
}

// known returns the entry with this value, if the kit writes it now or did so in
// an earlier version.
func (s Server) known(value string) (entry, bool) {
	for _, e := range s.entries() {
		if e.value() == value {
			return e, true
		}
	}
	return entry{}, false
}

// Catalog holds the validated MCP server catalog keyed by server ID.
type Catalog struct {
	SchemaVersion int
	Servers       []Server
	byID          map[string]Server
}

// Lookup returns the catalog entry for id.
func (c *Catalog) Lookup(id string) (Server, bool) {
	if c == nil {
		return Server{}, false
	}
	s, ok := c.byID[id]
	return s, ok
}

// Names returns the names of all servers, sorted.
func (c *Catalog) Names() []string {
	names := make([]string, 0, len(c.Servers))
	for _, s := range c.Servers {
		names = append(names, s.ID)
	}
	slices.Sort(names)
	return names
}

type rawCatalog struct {
	SchemaVersion int      `toml:"schema_version"`
	Servers       []Server `toml:"mcp_server"`
}

// ParseCatalog decodes and strictly validates registry/mcp.toml.
// AC-1: stdio servers must be pinned to an exact SemVer version and carry that
// exact pin in their command args (never @latest or unpinned package specs).
// AC-2: chat-connector entries must never have default_enabled = true.
func ParseCatalog(raw []byte) (*Catalog, error) {
	var rc rawCatalog
	md, err := toml.Decode(string(raw), &rc)
	if err != nil {
		return nil, fmt.Errorf("%w: decode mcp catalog: %w", ErrInvalidConfig, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("%w: mcp catalog has unknown keys: %v", ErrInvalidConfig, undecoded)
	}
	if rc.SchemaVersion != 1 {
		return nil, fmt.Errorf("%w: mcp catalog schema_version=%d, want 1", ErrInvalidConfig, rc.SchemaVersion)
	}
	byID := make(map[string]Server, len(rc.Servers))
	for _, s := range rc.Servers {
		if !serverIDPattern.MatchString(s.ID) {
			return nil, fmt.Errorf("%w: invalid server id %q", ErrInvalidConfig, s.ID)
		}
		if _, dup := byID[s.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate server id %q", ErrInvalidConfig, s.ID)
		}
		if s.Kind != KindCoding && s.Kind != KindChatConnector {
			return nil, fmt.Errorf("%w: server %q has unsupported kind %q", ErrInvalidConfig, s.ID, s.Kind)
		}
		if s.Kind == KindChatConnector && s.DefaultEnabled {
			return nil, fmt.Errorf("%w: chat-connector %q must not be default_enabled", ErrChatConnectorDisabled, s.ID)
		}
		switch s.Transport {
		case TransportStdio:
			if err := validateStdio(s); err != nil {
				return nil, err
			}
		case TransportHTTP:
			// Nothing in an address may be a secret, because the kit writes it down.
			u, err := url.Parse(strings.TrimSpace(s.URL))
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return nil, fmt.Errorf("%w: http server %q requires a plain https URL", ErrInvalidConfig, s.ID)
			}
		default:
			return nil, fmt.Errorf("%w: server %q has unsupported transport %q", ErrInvalidConfig, s.ID, s.Transport)
		}
		byID[s.ID] = s
	}
	return &Catalog{SchemaVersion: rc.SchemaVersion, Servers: rc.Servers, byID: byID}, nil
}

// LoadDefaultCatalog loads the embedded registry/mcp.toml.
func LoadDefaultCatalog() (*Catalog, error) {
	raw, err := fs.ReadFile(wskit.RegistryFS(), defaultCatalogFile)
	if err != nil {
		return nil, fmt.Errorf("read embedded %s: %w", defaultCatalogFile, err)
	}
	return ParseCatalog(raw)
}

func validateStdio(s Server) error {
	if strings.TrimSpace(s.Command) == "" {
		return fmt.Errorf("%w: stdio server %q missing command", ErrInvalidConfig, s.ID)
	}
	for _, version := range append([]string{s.Version}, s.EarlierVersions...) {
		if !exactSemverRegex.MatchString(version) {
			return fmt.Errorf("%w: stdio server %q version %q is not exact SemVer", ErrUnpinnedVersion, s.ID, version)
		}
	}
	return validateStdioPinArgs(s)
}

func validateStdioPinArgs(s Server) error {
	wantSuffix := "@" + s.Version
	for _, arg := range s.Args {
		lower := strings.ToLower(arg)
		for _, flt := range floatingTagTokens {
			if strings.HasSuffix(lower, flt) {
				return fmt.Errorf("%w: stdio server %q arg %q uses floating tag", ErrUnpinnedVersion, s.ID, arg)
			}
		}
	}
	// For npx runners, restrict to safe known flags and validate EVERY -p/--package
	// specifier (plus the positional package specifier when -p is not used).
	cmdBase := strings.ToLower(s.Command)
	if cmdBase == "npx" || strings.HasSuffix(cmdBase, "/npx") {
		var pkgSpecs []string
		hasExplicitPkgFlag := false
		for i := 0; i < len(s.Args); i++ {
			arg := s.Args[i]
			switch {
			case arg == "-y" || arg == "--yes" || arg == "-q" || arg == "--quiet" || arg == "--no-install":
				continue
			case arg == npxPackageShort || arg == npxPackage:
				hasExplicitPkgFlag = true
				if i+1 >= len(s.Args) {
					return fmt.Errorf("%w: npx %s missing package specifier for %q", ErrUnpinnedVersion, arg, s.ID)
				}
				i++
				pkgSpecs = append(pkgSpecs, s.Args[i])
			case strings.HasPrefix(arg, "-p="):
				hasExplicitPkgFlag = true
				pkgSpecs = append(pkgSpecs, strings.TrimPrefix(arg, "-p="))
			case strings.HasPrefix(arg, "--package="):
				hasExplicitPkgFlag = true
				pkgSpecs = append(pkgSpecs, strings.TrimPrefix(arg, "--package="))
			case arg == "--" && i+1 < len(s.Args) && !strings.HasPrefix(s.Args[i+1], "-"):
				// The next argument is the package or the program.
			case strings.HasPrefix(arg, "-"):
				return fmt.Errorf("%w: unsupported npx flag %q for %q", ErrUnpinnedVersion, arg, s.ID)
			default:
				switch {
				case !hasExplicitPkgFlag:
					pkgSpecs = append(pkgSpecs, arg)
				case !programNamePattern.MatchString(arg):
					return fmt.Errorf("%w: %q for %q is not the name of a program in its packages", ErrUnpinnedVersion, arg, s.ID)
				}
				if err := checkLaterArgs(s.ID, s.Args[i+1:]); err != nil {
					return err
				}
				i = len(s.Args)
			}
		}
		if len(pkgSpecs) == 0 {
			return fmt.Errorf("%w: npx invocation for %q missing package specifier", ErrUnpinnedVersion, s.ID)
		}
		matchedPrimary := false
		for _, spec := range pkgSpecs {
			ver, err := pinnedVersion(s.ID, spec)
			if err != nil {
				return err
			}
			if ver == s.Version {
				matchedPrimary = true
			}
		}
		if !matchedPrimary {
			return fmt.Errorf("%w: npx package specifiers %v for %q do not include catalog version %s", ErrUnpinnedVersion, pkgSpecs, s.ID, wantSuffix)
		}
		return nil
	}
	return fmt.Errorf("%w: stdio server %q uses unsupported runner command %q (expected npx)", ErrUnpinnedVersion, s.ID, s.Command)
}

// checkLaterArgs checks what follows the package. A server can load more packages
// from there, so each argument is a package with an exact version, or an option
// that names none. The value of an option stands behind "=", because a single word
// can be the name of a package.
func checkLaterArgs(id string, args []string) error {
	for _, arg := range args {
		spec := arg
		if strings.HasPrefix(arg, "-") {
			name, value, _ := strings.Cut(arg, "=")
			if name != npxPackageShort && name != npxPackage && !strings.ContainsAny(value, "@/:") {
				continue
			}
			spec = value
		}
		if _, err := pinnedVersion(id, spec); err != nil {
			return err
		}
	}
	return nil
}

// pinnedVersion returns the version of a package of the npm registry. It must be an
// exact one.
func pinnedVersion(id, spec string) (string, error) {
	lastAt := strings.LastIndex(spec, "@")
	if lastAt <= 0 || lastAt == len(spec)-1 {
		return "", fmt.Errorf("%w: npx package specifier %q for %q must carry an exact @version pin", ErrUnpinnedVersion, spec, id)
	}
	name, version := spec[:lastAt], spec[lastAt+1:]
	if !npmPackageNameRegex.MatchString(name) || strings.Contains(name, "..") {
		return "", fmt.Errorf("%w: npx package name %q for %q must be a strict npm registry package name", ErrUnpinnedVersion, name, id)
	}
	if !exactSemverRegex.MatchString(version) {
		return "", fmt.Errorf("%w: npx package specifier %q for %q has non-exact version %q", ErrUnpinnedVersion, spec, id, version)
	}
	return version, nil
}
