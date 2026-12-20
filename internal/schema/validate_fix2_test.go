package schema_test

import (
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

func TestFix2_M5_SchemaRejectsMisspelledDesktopServiceOverrideKey(t *testing.T) {
	t.Parallel()

	_, err := schema.Resolve(schema.ResolveOptions{
		Getenv: func(string) string { return "" },
		User: &schema.LayerSource{
			Path: "override.toml",
			Data: map[string]any{
				"resources": map[string]any{
					"desktop_service_overrides": map[string]any{
						"wireplumber.memory_mxa": "768M",
					},
				},
			},
		},
	})
	if err == nil {
		t.Fatal("M5: schema.Resolve accepted misspelled override key wireplumber.memory_mxa")
	}
}
