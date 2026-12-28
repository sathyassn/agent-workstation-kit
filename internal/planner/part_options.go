package planner

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ReadConfigWith is ReadConfig for a file that also holds options of the parts.
// known are the options that some part declares: "ssh.port" is port in the table
// [ssh]. They are in Options of the result. Every other key is still refused, so
// a typing error does not go unnoticed.
func ReadConfigWith(data []byte, known []contract.ConfigKey) (Config, error) {
	var c Config
	meta, err := toml.Decode(string(data), &c)
	if err != nil {
		return Config{}, fmt.Errorf("%w: decode TOML: %w", ErrInput, err)
	}
	var unknown []string
	for _, key := range meta.Undecoded() {
		if !declared(key, meta, known) {
			unknown = append(unknown, key.String())
		}
	}
	if len(unknown) > 0 {
		return Config{}, fmt.Errorf("%w: unknown TOML keys %v", ErrInput, unknown)
	}
	if c.Options, err = partOptions(data, known); err != nil {
		return Config{}, err
	}
	c.digest = hashBytes(data)
	return c, nil
}

// declared says whether some part takes key, or an option in the table key.
// It compares TOML key segments directly so quoted keys containing dots
// (such as "ssh.allow_users") are rejected instead of silently discarded.
func declared(key toml.Key, meta toml.MetaData, known []contract.ConfigKey) bool {
	isHash := meta.Type(key...) == "Hash"
	for _, k := range known {
		segs := strings.Split(string(k), ".")
		if slices.Equal([]string(key), segs) {
			return true
		}
		if isHash && len(key) < len(segs) && slices.Equal([]string(key), segs[:len(key)]) {
			return true
		}
	}
	return false
}

// partOptions returns the options in data that keys names. A list becomes text
// with commas, as the parts read it.
func partOptions(data []byte, keys []contract.ConfigKey) (map[contract.ConfigKey]string, error) {
	var tree map[string]any
	if _, err := toml.Decode(string(data), &tree); err != nil {
		return nil, fmt.Errorf("%w: decode TOML: %w", ErrInput, err)
	}
	out := map[contract.ConfigKey]string{}
	for _, key := range keys {
		value, ok := lookUp(tree, strings.Split(string(key), "."))
		if !ok {
			continue
		}
		text, err := optionText(value)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInput, key, err)
		}
		out[key] = text
	}
	return out, nil
}

func lookUp(tree map[string]any, path []string) (any, bool) {
	value, ok := tree[path[0]]
	if !ok || len(path) == 1 {
		return value, ok
	}
	next, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	return lookUp(next, path[1:])
}

func optionText(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case []any:
		items := make([]string, 0, len(v))
		for _, item := range v {
			text, ok := item.(string)
			if !ok || strings.Contains(text, ",") {
				return "", fmt.Errorf("a list must hold text without commas, not %v", item)
			}
			items = append(items, text)
		}
		return strings.Join(items, ","), nil
	default:
		return "", fmt.Errorf("%T is not a value for an option", value)
	}
}
