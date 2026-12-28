package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Names in the settings files of the programs.
const (
	jsonGroup     = "mcpServers"
	tomlGroup     = "mcp_servers"
	connectorsOff = "disableClaudeAiConnectors"

	keyCommand   = "command"
	keyArgs      = "args"
	keyURL       = "url"
	keyServerURL = "serverUrl"
	keyType      = "type"
	keyEnv       = "env"
	keyEnabled   = "enabled"  // Codex
	keyDisabled  = "disabled" // agy
	// Codex and Grok.
	keyStartTimeout = "startup_timeout_sec"
	keyToolTimeout  = "tool_timeout_sec"

	agyFile    = "mcp_config.json"
	grokFolder = ".grok"
	tomlExt    = ".toml"
)

// Values of a setting. An empty value is something that is not there.
const (
	valueNone  = ""
	valueThere = "there"
	valueOn    = "true"
	// valueOther starts the value of something that the kit does not know. A digest
	// follows, because what stands there can hold a secret, and the journal keeps
	// every value that it sees.
	valueOther = "other:"
)

func isOther(value string) bool { return strings.HasPrefix(value, valueOther) }

func otherValue(v any) string {
	sum := sha256.Sum256(encodeJSON(v))
	return valueOther + hex.EncodeToString(sum[:])
}

// placeKind says what a key of the provider names.
type placeKind int

const (
	placeFolder placeKind = iota
	placeFile
	placeGroup
	placeServer
	placeConnectors
)

// place is one thing that the part changes: a folder, a file, the group of the
// servers in a JSON file, one server, or the switch of the connectors.
type place struct {
	kind placeKind
	path string
	id   string // of a server
}

func groupOf(path string) string {
	if strings.HasSuffix(path, tomlExt) {
		return tomlGroup
	}
	return jsonGroup
}

func (p place) key() contract.StateKey {
	switch p.kind {
	case placeFolder:
		return contract.StateKey(p.path + "/")
	case placeGroup:
		return contract.StateKey(p.path + "#" + jsonGroup)
	case placeServer:
		return contract.StateKey(p.path + "#" + groupOf(p.path) + "." + p.id)
	case placeConnectors:
		return contract.StateKey(p.path + "#" + connectorsOff)
	default:
		return contract.StateKey(p.path)
	}
}

// parsePlace is the other way round.
func parsePlace(key contract.StateKey) (place, error) {
	text := string(key)
	path, name := text, ""
	if at := strings.LastIndexByte(text, '#'); at >= 0 && !strings.Contains(text[at:], "/") {
		path, name = text[:at], text[at+1:]
	}
	p := place{kind: placeFile, path: path}
	id, isServer := strings.CutPrefix(name, groupOf(path)+".")
	switch {
	case name == "" && strings.HasSuffix(path, "/"):
		p.kind, p.path = placeFolder, strings.TrimSuffix(path, "/")
	case name == "":
	case name == jsonGroup && groupOf(path) == jsonGroup:
		p.kind = placeGroup
	case name == connectorsOff:
		p.kind = placeConnectors
	case isServer && serverIDPattern.MatchString(id):
		p.kind, p.id = placeServer, id
	default:
		return p, fmt.Errorf("%w: unknown setting %q", ErrInvalidConfig, key)
	}
	if !filepath.IsAbs(p.path) || filepath.Clean(p.path) != p.path || p.path == "/" {
		return p, fmt.Errorf("%w: %q is not a clean absolute path", ErrInvalidConfig, p.path)
	}
	return p, nil
}

// config is the content of one settings file.
type config struct {
	path string
	data []byte
	tree map[string]any
}

