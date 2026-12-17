package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Review finding severities and bounds for registry/sources.toml entries.
const (
	ReviewSeverityWarn = "warn"
	ReviewSeverityFail = "fail"
	MaxReviewGraceDays = 3650
)

var (
	sourceIDPattern     = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	capabilityIDPattern = regexp.MustCompile(`^CAP-\d{3}$`)
)

// Sources is the decoded registry/sources.toml document (EPC-026 AC-3).
type Sources struct {
	SchemaVersion   int           `toml:"schema_version"`
	ReviewGraceDays int           `toml:"review_grace_days"`
	Entries         []SourceEntry `toml:"source"`
}

// SourceEntry is one curated authoritative reference in registry/sources.toml.
type SourceEntry struct {
	ID           string   `toml:"id"`
	URL          string   `toml:"url"`
	Units        []string `toml:"units"`
	Capabilities []string `toml:"capabilities"`
	Topics       []string `toml:"topics"`
	Purpose      string   `toml:"purpose"`
	LastVerified string   `toml:"last_verified"`
	NextReview   string   `toml:"next_review"`
}

// ReviewFinding reports an overdue source entry relative to a given date.
type ReviewFinding struct {
	ID         string
	NextReview string
	Severity   string
	Message    string
}

// ParseSources decodes and strictly validates registry/sources.toml bytes.
func ParseSources(data []byte) (Sources, []error) {
	var doc Sources
	md, err := toml.Decode(string(data), &doc)
	if err != nil {
		return Sources{}, []error{fmt.Errorf("decode registry/sources.toml: %w", err)}
	}
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		add("registry/sources.toml has unknown keys: %v", undecoded)
	}
	if doc.SchemaVersion != 1 {
		add("registry/sources.toml schema_version = %d, want 1", doc.SchemaVersion)
	}
	if doc.ReviewGraceDays < 0 || doc.ReviewGraceDays > MaxReviewGraceDays {
		add("registry/sources.toml review_grace_days = %d, must be between 0 and %d", doc.ReviewGraceDays, MaxReviewGraceDays)
	}
	if len(doc.Entries) == 0 {
		add("registry/sources.toml has no [[source]] entries")
	}

	seenID := make(map[string]bool, len(doc.Entries))
	for i, e := range doc.Entries {
		label := fmt.Sprintf("source[%d]", i)
		if e.ID != "" {
			label = fmt.Sprintf("source %q", e.ID)
		}
		if !sourceIDPattern.MatchString(e.ID) {
			add("%s: invalid id %q (want lowercase kebab-case)", label, e.ID)
		} else if seenID[e.ID] {
			add("%s: duplicate id %q", label, e.ID)
		} else {
			seenID[e.ID] = true
		}

		if err := validateSourceURL(e.URL); err != nil {
			add("%s: %v", label, err)
		}
		if len(e.Units) == 0 && len(e.Capabilities) == 0 && len(e.Topics) == 0 {
			add("%s: must list at least one unit, capability, or topic", label)
		}
		for _, u := range e.Units {
			if !contract.UnitID(u).Valid() {
				add("%s: unknown unit %q", label, u)
			}
		}
		for _, capID := range e.Capabilities {
			if !capabilityIDPattern.MatchString(capID) {
				add("%s: invalid capability %q (want CAP-NNN)", label, capID)
			}
		}
		for _, topic := range e.Topics {
			if !sourceIDPattern.MatchString(topic) {
				add("%s: invalid topic %q (want lowercase kebab-case)", label, topic)
			}
		}
		if strings.TrimSpace(e.Purpose) == "" {
			add("%s: purpose is required", label)
		}

		lv, lvErr := time.Parse(time.DateOnly, e.LastVerified)
		if lvErr != nil {
			add("%s: last_verified %q is not YYYY-MM-DD", label, e.LastVerified)
		}
		nr, nrErr := time.Parse(time.DateOnly, e.NextReview)
		if nrErr != nil {
			add("%s: next_review %q is not YYYY-MM-DD", label, e.NextReview)
		}
		if lvErr == nil && nrErr == nil && nr.Before(lv) {
			add("%s: next_review %s is before last_verified %s", label, e.NextReview, e.LastVerified)
		}
	}

	return doc, errs
}

// validateSourceURL validates raw without echoing raw URL contents in error
// messages so malformed URLs with embedded credentials are never leaked.
func validateSourceURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed != raw {
		return errors.New("url must be non-empty without surrounding whitespace")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return errors.New("url is malformed")
	}
	if u.Scheme != "https" {
		return errors.New("url must use https scheme")
	}
	if u.Hostname() == "" {
		return errors.New("url must include a non-empty hostname")
	}
	if u.User != nil {
		return errors.New("url must not embed credentials")
	}
	return nil
}

