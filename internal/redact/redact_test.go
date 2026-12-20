package redact

import (
	"strings"
	"testing"
)

func TestLineRedactsSecretsAndStripsControls(t *testing.T) {
	t.Parallel()
	tokGH := "ghp_" + "ExampleSyntheticToken1234567890"
	tokGL := "glpat-" + "exampleSynthetic12345"
	bearerVal := "eyJhbGciOiJIUzI1NiJ9." + "syntheticpayload"
	urlUserPass := "https://" + "user01:" + "examplepass@example.com/repo.git"
	cases := []struct {
		name        string
		in          string
		mustHide    []string
		mustKeep    []string
		wantNoLines bool
	}{
		{
			name:     "github and bearer tokens in curl command",
			in:       "curl -H 'Authorization: Bearer " + bearerVal + "' --token " + tokGH,
			mustHide: []string{"syntheticpayload", tokGH},
			mustKeep: []string{"curl", Replacement},
		},
		{
			name:     "env assignment and url credentials",
			in:       "API_TOKEN=exampleval123 git clone " + urlUserPass,
			mustHide: []string{"exampleval123", "examplepass"},
			mustKeep: []string{"API_TOKEN=" + Replacement, "https://" + Replacement + "@example.com/repo.git"},
		},
		{
			name:        "control characters and newlines collapsed",
			in:          "go test\n\t./...\x00 --api-key=" + tokGL,
			mustHide:    []string{tokGL, "\n", "\t", "\x00"},
			mustKeep:    []string{"go test", "./...", Replacement},
			wantNoLines: true,
		},
		{
			name:     "ordinary commands preserved verbatim",
			in:       "agentctl attach agent-01 sess-42",
			mustHide: []string{Replacement},
			mustKeep: []string{"agentctl attach agent-01 sess-42"},
		},
		{
			name:     "ordinary go test preserved verbatim",
			in:       "go test -race -count=1 ./...",
			mustHide: []string{Replacement},
			mustKeep: []string{"go test -race -count=1 ./..."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Line(tc.in)
			for _, bad := range tc.mustHide {
				if strings.Contains(got, bad) {
					t.Errorf("Line(%q) = %q, must not contain %q", tc.in, got, bad)
				}
			}
			for _, want := range tc.mustKeep {
				if !strings.Contains(got, want) {
					t.Errorf("Line(%q) = %q, missing %q", tc.in, got, want)
				}
			}
			if tc.wantNoLines && strings.ContainsAny(got, "\r\n") {
				t.Errorf("Line(%q) = %q still contains newline", tc.in, got)
			}
		})
	}
}