func parseConfig(path string, data []byte) (config, error) {
	c := config{path: path, data: data}
	var err error
	if groupOf(path) == tomlGroup {
		c.tree, err = readTOML(data)
		return c, err
	}
	if c.tree, err = readJSON(data); err != nil {
		return c, err
	}
	// The edits need every name once, down to the settings of one server.
	root, err := scanObject(data, 0)
	if err != nil {
		return c, err
	}
	at, there := root.find(jsonGroup)
	if _, isObject := c.tree[jsonGroup].(map[string]any); !there || !isObject {
		return c, nil
	}
	group, err := scanObject(data, root.members[at].valStart)
	if err != nil {
		return c, err
	}
	servers, _ := c.tree[jsonGroup].(map[string]any)
	for _, m := range group.members {
		if _, isObject := servers[m.name].(map[string]any); !isObject {
			continue
		}
		if _, err := scanObject(data, m.valStart); err != nil {
			return c, err
		}
	}
	return c, nil
}

// server returns what the file holds under the name of a server.
func (c config) server(id string) (any, bool) {
	servers, _ := c.tree[groupOf(c.path)].(map[string]any)
	v, ok := servers[id]
	return v, ok
}

// value is the value of a place in this file.
func (c config) value(p place, cat *Catalog) string {
	switch p.kind {
	case placeGroup:
		v, ok := c.tree[jsonGroup]
		if _, isObject := v.(map[string]any); ok && !isObject {
			return otherValue(v)
		}
		return thereIf(ok)
	case placeConnectors:
		v, ok := c.tree[connectorsOff]
		if ok && v != true {
			return otherValue(v)
		}
		if ok {
			return valueOn
		}
		return valueNone
	case placeServer:
		v, ok := c.server(p.id)
		if !ok {
			return valueNone
		}
		server, inList := cat.Lookup(p.id)
		if settings, isObject := v.(map[string]any); isObject && inList {
			for _, e := range server.entries() {
				if c.holds(settings, e) {
					return e.value()
				}
			}
		}
		return otherValue(v)
	default:
		return valueThere
	}
}

func thereIf(ok bool) string {
	if ok {
		return valueThere
	}
	return valueNone
}

// choices are settings beside those of the kit that a person makes in the program,
// such as the approval of a tool. With them an entry is still the one of the kit.
func (c config) choices() []string {
	switch c.program() {
	case codex:
		return []string{"tools", keyEnabled, "required", "enabled_tools", "disabled_tools", "default_tools_approval_mode",
			"startup_readiness", keyStartTimeout, keyToolTimeout}
	case grok:
		return []string{keyStartTimeout, keyToolTimeout}
	case agy:
		return []string{keyDisabled, "disabledTools"}
	default:
		return []string{"timeout"}
	}
}

// reader is the program that reads a file. Each has its own names for the settings
// of a server.
type reader int

const (
	claudeCode reader = iota
	codex
	grok
	agy
)

func (c config) program() reader {
	switch {
	case filepath.Base(c.path) == agyFile:
		return agy
	case groupOf(c.path) != tomlGroup:
		return claudeCode
	case filepath.Base(filepath.Dir(c.path)) == grokFolder:
		return grok
	default:
		return codex
	}
}

// managed are the settings of a server that the kit writes, for one program or
// another.
func managed() []string { return []string{keyCommand, keyArgs, keyURL, keyServerURL, keyType} }

// holds says that the settings of a server are the entry e in the words of this
// program, and that beside them there are only choices of a person. The words of
// another program do not count, because this one does not read them.
func (c config) holds(settings map[string]any, e entry) bool {
	wanted := map[string]any{}
	for _, s := range c.settings(e) {
		wanted[s.name] = s.value
	}
	for name, v := range settings {
		want, isOurs := wanted[name]
		delete(wanted, name)
		env, isObject := v.(map[string]any)
		_, isSwitch := v.(bool)
		ok := false
		switch {
		case isOurs:
			// Claude Code has a second name for the same type.
			ok = reflect.DeepEqual(v, want) || (name == keyType && v == "streamable-http")
		case name == keyType:
			ok = c.program() == claudeCode && v == TransportStdio && e.URL == ""
		case name == keyEnv:
			ok = isObject && len(env) == 0 && e.URL == ""
		case name == keyEnabled || name == keyDisabled:
			ok = isSwitch && slices.Contains(c.choices(), name)
		default:
			ok = slices.Contains(c.choices(), name)
		}
		if !ok {
			return false
		}
	}
	return len(wanted) == 0
}

