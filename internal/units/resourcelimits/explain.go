package resourcelimits

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

// SettingExplanation pairs a schema-conforming contract.Explain document with
// the full registry entry and human change instructions for plain output.
type SettingExplanation struct {
	Explain     contract.Explain
	Entry       registry.ResourceDefaultEntry
	HowToChange string
	VariesBy    []string
}

// ExplainUnit builds the structured contract.Explain document for the
// resource-limits unit using curated primary sources from registry/sources.toml.
func ExplainUnit(cat *registry.ResourceCatalog) (contract.Explain, error) {
	if cat == nil {
		var err error
		cat, err = registry.LoadEmbeddedResourceCatalog()
		if err != nil {
			return contract.Explain{}, fmt.Errorf("load resource catalog: %w", err)
		}
	}
	unitSources := cat.SourcesForUnit(contract.UnitResourceLimits)
	sources := make([]contract.ExplainSource, 0, len(unitSources))
	for _, s := range unitSources {
		sources = append(sources, contract.ExplainSource{
			URL:          s.URL,
			Purpose:      s.Purpose,
			LastVerified: s.LastVerified,
		})
	}
	defJSON, err := json.Marshal(cat.Defaults.Policy)
	if err != nil {
		return contract.Explain{}, fmt.Errorf("marshal resource-limits default: %w", err)
	}
	return contract.Explain{
		SchemaVersion: 1,
		Subject:       contract.UnitResourceLimits.String(),
		What:          "Machine-wide resource controls for agent work: reserve-based memory and CPU ceilings on Linux, and launchd limits, ProcessType, taskpolicy QoS wrapper and memory-pressure policy on macOS.",
		Why:           "Keeps the OS, desktop, SSH and agent manager responsive under heavy concurrent agent workloads while recording platform gaps transparently.",
		Options: []string{
			"measured-balanced (default): reserve-based sizing with Linux cgroups/oomd or macOS launchd/taskpolicy equivalents",
			"Override any individual setting under [resources] in the profile or with --set resources.<key>=<value>",
		},
		Default:          json.RawMessage(defJSON),
		Risk:             "On Linux, lowering reserves below measured non-agent use risks host stalls. On macOS, the OS has no per-group memory ceiling, so memory protection relies on QoS priority and runner memory-pressure admission/stop.",
		Undo:             "Run `wskit resource-limits revert --apply` to restore backed-up files and prior launchd limits, and clear the custom terminal shell in Orca.",
		ManualEquivalent: "On Linux, manage /etc/systemd/user/agent-work.slice and agent.slice.d. On macOS, run launchctl limit maxfiles/maxproc, install the LaunchDaemon plist, configure launchd ProcessType and run shells via taskpolicy -c utility nice -n 5.",
		Sources:          sources,
	}, nil
}

// ExplainSetting resolves one resource default setting by its full setting
// name (e.g. "resources.macos_qos") or bare key ("macos_qos").
func ExplainSetting(cat *registry.ResourceCatalog, name string) (SettingExplanation, error) {
	if cat == nil {
		var err error
		cat, err = registry.LoadEmbeddedResourceCatalog()
		if err != nil {
			return SettingExplanation{}, fmt.Errorf("load resource catalog: %w", err)
		}
	}
	entry, ok := cat.LookupSetting(name)
	if !ok {
		return SettingExplanation{}, fmt.Errorf("%w: %s", registry.ErrSettingNotFound, sanitiseSubjectForError(name))
	}
	exp, err := entry.ToExplain()
	if err != nil {
		return SettingExplanation{}, fmt.Errorf("build explanation for %s: %w", entry.Info.Setting, err)
	}
	return SettingExplanation{
		Explain:     exp,
		Entry:       entry,
		HowToChange: entry.Info.HowToChange,
		VariesBy:    entry.Info.VariesBy,
	}, nil
}

