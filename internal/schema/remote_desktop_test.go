package schema_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

func TestRemoteDesktopSchemaFieldsAndRules(t *testing.T) {
	t.Parallel()

	repoRoot := repoRootDir(t)
	linuxBase, err := os.ReadFile(filepath.Join(repoRoot, "testdata", "profiles", "valid", "ready", "work-linux-ready.toml")) //nolint:gosec // repository test fixture
	if err != nil {
		t.Fatalf("read work-linux-ready.toml: %v", err)
	}
	macosBase, err := os.ReadFile(filepath.Join(repoRoot, "testdata", "profiles", "valid", "ready", "work-macos-ready.toml")) //nolint:gosec // repository test fixture
	if err != nil {
		t.Fatalf("read work-macos-ready.toml: %v", err)
	}

	cases := []struct {
		name       string
		base       []byte
		appendTOML string
		wantValid  bool
		wantPath   string
	}{
		{
			name:      "linux profile without remote_desktop section remains valid",
			base:      linuxBase,
			wantValid: true,
		},
		{
			name: "linux physical with privacy and handover activation is valid",
			base: linuxBase,
			appendTOML: `
[remote_desktop]
mode = "physical"
privacy = true
headless = false
activate = "handover"
`,
			wantValid: true,
		},
		{
			name: "linux virtual with headless = true is valid",
			base: linuxBase,
			appendTOML: `
[remote_desktop]
mode = "virtual"
headless = true
privacy = true
`,
			wantValid: true,
		},
		{
			name: "linux virtual without headless = true is rejected",
			base: linuxBase,
			appendTOML: `
[remote_desktop]
mode = "virtual"
`,
			wantValid: false,
			wantPath:  schema.KeyRemoteDesktopMode.String(),
		},
		{
			name: "macos virtual is rejected even with headless = true",
			base: macosBase,
			appendTOML: `
[remote_desktop]
mode = "virtual"
headless = true
`,
			wantValid: false,
			wantPath:  schema.KeyRemoteDesktopMode.String(),
		},
		{
			name: "invalid remote_desktop.mode enum is rejected",
			base: linuxBase,
			appendTOML: `
[remote_desktop]
mode = "shared"
`,
			wantValid: false,
			wantPath:  schema.KeyRemoteDesktopMode.String(),
		},
		{
			name: "invalid remote_desktop.activate enum is rejected",
			base: linuxBase,
			appendTOML: `
[remote_desktop]
activate = "noop"
`,
			wantValid: false,
			wantPath:  schema.KeyRemoteDesktopActivate.String(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc := append(append([]byte(nil), tc.base...), []byte(tc.appendTOML)...)
			issues, err := schema.ValidateTOML(doc, true)
			if err != nil {
				t.Fatalf("ValidateTOML: %v", err)
			}
			if tc.wantValid && len(issues) > 0 {
				t.Fatalf("expected valid profile, got issues: %+v", issues)
			}
			if !tc.wantValid {
				if len(issues) == 0 {
					t.Fatal("expected validation issues, got none")
				}
				found := false
				for _, iss := range issues {
					if iss.Path == tc.wantPath {
						found = true
					}
				}
				if !found {
					t.Errorf("expected issue on %q, got %+v", tc.wantPath, issues)
				}
			}
		})
	}

	t.Run("layered resolution accepts WSKIT_REMOTE_DESKTOP_* env vars", func(t *testing.T) {
		t.Parallel()
		res, err := schema.Resolve(schema.ResolveOptions{
			Getenv: func(k string) string {
				switch k {
				case "WSKIT_REMOTE_DESKTOP_MODE":
					return "virtual"
				case "WSKIT_REMOTE_DESKTOP_HEADLESS":
					return "true"
				case "WSKIT_REMOTE_DESKTOP_PRIVACY":
					return "false"
				case "WSKIT_REMOTE_DESKTOP_ACTIVATE":
					return "handover"
				default:
					return ""
				}
			},
		})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if rv, ok := res.Get(schema.KeyRemoteDesktopMode); !ok || rv.Value != "virtual" || rv.Layer != schema.LayerEnv {
			t.Errorf("mode = (%+v, %v)", rv, ok)
		}
		if rv, ok := res.Get(schema.KeyRemoteDesktopHeadless); !ok || rv.Value != true || rv.Layer != schema.LayerEnv {
			t.Errorf("headless = (%+v, %v)", rv, ok)
		}
		if rv, ok := res.Get(schema.KeyRemoteDesktopPrivacy); !ok || rv.Value != false || rv.Layer != schema.LayerEnv {
			t.Errorf("privacy = (%+v, %v)", rv, ok)
		}
		if rv, ok := res.Get(schema.KeyRemoteDesktopActivate); !ok || rv.Value != "handover" || rv.Layer != schema.LayerEnv {
			t.Errorf("activate = (%+v, %v)", rv, ok)
		}

		// Partial validation rejects virtual + headless=false.
		badPartial := map[string]any{
			"remote_desktop": map[string]any{
				"mode":     "virtual",
				"headless": false,
			},
		}
		pIssues := schema.ValidatePartialRaw(badPartial)
		if len(pIssues) == 0 || !strings.Contains(pIssues[0].Message, "headless") {
			t.Errorf("expected partial cross-field headless error, got %+v", pIssues)
		}
	})
}