// turnedOff says that a person turned a server off in this program. The entry stays
// in the file, and the program does not load it.
func (c config) turnedOff(id string) bool {
	v, _ := c.server(id)
	settings, _ := v.(map[string]any)
	switch c.program() {
	case codex:
		return settings[keyEnabled] == false
	case agy:
		return settings[keyDisabled] == true
	default:
		return false
	}
}

// extraKeys returns the sorted names of settings on server id outside the
// catalog entry (such as enabled, disabled, timeouts or tool approvals).
func (c config) extraKeys(id string) []string {
	v, ok := c.server(id)
	if !ok {
		return nil
	}
	settings, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	var keys []string
	for name, val := range settings {
		switch {
		case slices.Contains(managed(), name):
		case name == keyEnv:
			if env, ok := val.(map[string]any); !ok || len(env) > 0 {
				keys = append(keys, name)
			}
		default:
			keys = append(keys, name)
		}
	}
	slices.Sort(keys)
	return keys
}

// setting is one setting of a server as this program calls it.
type setting struct {
	name  string
	value any
}

func (c config) settings(e entry) []setting {
	if e.URL == "" {
		args := make([]any, 0, len(e.Args))
		for _, a := range e.Args {
			args = append(args, a)
		}
		return []setting{{keyCommand, e.Command}, {keyArgs, args}}
	}
	switch c.program() {
	case agy:
		return []setting{{keyServerURL, e.URL}}
	case claudeCode:
		return []setting{{keyType, TransportHTTP}, {keyURL, e.URL}}
	default:
		return []setting{{keyURL, e.URL}}
	}
}

// edit gives a place in the file another value and returns the new text. It reads
// the result again: nothing but this place may differ, or the edit is refused.
func (c config) edit(p place, want string, cat *Catalog) ([]byte, error) {
	var e entry
	if p.kind == placeServer && want != valueNone {
		server, _ := cat.Lookup(p.id)
		var ok bool
		if e, ok = server.known(want); !ok {
			return nil, fmt.Errorf("%w: the kit does not write this about the server %q", ErrInvalidConfig, p.id)
		}
	}
	expected := c.expected(p, want, e)
	var data []byte
	var err error
	switch servers, _ := c.tree[jsonGroup].(map[string]any); {
	case p.kind == placeGroup && want == valueNone && len(servers) > 0:
		return nil, fmt.Errorf("%w: %s holds other servers", ErrPlanDrifted, c.path)
	case groupOf(c.path) != tomlGroup:
		if data, err = c.editJSON(p, want, e); err != nil {
			return nil, err
		}
	case want != valueNone && oneLine(c.data, tomlGroup):
		return nil, fmt.Errorf("%w: %s", ErrForm, c.path)
	default:
		data = c.editTOML(p, want, e)
	}
	now, err := parseConfig(c.path, data)
	if err != nil || !reflect.DeepEqual(withoutEmptyTables(now), withoutEmptyTables(config{path: c.path, tree: expected})) {
		return nil, fmt.Errorf("%w: %s", ErrForm, c.path)
	}
	return data, nil
}

// withoutEmptyTables is the tree without an empty group of servers in a TOML file.
// There the group has no line of its own.
func withoutEmptyTables(c config) map[string]any {
	servers, isTable := c.tree[tomlGroup].(map[string]any)
	if groupOf(c.path) != tomlGroup || !isTable || len(servers) > 0 {
		return c.tree
	}
	tree := maps.Clone(c.tree)
	delete(tree, tomlGroup)
	return tree
}

