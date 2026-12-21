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
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys and managed block markers for the mcp unit.
const (
	ConfigKeyEnabled             contract.ConfigKey = "mcp.enabled"
	ConfigKeyAdd                 contract.ConfigKey = "mcp.add"
	ConfigKeyRemove              contract.ConfigKey = "mcp.remove"
	ConfigKeyAllowChatConnectors contract.ConfigKey = "mcp.allow_chat_connectors"

	BlockID contract.BlockID = "wskit-mcp"
)

// Server kinds, transports, and managed block markers.
const (
	BlockBegin = "# BEGIN wskit-mcp"
	BlockEnd   = "# END wskit-mcp"

	KindCoding        = "coding"
	KindChatConnector = "chat-connector"

	TransportStdio = "stdio"
	TransportHTTP  = "http"

	defaultCatalogFile = "registry/mcp.toml"
	msgEmptyServerID   = "server id must not be empty"
)

var (
	serverIDPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	exactSemverRegex    = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?$`)
	npmPackageNameRegex = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	floatingTagTokens   = []string{"@latest", "@next", "@canary", "@beta", "@alpha"}
)

// Server describes one reviewed MCP server entry in registry/mcp.toml.
type Server struct {
	ID             string   `toml:"id"`
	Kind           string   `toml:"kind"`
	Transport      string   `toml:"transport"`
	Command        string   `toml:"command"`
	Args           []string `toml:"args"`
	URL            string   `toml:"url"`
	Version        string   `toml:"version"`
	DefaultEnabled bool     `toml:"default_enabled"`
	RequiresSignIn bool     `toml:"requires_signin"`
	SignInNote     string   `toml:"signin_note"`
	Source         string   `toml:"source"`
	Purpose        string   `toml:"purpose"`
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
			if strings.TrimSpace(s.Command) == "" {
				return nil, fmt.Errorf("%w: stdio server %q missing command", ErrInvalidConfig, s.ID)
			}
			if !exactSemverRegex.MatchString(s.Version) {
				return nil, fmt.Errorf("%w: stdio server %q version %q is not exact SemVer", ErrUnpinnedVersion, s.ID, s.Version)
			}
			if err := validateStdioPinArgs(s); err != nil {
				return nil, err
			}
		case TransportHTTP:
			u, err := url.Parse(strings.TrimSpace(s.URL))
			if err != nil || u.Scheme != "https" || u.Hostname() == "" {
				return nil, fmt.Errorf("%w: http server %q requires valid https URL", ErrInvalidConfig, s.ID)
			}
		default:
			return nil, fmt.Errorf("%w: server %q has unsupported transport %q", ErrInvalidConfig, s.ID, s.Transport)
		}
		byID[s.ID] = s
	}
	return &Catalog{
		SchemaVersion: rc.SchemaVersion,
		Servers:       rc.Servers,
		byID:          byID,
	}, nil
}

// LoadDefaultCatalog loads the embedded registry/mcp.toml.
func LoadDefaultCatalog() (*Catalog, error) {
	raw, err := fs.ReadFile(wskit.RegistryFS(), defaultCatalogFile)
	if err != nil {
		return nil, fmt.Errorf("read embedded %s: %w", defaultCatalogFile, err)
	}
	return ParseCatalog(raw)
}

// Manifest is the persisted machine MCP selection file (~/.config/wskit/mcp.toml),
// recording both enabled servers and per-home kit-owned server IDs so a newly
// added home with a user-defined server of the same ID still collides and refuses.
type Manifest struct {
	SchemaVersion int                 `toml:"schema_version"`
	Enabled       []string            `toml:"enabled"`
	OwnedByHome   map[string][]string `toml:"owned_by_home,omitempty"`
}

// ParseManifestState decodes an existing ~/.config/wskit/mcp.toml file.
func ParseManifestState(raw []byte) (Manifest, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return Manifest{SchemaVersion: 1, OwnedByHome: map[string][]string{}}, nil
	}
	var m Manifest
	if _, err := toml.Decode(string(raw), &m); err != nil {
		return Manifest{}, fmt.Errorf("%w: decode mcp manifest: %w", ErrInvalidConfig, err)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(m.Enabled))
	for _, id := range m.Enabled {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	slices.Sort(out)
	m.Enabled = out
	if m.OwnedByHome == nil {
		m.OwnedByHome = map[string][]string{}
	}
	return m, nil
}

// ParseManifest decodes the enabled server list from ~/.config/wskit/mcp.toml.
func ParseManifest(raw []byte) ([]string, error) {
	m, err := ParseManifestState(raw)
	if err != nil {
		return nil, err
	}
	return m.Enabled, nil
}

// Config holds the resolved MCP server selection and policy flags.
type Config struct {
	Enabled             []string
	AllowChatConnectors bool
}

// ParseConfig resolves the target enabled MCP server list from existingManifest
// plus mcp.enabled, mcp.add, mcp.remove, and mcp.allow_chat_connectors.
// AC-2: chat-account connectors are off by default unless explicitly enabled.
func ParseConfig(cat *Catalog, existingManifest []string, cfg map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	if cat == nil {
		return Config{}, nil, fmt.Errorf("%w: mcp catalog is nil", ErrInvalidConfig)
	}
	var nonDefaults []contract.ConfigKey

	allowChat := false
	if rawChat, ok := cfg[ConfigKeyAllowChatConnectors]; ok {
		switch strings.ToLower(strings.TrimSpace(rawChat)) {
		case "on", "true":
			allowChat = true
			nonDefaults = append(nonDefaults, ConfigKeyAllowChatConnectors)
		case "off", "false":
			allowChat = false
		default:
			return Config{}, nil, &ValidationError{Field: ConfigKeyAllowChatConnectors, Message: fmt.Sprintf("invalid allow_chat_connectors %q (want on or off)", rawChat)}
		}
	}

	selected := map[string]bool{}
	if rawEnabled, hasEnabled := cfg[ConfigKeyEnabled]; hasEnabled {
		for _, part := range strings.Split(rawEnabled, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if _, ok := cat.Lookup(id); !ok {
				return Config{}, nil, fmt.Errorf("%w: %q", ErrUnknownServer, id)
			}
			selected[id] = true
		}
		nonDefaults = append(nonDefaults, ConfigKeyEnabled)
	} else {
		for _, id := range existingManifest {
			selected[id] = true
		}
	}

	if rawAdd, hasAdd := cfg[ConfigKeyAdd]; hasAdd {
		id := strings.TrimSpace(rawAdd)
		if id == "" {
			return Config{}, nil, &ValidationError{Field: ConfigKeyAdd, Message: msgEmptyServerID}
		}
		if _, ok := cat.Lookup(id); !ok {
			return Config{}, nil, fmt.Errorf("%w: %q", ErrUnknownServer, id)
		}
		selected[id] = true
		nonDefaults = append(nonDefaults, ConfigKeyAdd)
	}

	if rawRemove, hasRemove := cfg[ConfigKeyRemove]; hasRemove {
		id := strings.TrimSpace(rawRemove)
		if id == "" {
			return Config{}, nil, &ValidationError{Field: ConfigKeyRemove, Message: msgEmptyServerID}
		}
		if _, ok := cat.Lookup(id); !ok {
			return Config{}, nil, fmt.Errorf("%w: %q", ErrUnknownServer, id)
		}
		delete(selected, id)
		nonDefaults = append(nonDefaults, ConfigKeyRemove)
	}

	enabled := make([]string, 0, len(selected))
	for id := range selected {
		enabled = append(enabled, id)
	}
	slices.Sort(enabled)

	for _, id := range enabled {
		srv, ok := cat.Lookup(id)
		if !ok {
			return Config{}, nil, fmt.Errorf("%w: %q", ErrUnknownServer, id)
		}
		if srv.Kind == KindChatConnector && !allowChat {
			return Config{}, nil, fmt.Errorf("%w: %q requires %s=on", ErrChatConnectorDisabled, id, ConfigKeyAllowChatConnectors)
		}
	}

	return Config{Enabled: enabled, AllowChatConnectors: allowChat}, nonDefaults, nil
}

// RenderManifestState renders the deterministic ~/.config/wskit/mcp.toml file
// including per-home kit-owned server IDs.
func RenderManifestState(enabled []string, ownedByHome map[string][]string) []byte {
	sorted := slices.Clone(enabled)
	slices.Sort(sorted)
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (mcp unit, EPC-012).\n")
	b.WriteString("schema_version = 1\n")
	if len(sorted) == 0 {
		b.WriteString("enabled = []\n")
	} else {
		b.WriteString("enabled = [\n")
		for _, id := range sorted {
			b.WriteString("  " + fmt.Sprintf("%q", id) + ",\n")
		}
		b.WriteString("]\n")
	}
	if len(ownedByHome) > 0 {
		homes := make([]string, 0, len(ownedByHome))
		for h := range ownedByHome {
			homes = append(homes, h)
		}
		slices.Sort(homes)
		b.WriteString("\n[owned_by_home]\n")
		for _, h := range homes {
			ids := slices.Clone(ownedByHome[h])
			slices.Sort(ids)
			quoted := make([]string, len(ids))
			for i, id := range ids {
				quoted[i] = fmt.Sprintf("%q", id)
			}
			b.WriteString(fmt.Sprintf("%q", h) + " = [" + strings.Join(quoted, ", ") + "]\n")
		}
	}
	return []byte(b.String())
}

// RenderManifest renders ~/.config/wskit/mcp.toml without per-home ownership entries.
func RenderManifest(enabled []string) []byte {
	return RenderManifestState(enabled, nil)
}

// MergeClaudeJSON merges the managed MCP servers into Claude's ~/.claude.json,
// refuses ID collisions with user-defined servers not previously owned in this
// specific home, handles top-level null and {"mcpServers": null} safely, and
// preserves unrelated JSON keys and exact numbers via json.RawMessage.
func MergeClaudeJSON(existing []byte, servers []Server, previouslyOwnedInHome, removedIDs []string) ([]byte, error) {
	root := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &root); err != nil {
			return nil, fmt.Errorf("%w: parse claude json: %w", ErrInvalidConfig, err)
		}
		if root == nil {
			return nil, fmt.Errorf("%w: claude json root must be an object, not null", ErrInvalidConfig)
		}
	}

	mcpMap := map[string]json.RawMessage{}
	if rawMCP, ok := root["mcpServers"]; ok && len(bytes.TrimSpace(rawMCP)) > 0 {
		if err := json.Unmarshal(rawMCP, &mcpMap); err != nil {
			return nil, fmt.Errorf("%w: parse claude mcpServers: %w", ErrInvalidConfig, err)
		}
		if mcpMap == nil {
			mcpMap = map[string]json.RawMessage{}
		}
	}

	prevSet := make(map[string]bool, len(previouslyOwnedInHome))
	for _, id := range previouslyOwnedInHome {
		prevSet[id] = true
	}
	for _, id := range removedIDs {
		if prevSet[id] {
			delete(mcpMap, id)
		}
	}
	for _, s := range servers {
		if _, exists := mcpMap[s.ID]; exists && !prevSet[s.ID] {
			return nil, fmt.Errorf("%w: claude mcpServers already defines user server %q", ErrServerCollision, s.ID)
		}
		var entry map[string]any
		if s.Transport == TransportStdio {
			entry = map[string]any{
				"command": s.Command,
				"args":    s.Args,
			}
		} else {
			entry = map[string]any{
				"type": "http",
				"url":  s.URL,
			}
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			return nil, fmt.Errorf("marshal claude mcp entry %s: %w", s.ID, err)
		}
		mcpMap[s.ID] = encoded
	}

	mcpRaw, err := json.Marshal(mcpMap)
	if err != nil {
		return nil, fmt.Errorf("marshal claude mcpServers: %w", err)
	}
	root["mcpServers"] = mcpRaw

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal claude json: %w", err)
	}
	out = append(out, '\n')
	if err := ValidateClaudeJSON(out); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateClaudeJSON verifies that complete rendered Claude JSON parses cleanly.
func ValidateClaudeJSON(data []byte) error {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil || root == nil {
		return fmt.Errorf("%w: invalid rendered claude json: %w", ErrInvalidConfig, err)
	}
	return nil
}

// MergeClaudeSettingsJSON merges disableClaudeAiConnectors (!allowChatConnectors,
// AC-2) into Claude Code's settings.json while preserving all unrelated keys
// and exact JSON numbers via json.RawMessage.
func MergeClaudeSettingsJSON(existing []byte, allowChatConnectors bool) ([]byte, error) {
	root := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &root); err != nil {
			return nil, fmt.Errorf("%w: parse claude settings.json: %w", ErrInvalidConfig, err)
		}
		if root == nil {
			return nil, fmt.Errorf("%w: claude settings.json root must be an object, not null", ErrInvalidConfig)
		}
	}
	flagBytes, err := json.Marshal(!allowChatConnectors)
	if err != nil {
		return nil, fmt.Errorf("marshal disableClaudeAiConnectors: %w", err)
	}
	root["disableClaudeAiConnectors"] = flagBytes
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal claude settings.json: %w", err)
	}
	out = append(out, '\n')
	if err := ValidateClaudeSettingsJSON(out, !allowChatConnectors); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateClaudeSettingsJSON parses complete Claude settings.json and verifies
// disableClaudeAiConnectors equals wantDisabled (AC-2).
func ValidateClaudeSettingsJSON(data []byte, wantDisabled bool) error {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil || root == nil {
		return fmt.Errorf("%w: invalid rendered claude settings.json: %w", ErrInvalidConfig, err)
	}
	rawFlag, ok := root["disableClaudeAiConnectors"]
	if !ok {
		return fmt.Errorf("%w: claude settings.json missing disableClaudeAiConnectors", ErrInvalidConfig)
	}
	var got bool
	if err := json.Unmarshal(rawFlag, &got); err != nil {
		return fmt.Errorf("%w: invalid disableClaudeAiConnectors: %w", ErrInvalidConfig, err)
	}
	if got != wantDisabled {
		return fmt.Errorf("%w: disableClaudeAiConnectors=%v, want %v", ErrInvalidConfig, got, wantDisabled)
	}
	return nil
}

// CheckCodexCollisions parses existing Codex TOML outside the kit-managed block
// and refuses any server ID that collides with a user-defined [mcp_servers.<id>].
func CheckCodexCollisions(existing string, servers []Server) error {
	stripped, err := stripManagedBlock(existing)
	if err != nil {
		return err
	}
	if strings.TrimSpace(stripped) == "" {
		return nil
	}
	var parsed struct {
		MCPServers map[string]any `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(stripped, &parsed); err != nil {
		return fmt.Errorf("%w: parse existing codex toml: %w", ErrInvalidConfig, err)
	}
	for _, s := range servers {
		if _, exists := parsed.MCPServers[s.ID]; exists {
			return fmt.Errorf("%w: codex config already defines user [mcp_servers.%s]", ErrServerCollision, s.ID)
		}
	}
	return nil
}