func TestCommandSummaryAndCurlUserRedaction(t *testing.T) {
	t.Parallel()
	pair := "name" + ":" + "VALUE"
	target := "https://example.invalid/api"
	for _, in := range []string{
		"curl --user " + pair + " " + target,
		"curl -u " + pair + " " + target,
		"curl -u" + pair + " " + target,
		"curl --proxy-user proxy:VALUE https://example.invalid/api",
	} {
		line := Line(in)
		if strings.Contains(line, "VALUE") {
			t.Errorf("Line(%q) = %q leaked VALUE", in, line)
		}
		summary := CommandSummary(in)
		if summary != "curl" {
			t.Errorf("CommandSummary(%q) = %q, want %q", in, summary, "curl")
		}
	}
	summaryCases := []struct {
		in   string
		want string
	}{
		{in: "API_TOKEN=secret /usr/local/go/bin/go test -race ./...", want: "go test"},
		{in: "cargo build --release --token=secret", want: "cargo build"},
		{in: "xcodebuild test -scheme App", want: "xcodebuild test"},
		{in: "/usr/bin/curl --user user01:pass https://example.invalid", want: "curl"},
		{in: "FOO=bar", want: ""},
	}
	for _, tc := range summaryCases {
		if got := CommandSummary(tc.in); got != tc.want {
			t.Errorf("CommandSummary(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFix5_H7CommandSummaryArgvAndResumePreviewSummary(t *testing.T) {
	t.Parallel()
	summary, omitted := CommandSummaryArgvCount([]string{"echo", "--token", "DEMO_MARKER", "two words"})
	if summary != "echo" || omitted != 3 {
		t.Fatalf("CommandSummaryArgvCount = (%q, %d), want (%q, 3)", summary, omitted, "echo")
	}
	summary2, omitted2 := CommandSummaryArgvCount([]string{"/usr/bin/my tool", "--secret", "DEMO_MARKER"})
	if summary2 != "my tool" || omitted2 != 2 {
		t.Fatalf("CommandSummaryArgvCount(space in prog) = (%q, %d), want (%q, 2)", summary2, omitted2, "my tool")
	}
	summary3, omitted3 := CommandSummaryArgvCount([]string{"go", "test", "-race", "./..."})
	if summary3 != "go test" || omitted3 != 2 {
		t.Fatalf("CommandSummaryArgvCount(go test) = (%q, %d), want (%q, 2)", summary3, omitted3, "go test")
	}

	if got := ResumePreviewSummary("agentctl attach agent-01 sess-1"); got != `"agentctl attach agent-01 sess-1"` {
		t.Fatalf("ResumePreviewSummary(agentctl attach) = %q", got)
	}
	gotCustom := ResumePreviewSummary("my-resume --token DEMO_MARKER 'two words'\x1b[31m")
	for _, bad := range []string{"DEMO_MARKER", "two words", "\x1b"} {
		if strings.Contains(gotCustom, bad) {
			t.Fatalf("ResumePreviewSummary(custom) leaked %q: %q", bad, gotCustom)
		}
	}
	if !strings.Contains(gotCustom, `"my-resume"`) {
		t.Fatalf("ResumePreviewSummary(custom) = %q, want summary my-resume", gotCustom)
	}
}

func TestFix6_H7StructuredAttachRedactionAndSafeSubcommandAllowlist(t *testing.T) {
	t.Parallel()
	synToken := "ghp_" + "ExampleSyntheticToken1234567890"
	synTarget := "glpat-" + "exampleSynthetic12345"

	gotSession := ResumePreviewSummary("agentctl attach agent-01 " + synToken)
	if strings.Contains(gotSession, synToken) {
		t.Errorf("ResumePreviewSummary echoed synthetic token in attach session: %q", gotSession)
	}
	if !strings.Contains(gotSession, Replacement) {
		t.Errorf("ResumePreviewSummary missing redaction placeholder: %q", gotSession)
	}

	gotTarget := ResumePreviewSummary("agentctl attach " + synTarget + " sess-1")
	if strings.Contains(gotTarget, synTarget) {
		t.Errorf("ResumePreviewSummary echoed synthetic token in attach target: %q", gotTarget)
	}

	// Interpreters and arbitrary first positional arguments must not be treated
	// as safe subcommands.
	for _, tc := range []struct {
		argv        []string
		wantSummary string
		wantOmitted int
		mustHide    string
	}{
		{
			argv:        []string{"python3", "DEMO_MARKER", "--token", "OTHER_MARKER"},
			wantSummary: "python3",
			wantOmitted: 3,
			mustHide:    "DEMO_MARKER",
		},
		{
			argv:        []string{"node", "SECRET_SCRIPT"},
			wantSummary: "node",
			wantOmitted: 1,
			mustHide:    "SECRET_SCRIPT",
		},
		{
			argv:        []string{"go", "ARBITRARY_MARKER"},
			wantSummary: "go",
			wantOmitted: 1,
			mustHide:    "ARBITRARY_MARKER",
		},
		{
			argv:        []string{"make", "PRIVATE_TARGET"},
			wantSummary: "make",
			wantOmitted: 1,
			mustHide:    "PRIVATE_TARGET",
		},
		{
			argv:        []string{"cargo", "build", "--release"},
			wantSummary: "cargo build",
			wantOmitted: 1,
		},
	} {
		sum, omitted := CommandSummaryArgvCount(tc.argv)
		if sum != tc.wantSummary || omitted != tc.wantOmitted {
			t.Errorf("CommandSummaryArgvCount(%v) = (%q, %d), want (%q, %d)", tc.argv, sum, omitted, tc.wantSummary, tc.wantOmitted)
		}
		if tc.mustHide != "" && strings.Contains(sum, tc.mustHide) {
			t.Errorf("CommandSummaryArgvCount(%v) leaked %q in %q", tc.argv, tc.mustHide, sum)
		}
	}
}