// LoadEmbeddedSources reads and validates registry/sources.toml embedded in
// the binary via wskit.RegistryFS().
func LoadEmbeddedSources() (Sources, error) {
	data, err := fs.ReadFile(wskit.RegistryFS(), "registry/sources.toml")
	if err != nil {
		return Sources{}, fmt.Errorf("read embedded registry/sources.toml: %w", err)
	}
	doc, errs := ParseSources(data)
	if len(errs) > 0 {
		return Sources{}, fmt.Errorf("validate registry/sources.toml: %w", errs[0])
	}
	return doc, nil
}

// CheckReviewFreshness compares each entry's next_review date against now
// using calendar-day arithmetic (immune to time.Duration overflow): overdue
// entries within ReviewGraceDays warn; entries past the grace period fail.
func CheckReviewFreshness(s Sources, now time.Time) []ReviewFinding {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	graceDays := s.ReviewGraceDays
	if graceDays < 0 {
		graceDays = 0
	}
	var findings []ReviewFinding
	for _, e := range s.Entries {
		nr, err := time.Parse(time.DateOnly, e.NextReview)
		if err != nil {
			continue
		}
		if !today.After(nr) {
			continue
		}
		deadline := nr.AddDate(0, 0, graceDays)
		if today.After(deadline) {
			findings = append(findings, ReviewFinding{
				ID:         e.ID,
				NextReview: e.NextReview,
				Severity:   ReviewSeverityFail,
				Message:    fmt.Sprintf("source %q review overdue past %d-day grace period (next_review=%s)", e.ID, graceDays, e.NextReview),
			})
		} else {
			findings = append(findings, ReviewFinding{
				ID:         e.ID,
				NextReview: e.NextReview,
				Severity:   ReviewSeverityWarn,
				Message:    fmt.Sprintf("source %q review overdue within %d-day grace period (next_review=%s)", e.ID, graceDays, e.NextReview),
			})
		}
	}
	return findings
}

// SourcesForUnit returns every ExplainSource associated with unit in registry order.
func SourcesForUnit(s Sources, unit contract.UnitID) []contract.ExplainSource {
	target := string(unit)
	var out []contract.ExplainSource
	for _, e := range s.Entries {
		if slices.Contains(e.Units, target) {
			out = append(out, e.toExplainSource())
		}
	}
	if out == nil {
		return []contract.ExplainSource{}
	}
	return out
}

// SourcesForCapability returns every ExplainSource associated with capID.
func SourcesForCapability(s Sources, capID string) []contract.ExplainSource {
	var out []contract.ExplainSource
	for _, e := range s.Entries {
		if slices.Contains(e.Capabilities, capID) {
			out = append(out, e.toExplainSource())
		}
	}
	if out == nil {
		return []contract.ExplainSource{}
	}
	return out
}

// SourcesForTopic returns every ExplainSource associated with topic.
func SourcesForTopic(s Sources, topic string) []contract.ExplainSource {
	var out []contract.ExplainSource
	for _, e := range s.Entries {
		if slices.Contains(e.Topics, topic) {
			out = append(out, e.toExplainSource())
		}
	}
	if out == nil {
		return []contract.ExplainSource{}
	}
	return out
}

// RenderUnitSourcesMarkdown renders the authoritative sources section for a
// unit's documentation page (EPC-026 AC-3), escaping parentheses in Markdown
// link destinations.
func RenderUnitSourcesMarkdown(s Sources, unit contract.UnitID) string {
	sources := SourcesForUnit(s, unit)
	if len(sources) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Primary sources\n\n")
	for _, src := range sources {
		dest := escapeMarkdownDestination(src.URL)
		label := strings.ReplaceAll(src.URL, "]", `\]`)
		b.WriteString("- [" + label + "](" + dest + ") — " + src.Purpose + " (verified " + src.LastVerified + ")\n")
	}
	return b.String()
}

func escapeMarkdownDestination(rawURL string) string {
	replacer := strings.NewReplacer("(", "%28", ")", "%29", " ", "%20")
	return replacer.Replace(rawURL)
}

func (e SourceEntry) toExplainSource() contract.ExplainSource {
	return contract.ExplainSource{
		URL:          e.URL,
		Purpose:      e.Purpose,
		LastVerified: e.LastVerified,
	}
}