// expected is the tree that the file must hold after the edit.
func (c config) expected(p place, want string, e entry) map[string]any {
	tree := maps.Clone(c.tree)
	switch p.kind {
	case placeGroup:
		tree[jsonGroup] = map[string]any{}
		if want == valueNone {
			delete(tree, jsonGroup)
		}
	case placeConnectors:
		tree[connectorsOff] = true
		if want == valueNone {
			delete(tree, connectorsOff)
		}
	case placeServer:
		old, _ := tree[groupOf(c.path)].(map[string]any)
		servers := map[string]any{}
		maps.Copy(servers, old)
		before, _ := servers[p.id].(map[string]any)
		settings := map[string]any{}
		maps.Copy(settings, before)
		for _, name := range managed() {
			delete(settings, name)
		}
		for _, s := range c.settings(e) {
			settings[s.name] = s.value
		}
		servers[p.id] = settings
		if want == valueNone {
			delete(servers, p.id)
		}
		tree[groupOf(c.path)] = servers
	}
	return tree
}

// tomlSettings are the settings of e with their values as TOML text.
func (c config) tomlSettings(e entry) [][2]string {
	var settings [][2]string
	for _, s := range c.settings(e) {
		// Every JSON text and every list of them is TOML too.
		value := string(encodeJSON(s.value))
		if list, ok := s.value.([]any); ok {
			parts := make([]string, 0, len(list))
			for _, item := range list {
				parts = append(parts, string(encodeJSON(item)))
			}
			value = "[" + strings.Join(parts, ", ") + "]"
		}
		settings = append(settings, [2]string{s.name, value})
	}
	return settings
}

func (c config) editTOML(p place, want string, e entry) []byte {
	path := []string{tomlGroup, p.id}
	if want == valueNone {
		return dropTable(c.data, path)
	}
	settings := c.tomlSettings(e)
	if _, there := c.server(p.id); there {
		return setInTable(c.data, path, settings, managed())
	}
	return addTable(c.data, path, settings)
}

func (c config) editJSON(p place, want string, e entry) ([]byte, error) {
	root, err := scanObject(c.data, 0)
	if err != nil {
		return nil, err
	}
	around := insideRoot(c.data, root)
	name, value := jsonGroup, []byte("{}")
	if p.kind == placeConnectors {
		name, value = connectorsOff, []byte(valueOn)
	}
	if p.kind != placeServer {
		if want == valueNone {
			return dropMember(c.data, root, name), nil
		}
		return putMember(c.data, root, around, name, value), nil
	}
	at, ok := root.find(jsonGroup)
	if !ok {
		return nil, fmt.Errorf("%w: %s holds no %s", ErrForm, c.path, jsonGroup)
	}
	group, err := scanObject(c.data, root.members[at].valStart)
	if err != nil {
		return nil, err
	}
	if want == valueNone {
		return dropMember(c.data, group, p.id), nil
	}
	inGroup := layoutOf(c.data, group, around)
	i, there := group.find(p.id)
	if !there {
		var parts []string
		for _, s := range c.settings(e) {
			parts = append(parts, string(encodeJSON(s.name))+":"+string(encodeJSON(s.value)))
		}
		return putMember(c.data, group, inGroup, p.id, []byte("{"+strings.Join(parts, ",")+"}")), nil
	}
	// An entry that is there keeps what a person added to it.
	data, start := c.data, group.members[i].valStart
	wanted := c.settings(e)
	for _, name := range managed() {
		if slices.ContainsFunc(wanted, func(s setting) bool { return s.name == name }) {
			continue
		}
		o, err := scanObject(data, start)
		if err != nil {
			return nil, err
		}
		data = dropMember(data, o, name)
	}
	for _, s := range wanted {
		o, err := scanObject(data, start)
		if err != nil {
			return nil, err
		}
		data = putMember(data, o, layoutOf(data, o, inGroup), s.name, encodeJSON(s.value))
	}
	return data, nil
}