// ValidateCodexTOML verifies that the complete rendered Codex TOML parses cleanly.
func ValidateCodexTOML(data []byte) error {
	var parsed map[string]any
	if _, err := toml.Decode(string(data), &parsed); err != nil {
		return fmt.Errorf("%w: invalid rendered codex toml: %w", ErrInvalidConfig, err)
	}
	return nil
}

func stripManagedBlock(content string) (string, error) {
	lines := strings.SplitAfter(content, "\n")
	idx := findMarkerLines(lines, BlockID)
	switch len(idx) {
	case 0:
		return content, nil
	case 2:
		if strings.TrimRight(lines[idx[0]], "\r\n") != BlockBegin || strings.TrimRight(lines[idx[1]], "\r\n") != BlockEnd {
			return "", fmt.Errorf("%w: unexpected marker text", ErrInvalidMarkers)
		}
		return strings.Join(lines[:idx[0]], "") + strings.Join(lines[idx[1]+1:], ""), nil
	default:
		return "", fmt.Errorf("%w: found %d marker lines for %s", ErrInvalidMarkers, len(idx), BlockID)
	}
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
			case arg == "-p" || arg == "--package":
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
			case arg == "--":
				if !hasExplicitPkgFlag && i+1 < len(s.Args) {
					pkgSpecs = append(pkgSpecs, s.Args[i+1])
				}
				i = len(s.Args)
			case strings.HasPrefix(arg, "-"):
				return fmt.Errorf("%w: unsupported npx flag %q for %q", ErrUnpinnedVersion, arg, s.ID)
			default:
				if !hasExplicitPkgFlag {
					pkgSpecs = append(pkgSpecs, arg)
				}
				i = len(s.Args)
			}
		}
		if len(pkgSpecs) == 0 {
			return fmt.Errorf("%w: npx invocation for %q missing package specifier", ErrUnpinnedVersion, s.ID)
		}
		matchedPrimary := false
		for _, spec := range pkgSpecs {
			lastAt := strings.LastIndex(spec, "@")
			if lastAt <= 0 || lastAt == len(spec)-1 {
				return fmt.Errorf("%w: npx package specifier %q for %q must carry an exact @version pin", ErrUnpinnedVersion, spec, s.ID)
			}
			pkgName := spec[:lastAt]
			if !npmPackageNameRegex.MatchString(pkgName) || strings.Contains(pkgName, "..") {
				return fmt.Errorf("%w: npx package name %q for %q must be a strict npm registry package name", ErrUnpinnedVersion, pkgName, s.ID)
			}
			ver := spec[lastAt+1:]
			if !exactSemverRegex.MatchString(ver) {
				return fmt.Errorf("%w: npx package specifier %q for %q has non-exact version %q", ErrUnpinnedVersion, spec, s.ID, ver)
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

// RenderCodexManagedBlock builds the managed TOML block for ~/.codex/config.toml.
func RenderCodexManagedBlock(servers []Server) contract.ManagedBlock {
	var b strings.Builder
	for _, s := range servers {
		b.WriteString("[mcp_servers." + s.ID + "]\n")
		if s.Transport == TransportStdio {
			b.WriteString("command = " + fmt.Sprintf("%q", s.Command) + "\n")
			quotedArgs := make([]string, len(s.Args))
			for i, a := range s.Args {
				quotedArgs[i] = fmt.Sprintf("%q", a)
			}
			b.WriteString("args = [" + strings.Join(quotedArgs, ", ") + "]\n")
		} else {
			b.WriteString("url = " + fmt.Sprintf("%q", s.URL) + "\n")
		}
	}
	return contract.ManagedBlock{
		ID:    BlockID,
		Begin: BlockBegin,
		End:   BlockEnd,
		Body:  b.String(),
	}
}

// ApplyManagedBlock computes the exact resulting file bytes when b is ensured
// in existing (matching internal/engine/block.go:67-70 semantics).
func ApplyManagedBlock(existing string, b contract.ManagedBlock) (string, error) {
	body := b.Body
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	block := b.Begin + "\n" + body + b.End + "\n"
	lines := strings.SplitAfter(existing, "\n")
	if existing == "" {
		lines = nil
	}
	idx := findMarkerLines(lines, b.ID)
	switch len(idx) {
	case 0:
		if len(existing) > 0 && !strings.HasSuffix(existing, "\n") {
			return existing + "\n" + block, nil
		}
		return existing + block, nil
	case 2:
		if strings.TrimRight(lines[idx[0]], "\r\n") != b.Begin || strings.TrimRight(lines[idx[1]], "\r\n") != b.End {
			return "", fmt.Errorf("%w: unexpected marker text", ErrInvalidMarkers)
		}
		if !strings.HasSuffix(lines[idx[1]], "\n") {
			block = strings.TrimSuffix(block, "\n")
		}
		return strings.Join(lines[:idx[0]], "") + block + strings.Join(lines[idx[1]+1:], ""), nil
	default:
		return "", fmt.Errorf("%w: found %d marker lines for %s", ErrInvalidMarkers, len(idx), b.ID)
	}
}

// ExtractManagedBlock returns the body between BlockBegin and BlockEnd.
func ExtractManagedBlock(content string) (body string, found bool, err error) {
	lines := strings.SplitAfter(content, "\n")
	idx := findMarkerLines(lines, BlockID)
	switch len(idx) {
	case 0:
		return "", false, nil
	case 2:
		if strings.TrimRight(lines[idx[0]], "\r\n") != BlockBegin || strings.TrimRight(lines[idx[1]], "\r\n") != BlockEnd {
			return "", false, fmt.Errorf("%w: unexpected marker text", ErrInvalidMarkers)
		}
		return strings.Join(lines[idx[0]+1:idx[1]], ""), true, nil
	default:
		return "", false, fmt.Errorf("%w: found %d marker lines for %s", ErrInvalidMarkers, len(idx), BlockID)
	}
}

func findMarkerLines(lines []string, id contract.BlockID) []int {
	var idx []int
	word := string(id)
	for i, l := range lines {
		if slices.Contains(strings.Fields(l), word) {
			idx = append(idx, i)
		}
	}
	return idx
}
