package registry_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

func TestEmbeddedSourcesValidAndCoversCoreUnitsAndCapabilities(t *testing.T) {
	t.Parallel()
	s, err := registry.LoadEmbeddedSources()
	if err != nil {
		t.Fatalf("LoadEmbeddedSources: %v", err)
	}

	// Verify core units from TSK-038, TSK-044, TSK-048, TSK-051 have sources.
	for _, unit := range []contract.UnitID{
		contract.UnitFirewall,
		contract.UnitRemoteDesktop,
		contract.UnitAgentSettings,
		contract.UnitResourceLimits,
		contract.UnitPackages,
		contract.UnitRuntimes,
		contract.UnitMeshVPN,
		contract.UnitDoctor,
	} {
		got := registry.SourcesForUnit(s, unit)
		if len(got) == 0 {
			t.Errorf("expected at least one source for unit %s", unit)
		}
		md := registry.RenderUnitSourcesMarkdown(s, unit)
		if !strings.Contains(md, "## Primary sources") || !strings.Contains(md, got[0].URL) {
			t.Errorf("unexpected rendered markdown for %s:\n%s", unit, md)
		}
	}

	// Verify real capability lookups on embedded registry/sources.toml.
	for _, capID := range []string{"CAP-001", "CAP-002", "CAP-003"} {
		if got := registry.SourcesForCapability(s, capID); len(got) == 0 {
			t.Errorf("expected at least one source for capability %s", capID)
		}
	}

	// Verify ExplainSource marshals cleanly inside contract.Explain.
	exp := contract.Explain{
		SchemaVersion: 1,
		Subject:       string(contract.UnitFirewall),
		Default:       json.RawMessage(`"off"`),
		Sources:       registry.SourcesForUnit(s, contract.UnitFirewall),
	}
	if _, err := json.Marshal(exp); err != nil {
		t.Fatalf("marshal contract.Explain with SourcesForUnit: %v", err)
	}

	// Verify topic lookup works.
	if got := registry.SourcesForTopic(s, "mdns"); len(got) < 2 {
		t.Fatalf("expected >= 2 mdns topic sources, got %+v", got)
	}
}

func TestRenderUnitSourcesMarkdownEscapesParentheses(t *testing.T) {
	t.Parallel()
	s := registry.Sources{
		SchemaVersion: 1,
		Entries: []registry.SourceEntry{
			{
				ID:           "paren-url",
				URL:          "https://example.com/docs/a)b(c)",
				Units:        []string{"firewall"},
				Purpose:      "URL with parentheses",
				LastVerified: "2026-11-24",
				NextReview:   "2027-05-24",
			},
		},
	}
	md := registry.RenderUnitSourcesMarkdown(s, contract.UnitFirewall)
	if !strings.Contains(md, "(https://example.com/docs/a%29b%28c%29)") {
		t.Fatalf("expected escaped parentheses in Markdown destination, got:\n%s", md)
	}
}

