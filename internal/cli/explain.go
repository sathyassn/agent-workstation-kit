package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

const flagSources = "sources"

func newExplainCommand(shared *sharedFlags) *cobra.Command {
	var sourcesOnly bool
	cmd := &cobra.Command{
		Use:   contract.VerbExplain.String() + " SUBJECT",
		Short: "Explain a unit or a configuration field",
		Args:  cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			return runExplain(cmd, shared.json, sourcesOnly, args[0])
		}),
	}
	cmd.Flags().BoolVar(&sourcesOnly, flagSources, false, "list only curated primary sources from registry/sources.toml")
	return cmd
}

func runExplain(cmd *cobra.Command, asJSON, sourcesOnly bool, subject string) error {
	cat, err := registry.LoadEmbeddedResourceCatalog()
	if err != nil {
		return &Error{Class: ClassFailed, Err: fmt.Errorf("load resource catalog: %w", err)}
	}
	out := configRenderer(cmd, asJSON)

	// 1. The resource-limits unit itself.
	if subject == contract.UnitResourceLimits.String() {
		exp, expErr := resourcelimits.ExplainUnit(cat)
		if expErr != nil {
			return &Error{Class: ClassFailed, Err: expErr}
		}
		if sourcesOnly && !asJSON {
			return writeExplainResult(out, exp, strings.TrimSuffix(resourcelimits.FormatSourcesPlain(exp.Subject, exp.Sources), "\n"))
		}
		return writeExplainResult(out, exp, strings.TrimSuffix(resourcelimits.FormatUnitExplainPlain(exp, cat), "\n"))
	}

	// 2. Any resource default setting in registry/presets.toml.
	if se, seErr := resourcelimits.ExplainSetting(cat, subject); seErr == nil {
		if sourcesOnly && !asJSON {
			return writeExplainResult(out, se.Explain, strings.TrimSuffix(resourcelimits.FormatSourcesPlain(se.Explain.Subject, se.Explain.Sources), "\n"))
		}
		return writeExplainResult(out, se.Explain, strings.TrimSuffix(resourcelimits.FormatSettingExplainPlain(se), "\n"))
	}

	// 3. Any field in schema/profile.toml.
	if spec, ok := schema.LookupField(schema.Key(subject)); ok {
		exp, fErr := schemaFieldToExplain(spec, cat)
		if fErr != nil {
			return &Error{Class: ClassFailed, Err: fErr}
		}
		if sourcesOnly && !asJSON {
			return writeExplainResult(out, exp, strings.TrimSuffix(resourcelimits.FormatSourcesPlain(exp.Subject, exp.Sources), "\n"))
		}
		return writeExplainResult(out, exp, strings.TrimSuffix(formatGenericExplainPlain(exp), "\n"))
	}

	// 4. Any other catalog unit with curated references in registry/sources.toml.
	unitID := contract.UnitID(subject)
	if unitID.Valid() {
		unitSources := registry.SourcesForUnit(cat.Sources, unitID)
		exp := contract.Explain{
			SchemaVersion:    1,
			Subject:          unitID.String(),
			What:             "Setup unit " + unitID.String() + ".",
			Why:              "Managed unit in registry/units.toml.",
			Options:          []string{},
			Default:          json.RawMessage("null"),
			Risk:             "Preview with `wskit " + unitID.String() + " plan` before applying.",
			Undo:             "Revert with `wskit " + unitID.String() + " revert --apply`.",
			ManualEquivalent: "See docs/ for the manual configuration steps of " + unitID.String() + ".",
			Sources:          unitSources,
		}
		if sourcesOnly && !asJSON {
			return writeExplainResult(out, exp, strings.TrimSuffix(resourcelimits.FormatSourcesPlain(exp.Subject, exp.Sources), "\n"))
		}
		return writeExplainResult(out, exp, strings.TrimSuffix(formatGenericExplainPlain(exp), "\n"))
	}

	return &Error{
		Class: ClassUsage,
		Err:   fmt.Errorf("%w: unknown explain subject", ErrUsage),
	}
}

func writeExplainResult(out interface{ WriteResult(any, string) error }, exp contract.Explain, plain string) error {
	if err := out.WriteResult(exp, plain); err != nil {
		return fmt.Errorf("write explain output: %w", err)
	}
	return nil
}

func schemaFieldToExplain(spec schema.FieldSpec, cat *registry.ResourceCatalog) (contract.Explain, error) {
	var defVal any
	if spec.HasDefault {
		defVal = spec.Default
	}
	defRaw, err := json.Marshal(defVal)
	if err != nil {
		return contract.Explain{}, fmt.Errorf("marshal default for %s: %w", spec.Key, err)
	}
	opts := slices.Clone(spec.Options)
	if opts == nil {
		opts = []string{}
	}
	manual := spec.ManualEquivalent
	if manual == "" {
		manual = "Edit " + spec.Key.String() + " directly in the machine profile."
	}
	var sources []contract.ExplainSource
	if spec.Stage == contract.StageResources.String() && cat != nil {
		for _, s := range cat.SourcesForUnit(contract.UnitResourceLimits) {
			sources = append(sources, contract.ExplainSource{
				URL:          s.URL,
				Purpose:      s.Purpose,
				LastVerified: s.LastVerified,
			})
		}
	}
	if sources == nil {
		sources = []contract.ExplainSource{}
	}
	return contract.Explain{
		SchemaVersion:    1,
		Subject:          spec.Key.String(),
		What:             spec.What,
		Why:              spec.Why,
		Options:          opts,
		Default:          json.RawMessage(defRaw),
		Risk:             spec.Risk,
		Undo:             spec.Undo,
		ManualEquivalent: manual,
		Sources:          sources,
	}, nil
}

func formatGenericExplainPlain(exp contract.Explain) string {
	var b bytes.Buffer
	appendf(&b, "subject:           %s\n", exp.Subject)
	appendf(&b, "default:           %s\n", string(exp.Default))
	appendf(&b, "what:              %s\n", exp.What)
	appendf(&b, "reason:            %s\n", exp.Why)
	if len(exp.Options) > 0 {
		b.WriteString("options:\n")
		for _, opt := range exp.Options {
			appendf(&b, "  - %s\n", opt)
		}
	}
	appendf(&b, "risk:              %s\n", exp.Risk)
	appendf(&b, "undo:              %s\n", exp.Undo)
	appendf(&b, "manual equivalent: %s\n", exp.ManualEquivalent)
	if len(exp.Sources) > 0 {
		b.WriteString("sources:\n")
		for _, s := range exp.Sources {
			appendf(&b, "  - %s (%s; verified %s)\n", s.URL, s.Purpose, s.LastVerified)
		}
	}
	return b.String()
}