// FormatSettingExplainPlain formats one resource default explanation for plain
// terminal output, showing the default value, its reason, its sources and how
// to change it (TSK-032 AC-2).
func FormatSettingExplainPlain(se SettingExplanation) string {
	var b bytes.Buffer
	b.Write(fmt.Appendf(nil, "subject:           %s\n", se.Explain.Subject))
	b.Write(fmt.Appendf(nil, "default:           %v\n", se.Entry.Default))
	b.Write(fmt.Appendf(nil, "what:              %s\n", se.Explain.What))
	b.Write(fmt.Appendf(nil, "reason:            %s\n", se.Explain.Why))
	b.Write(fmt.Appendf(nil, "how to change:     %s\n", se.HowToChange))
	if len(se.VariesBy) > 0 {
		b.Write(fmt.Appendf(nil, "varies by:         %s\n", strings.Join(se.VariesBy, "; ")))
	}
	if len(se.Explain.Options) > 0 {
		b.WriteString("options:\n")
		for _, opt := range se.Explain.Options {
			b.Write(fmt.Appendf(nil, "  - %s\n", opt))
		}
	}
	b.Write(fmt.Appendf(nil, "risk:              %s\n", se.Explain.Risk))
	b.Write(fmt.Appendf(nil, "undo:              %s\n", se.Explain.Undo))
	b.Write(fmt.Appendf(nil, "manual equivalent: %s\n", se.Explain.ManualEquivalent))
	if len(se.Explain.Sources) > 0 {
		b.WriteString("sources:\n")
		for _, s := range se.Explain.Sources {
			b.Write(fmt.Appendf(nil, "  - %s (%s; verified %s)\n", s.URL, s.Purpose, s.LastVerified))
		}
	}
	return b.String()
}

// FormatUnitExplainPlain formats the resource-limits unit explanation and the
// summary table of every resource default from registry/presets.toml.
func FormatUnitExplainPlain(exp contract.Explain, cat *registry.ResourceCatalog) string {
	var b bytes.Buffer
	b.Write(fmt.Appendf(nil, "subject:           %s\n", exp.Subject))
	b.Write(fmt.Appendf(nil, "what:              %s\n", exp.What))
	b.Write(fmt.Appendf(nil, "reason:            %s\n", exp.Why))
	b.Write(fmt.Appendf(nil, "risk:              %s\n", exp.Risk))
	b.Write(fmt.Appendf(nil, "undo:              %s\n", exp.Undo))
	b.Write(fmt.Appendf(nil, "manual equivalent: %s\n", exp.ManualEquivalent))
	if cat != nil && len(cat.Entries) > 0 {
		b.WriteString("\nresource defaults (run `wskit explain SETTING` for full detail):\n")
		for _, entry := range cat.Entries {
			srcIDs := strings.Join(entry.Info.Sources, ", ")
			b.Write(fmt.Appendf(nil, "  - %s = %v\n", entry.Info.Setting, entry.Default))
			b.Write(fmt.Appendf(nil, "    reason:        %s\n", entry.Info.Reason))
			b.Write(fmt.Appendf(nil, "    how to change: %s\n", entry.Info.HowToChange))
			b.Write(fmt.Appendf(nil, "    sources:       %s\n", srcIDs))
		}
	}
	if len(exp.Sources) > 0 {
		b.WriteString("\nsources:\n")
		for _, s := range exp.Sources {
			b.Write(fmt.Appendf(nil, "  - %s (%s; verified %s)\n", s.URL, s.Purpose, s.LastVerified))
		}
	}
	return b.String()
}

// FormatSourcesPlain renders a unit's curated primary sources for
// `wskit explain UNIT --sources` (SPC-001 "References").
func FormatSourcesPlain(subject string, sources []contract.ExplainSource) string {
	var b bytes.Buffer
	b.Write(fmt.Appendf(nil, "sources for %s:\n", subject))
	for _, s := range sources {
		b.Write(fmt.Appendf(nil, "  - %s\n    purpose:       %s\n    last_verified: %s\n", s.URL, s.Purpose, s.LastVerified))
	}
	return b.String()
}

const redactedToken = "<redacted>"

func sanitiseSubjectForError(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 64 {
		return redactedToken
	}
	for _, r := range trimmed {
		isSafe := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if !isSafe {
			return redactedToken
		}
	}
	return trimmed
}
