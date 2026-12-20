// Package agentsettings holds the managed agent settings (EPC-009). This
// first part is Claude Code's sandbox exclusions: each excluded command is
// exact and carries its reason and undo. The unit's applier, which finds
// every Claude config home, arrives with EPC-009.
package agentsettings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
)

// ErrSettingsShape reports Claude settings whose shape the kit will not
// edit: not a JSON object, or a sandbox or excludedCommands value of the
// wrong type. The kit leaves such a file alone.
var ErrSettingsShape = errors.New("unexpected Claude settings shape")

// Claude settings keys the kit writes.
const (
	keySandbox          = "sandbox"
	keyExcludedCommands = "excludedCommands"
)

// Exclusion is one command Claude Code runs outside its sandbox.
type Exclusion struct {
	Command string // the exact excludedCommands entry
	Reason  string // why the command must run unsandboxed
	Undo    string // how to remove it
}

// ClaudeSandboxExclusions returns the managed sandbox.excludedCommands
// entries, in the order they are written.
//
// `orca *` stays until the owner decides to drop it; while it stays,
// `orca-seat-cli *` adds a narrow option and narrows nothing.
func ClaudeSandboxExclusions() []Exclusion {
	return []Exclusion{
		{
			Command: "orca *",
			Reason: "the Orca CLI talks to Orca over a local socket that Claude Code's sandbox " +
				"blocks; kept until the owner moves every seat to orca-seat-cli",
			Undo: `remove "orca *" from sandbox.excludedCommands in each Claude settings file`,
		},
		{
			Command: "orca-seat-cli *",
			Reason: "the narrow Orca wrapper: six orchestration and terminal calls with flag " +
				"allowlists, run outside the sandbox (docs/runbooks/orca-seat-cli.md)",
			Undo: `remove "orca-seat-cli *" from sandbox.excludedCommands, then run ` +
				"orca-seat-cli-install revert",
		},
	}
}

// ClaudeSettingsTemplate renders the managed Claude settings fragment: the
// sandbox exclusions and nothing else, as indented JSON with a final
// newline.
func ClaudeSettingsTemplate() ([]byte, error) {
	return MergeClaudeSettings(nil)
}

// MergeClaudeSettings adds the managed sandbox exclusions to existing, the
// bytes of a Claude settings file (nil or empty for none), and returns the
// result. Every other key and every existing excludedCommands entry is kept,
// in place; missing managed entries are appended in order. Object keys come
// out sorted, and values are unchanged. A file whose shape it cannot edit
// returns ErrSettingsShape.
func MergeClaudeSettings(existing []byte) ([]byte, error) {
	top := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) > 0 {
		var err error
		if top, err = decodeObject(existing); err != nil {
			return nil, fmt.Errorf("settings: %w", err)
		}
	}
	sandbox := map[string]json.RawMessage{}
	if raw, ok := top[keySandbox]; ok {
		var err error
		if sandbox, err = decodeObject(raw); err != nil {
			return nil, fmt.Errorf("%s: %w", keySandbox, err)
		}
	}
	var commands []string
	if raw, ok := sandbox[keyExcludedCommands]; ok {
		var err error
		if commands, err = decodeStrings(raw); err != nil {
			return nil, fmt.Errorf("%s.%s: %w", keySandbox, keyExcludedCommands, err)
		}
	}
	for _, exclusion := range ClaudeSandboxExclusions() {
		if !slices.Contains(commands, exclusion.Command) {
			commands = append(commands, exclusion.Command)
		}
	}
	var err error
	if sandbox[keyExcludedCommands], err = encode(commands); err != nil {
		return nil, err
	}
	if top[keySandbox], err = encode(sandbox); err != nil {
		return nil, err
	}
	out, err := encode(top)
	if err != nil {
		return nil, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, out, "", "  "); err != nil {
		return nil, fmt.Errorf("indent settings: %w", err)
	}
	pretty.WriteByte('\n')
	return pretty.Bytes(), nil
}

// decodeObject decodes one JSON object into its members, kept as raw
// values. It refuses null and other types, a duplicate key (which a map
// would silently collapse), and anything after the object, a stray closing
// bracket included.
func decodeObject(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("not a JSON object: %w", ErrSettingsShape)
	}
	members := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			return nil, fmt.Errorf("not a JSON object: %w", ErrSettingsShape)
		}
		if _, dup := members[key]; dup {
			return nil, fmt.Errorf("duplicate key %q: %w", key, ErrSettingsShape)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, fmt.Errorf("value of %q is not valid JSON: %w", key, ErrSettingsShape)
		}
		members[key] = value
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, fmt.Errorf("not a JSON object: %w", ErrSettingsShape)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("trailing data after the JSON object: %w", ErrSettingsShape)
	}
	return members, nil
}

// decodeStrings decodes a JSON array whose every element is a string. It
// refuses null, a non-array, and any null, number, boolean, object or array
// element (a plain []string would read a null element as "").
func decodeStrings(raw json.RawMessage) ([]string, error) {
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil || elements == nil {
		return nil, fmt.Errorf("not a list of strings: %w", ErrSettingsShape)
	}
	out := make([]string, 0, len(elements))
	for i, element := range elements {
		var value string
		trimmed := bytes.TrimSpace(element)
		if len(trimmed) == 0 || trimmed[0] != '"' || json.Unmarshal(trimmed, &value) != nil {
			return nil, fmt.Errorf("element %d is not a string: %w", i, ErrSettingsShape)
		}
		out = append(out, value)
	}
	return out, nil
}

// encode marshals v without HTML escaping, so values keep their bytes.
func encode(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode settings: %w", err)
	}
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}