func TestParseSourcesRejectsInvalidDocuments(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		toml      string
		wantSub   string
		forbidSub string
	}{
		{
			name: "unknown key",
			toml: `schema_version = 1
review_grace_days = 30
extra = true
[[source]]
id = "ok-src"
url = "https://example.com/docs"
units = ["firewall"]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub: "unknown keys",
		},
		{
			name: "review_grace_days overflow bound",
			toml: `schema_version = 1
review_grace_days = 106752
[[source]]
id = "ok-src"
url = "https://example.com/docs"
units = ["firewall"]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub: "review_grace_days",
		},
		{
			name: "non-https url",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "bad-scheme"
url = "http://example.com/docs"
units = ["firewall"]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub:   "https",
			forbidSub: "http://example.com/docs",
		},
		{
			name: "empty hostname with port",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "empty-host"
url = "https://:443/docs"
units = ["firewall"]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub:   "non-empty hostname",
			forbidSub: ":443/docs",
		},
		{
			name: "embedded credentials in url never echoed",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "bad-creds"
url = "https://secretuser@example.com/docs"
units = ["firewall"]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub:   "credentials",
			forbidSub: "secretuser",
		},
		{
			name: "blank capability rejected",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "blank-cap"
url = "https://example.com/docs"
capabilities = [" "]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub: "invalid capability",
		},
		{
			name: "blank topic rejected",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "blank-topic"
url = "https://example.com/docs"
topics = [""]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub: "invalid topic",
		},
		{
			name: "unknown unit id",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "bad-unit"
url = "https://example.com/docs"
units = ["not-a-real-unit"]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub: "unknown unit",
		},
		{
			name: "missing units capabilities topics",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "orphan"
url = "https://example.com/docs"
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub: "at least one unit",
		},
		{
			name: "next_review before last_verified",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "bad-dates"
url = "https://example.com/docs"
units = ["firewall"]
purpose = "Test"
last_verified = "2026-11-24"
next_review = "2026-11-01"
`,
			wantSub: "before last_verified",
		},
		{
			name: "duplicate id",
			toml: `schema_version = 1
review_grace_days = 30
[[source]]
id = "dup"
url = "https://example.com/a"
units = ["firewall"]
purpose = "A"
last_verified = "2026-11-24"
next_review = "2027-05-24"
[[source]]
id = "dup"
url = "https://example.com/b"
units = ["firewall"]
purpose = "B"
last_verified = "2026-11-24"
next_review = "2027-05-24"
`,
			wantSub: "duplicate id",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, errs := registry.ParseSources([]byte(tc.toml))
			if len(errs) == 0 {
				t.Fatalf("expected validation error containing %q, got none", tc.wantSub)
			}
			var joined strings.Builder
			for _, e := range errs {
				joined.WriteString(e.Error())
				joined.WriteByte('\n')
			}
			errText := joined.String()
			if !strings.Contains(errText, tc.wantSub) {
				t.Fatalf("errors = %q, want substring %q", errText, tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(errText, tc.forbidSub) {
				t.Fatalf("errors = %q must not echo %q", errText, tc.forbidSub)
			}
		})
	}
}

func TestCheckReviewFreshnessWarnFailAndLargeGraceNoOverflow(t *testing.T) {
	t.Parallel()
	s := registry.Sources{
		SchemaVersion:   1,
		ReviewGraceDays: 30,
		Entries: []registry.SourceEntry{
			{ID: "fresh", NextReview: "2027-05-01"},
			{ID: "warn-overdue", NextReview: "2027-04-15"},
			{ID: "fail-overdue", NextReview: "2027-03-01"},
		},
	}
	now := time.Date(2027, 5, 1, 12, 0, 0, 0, time.UTC)
	findings := registry.CheckReviewFreshness(s, now)
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings, got %+v", findings)
	}
	if findings[0].ID != "warn-overdue" || findings[0].Severity != registry.ReviewSeverityWarn {
		t.Fatalf("finding[0] = %+v, want warn-overdue warn", findings[0])
	}
	if findings[1].ID != "fail-overdue" || findings[1].Severity != registry.ReviewSeverityFail {
		t.Fatalf("finding[1] = %+v, want fail-overdue fail", findings[1])
	}

	// Large ReviewGraceDays (106752 days would overflow time.Duration) stays warn without overflow.
	largeGrace := registry.Sources{
		SchemaVersion:   1,
		ReviewGraceDays: 106752,
		Entries:         []registry.SourceEntry{{ID: "overdue", NextReview: "2027-04-15"}},
	}
	largeFindings := registry.CheckReviewFreshness(largeGrace, now)
	if len(largeFindings) != 1 || largeFindings[0].Severity != registry.ReviewSeverityWarn {
		t.Fatalf("large grace findings = %+v, want single warn without overflow", largeFindings)
	}
}
