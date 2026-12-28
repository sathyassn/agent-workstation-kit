package schema_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

func TestRepositoryTestFields(t *testing.T) {
	t.Parallel()
	const address = "github.com/acme/widgets"
	cases := []struct {
		name string
		key  schema.Key
		val  any
		ok   bool
	}{
		{"make target", schema.KeyToolingRepositoryTests, map[string]any{address: "make test"}, true},
		{"script with an option", schema.KeyToolingRepositoryTests, map[string]any{"gitlab.com/acme/lab/tools": "./scripts/test.sh --all"}, true},
		{"no entries", schema.KeyToolingRepositoryTests, map[string]any{}, true},
		{"empty command", schema.KeyToolingRepositoryTests, map[string]any{address: ""}, false},
		{"list instead of text", schema.KeyToolingRepositoryTests, map[string]any{address: []any{"make", "test"}}, false},
		{"two commands", schema.KeyToolingRepositoryTests, map[string]any{address: "make build && make test"}, false},
		{"quotes", schema.KeyToolingRepositoryTests, map[string]any{address: "sh -c 'make test'"}, false},
		{"variable", schema.KeyToolingRepositoryTests, map[string]any{address: "$HOME/test"}, false},
		{"two spaces", schema.KeyToolingRepositoryTests, map[string]any{address: "make  test"}, false},
		{"line break at the end", schema.KeyToolingRepositoryTests, map[string]any{address: "make test\n"}, false},
		{"option first", schema.KeyToolingRepositoryTests, map[string]any{address: "--all make"}, false},
		{"secret argument", schema.KeyToolingRepositoryTests, map[string]any{address: "tool --key sk-x"}, false},
		{"scheme", schema.KeyToolingRepositoryTests, map[string]any{"https://" + address: "make test"}, false},
		{"git suffix", schema.KeyToolingRepositoryTests, map[string]any{address + ".git": "make test"}, false},
		{"name only", schema.KeyToolingRepositoryTests, map[string]any{"widgets": "make test"}, false},
		{"limit in minutes", schema.KeyToolingRepositoryTestTimeLimits, map[string]any{address: "90m"}, true},
		{"limit without a unit", schema.KeyToolingRepositoryTestTimeLimits, map[string]any{address: "90"}, false},
		{"limit of zero", schema.KeyToolingRepositoryTestTimeLimits, map[string]any{address: "0m"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			issues := schema.ValidateFieldValue(tc.key, tc.val)
			if (len(issues) == 0) != tc.ok {
				t.Fatalf("issues = %v, want valid = %t", issues, tc.ok)
			}
			for _, issue := range issues {
				if issue.Path != tc.key.String() {
					t.Errorf("issue path = %q, want %q", issue.Path, tc.key)
				}
			}
		})
	}
}

func TestParseRepositoryTestTimeLimit(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]time.Duration{
		"45s": 45 * time.Second, "90m": 90 * time.Minute, "2h": 2 * time.Hour, "999999h": 999999 * time.Hour,
	} {
		if got, err := schema.ParseRepositoryTestTimeLimit(raw); err != nil || got != want {
			t.Errorf("limit %q = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "90", "0m", "-5m", "1.5h", "1h30m", "9999999h", " 5m"} {
		if got, err := schema.ParseRepositoryTestTimeLimit(raw); !errors.Is(err, schema.ErrInvalidValue) {
			t.Errorf("limit %q = %v, %v; want it refused", raw, got, err)
		}
	}
}
