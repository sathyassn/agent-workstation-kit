package platform

import (
	"io/fs"
	"strings"

	wskit "github.com/sathyassn/agent-workstation-kit"
)

const modelAuthKeyPrefix = `key = "model_auth.`

// RegisteredAgentCLIs returns the agent CLI tool identifiers declared under
// the embedded schema's model_auth section so process placement and non-agent
// baseline filters share one source of truth with schema/profile.toml.
func RegisteredAgentCLIs() []string {
	raw, err := fs.ReadFile(wskit.SchemaFS(), "schema/profile.toml")
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		val, ok := strings.CutPrefix(trimmed, modelAuthKeyPrefix)
		if !ok {
			continue
		}
		val, ok = strings.CutSuffix(val, `"`)
		if !ok || val == "" || strings.ContainsAny(val, ". \"'") {
			continue
		}
		out = append(out, strings.ToLower(val))
	}
	return out
}

// MatchesAgentCLI reports whether binary name matches any identifier in
// registered (exact match or variant prefix).
func MatchesAgentCLI(name string, registered []string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	for _, id := range registered {
		if id != "" && (lower == id || strings.HasPrefix(lower, id)) {
			return true
		}
	}
	return false
}
