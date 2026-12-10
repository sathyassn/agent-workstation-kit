package agentsettings

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	defaultSettingsPerm = fs.FileMode(0o600)
	jsonIndent          = "  "
)

// fileSnapshot captures the bytes, permissions and owner of a file read from disk.
type fileSnapshot struct {
	Exists bool
	Data   []byte
	Perm   fs.FileMode
	Owner  contract.Owner
}

func readRegularFileNoFollow(diskPath string) (fileSnapshot, error) {
	info, err := os.Lstat(diskPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileSnapshot{
				Exists: false,
				Perm:   defaultSettingsPerm,
				Owner:  currentOwner(),
			}, nil
		}
		return fileSnapshot{}, fmt.Errorf("lstat %q: %w", diskPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fileSnapshot{}, fmt.Errorf("%w: %q", ErrSymlinkTarget, diskPath)
	}
	if !info.Mode().IsRegular() {
		return fileSnapshot{}, fmt.Errorf("%w: %q is not a regular file", ErrInvalidConfig, diskPath)
	}
	data, err := os.ReadFile(diskPath) //nolint:gosec // target path is validated and symlink-checked above
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("read %q: %w", diskPath, err)
	}
	owner := currentOwner()
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		owner = contract.Owner{UID: int(st.Uid), GID: int(st.Gid)}
	}
	return fileSnapshot{
		Exists: true,
		Data:   data,
		Perm:   info.Mode().Perm(),
		Owner:  owner,
	}, nil
}

func currentOwner() contract.Owner {
	return contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
}

func digestBytes(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func decodeJSONObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSettingsJSON, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing content after JSON object", ErrInvalidSettingsJSON)
	}
	obj, ok := root.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: top-level value must be a JSON object", ErrInvalidSettingsJSON)
	}
	return obj, nil
}

func encodeJSONObject(obj map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", jsonIndent)
	if err := enc.Encode(obj); err != nil {
		return nil, fmt.Errorf("encode claude settings JSON: %w", err)
	}
	return buf.Bytes(), nil
}

// ReadInstructionFilesOption reads
// pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles from
// a Claude settings.json payload. It returns present=false when any key along
// the path is absent, and returns ErrInvalidSettingsJSON or
// ErrInvalidSettingsShape if the payload is malformed or has a non-object
// intermediate value or non-string leaf value.
func ReadInstructionFilesOption(data []byte) (value string, present bool, err error) {
	obj, err := decodeJSONObject(data)
	if err != nil {
		return "", false, err
	}
	cur := obj
	for _, key := range []string{ClaudeKeyPluginConfigs, ClaudeKeyAgentsMDPlugin, ClaudeKeyOptions} {
		raw, exists := cur[key]
		if !exists {
			return "", false, nil
		}
		next, ok := raw.(map[string]any)
		if !ok {
			return "", false, fmt.Errorf("%w: %q is %T, want JSON object", ErrInvalidSettingsShape, key, raw)
		}
		cur = next
	}
	rawVal, exists := cur[ClaudeKeyInstructionFiles]
	if !exists {
		return "", false, nil
	}
	strVal, ok := rawVal.(string)
	if !ok {
		return "", false, fmt.Errorf("%w: %q is %T, want string", ErrInvalidSettingsShape, ClaudeKeyInstructionFiles, rawVal)
	}
	return strVal, true, nil
}

// MergeInstructionFilesOption sets
// pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles to want
// while preserving every other key in existing. If existing is nil, a fresh
// settings object is created. If the option already equals want, existing is
// returned unchanged with changed=false.
func MergeInstructionFilesOption(existing []byte, want string) (updated []byte, changed bool, err error) {
	var root map[string]any
	if existing == nil {
		root = make(map[string]any)
	} else {
		curVal, present, readErr := ReadInstructionFilesOption(existing)
		if readErr != nil {
			return nil, false, readErr
		}
		if present && curVal == want {
			return bytes.Clone(existing), false, nil
		}
		root, err = decodeJSONObject(existing)
		if err != nil {
			return nil, false, err
		}
	}

	cur := root
	for _, key := range []string{ClaudeKeyPluginConfigs, ClaudeKeyAgentsMDPlugin, ClaudeKeyOptions} {
		raw, exists := cur[key]
		if !exists {
			next := make(map[string]any)
			cur[key] = next
			cur = next
			continue
		}
		next, ok := raw.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("%w: %q is %T, want JSON object", ErrInvalidSettingsShape, key, raw)
		}
		cur = next
	}
	cur[ClaudeKeyInstructionFiles] = want

	encoded, err := encodeJSONObject(root)
	if err != nil {
		return nil, false, err
	}
	return encoded, true, nil
}
