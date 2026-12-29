package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/ui"
	"github.com/sathyassn/agent-workstation-kit/internal/version"
)

const (
	flagFleetConfig     = "fleet-config"
	flagUserConfig      = "user-config"
	flagSet             = "set"
	flagReady           = "ready"
	flagFleet           = "fleet"
	flagExpectedVersion = "expected-version"

	ruleSchemaValidation = "schema-validation"
	configJSONVersion    = 1
	kitModulePath        = "github.com/sathyassn/agent-workstation-kit"
)

type configFlags struct {
	fleetConfig string
	userConfig  string
	sets        []string
}

type configGetItem struct {
	Key        schema.Key        `json:"key"`
	Value      any               `json:"value"`
	HasValue   bool              `json:"has_value"`
	Layer      schema.Layer      `json:"layer"`
	Source     string            `json:"source,omitempty"`
	IsOverride bool              `json:"is_override"`
	Rule       schema.SafetyRule `json:"rule,omitempty"`
}

type configGetResponse struct {
	SchemaVersion int             `json:"schema_version"`
	Key           schema.Key      `json:"key,omitempty"`
	Value         any             `json:"value,omitempty"`
	HasValue      bool            `json:"has_value,omitempty"`
	Layer         schema.Layer    `json:"layer,omitempty"`
	Source        string          `json:"source,omitempty"`
	IsOverride    bool            `json:"is_override,omitempty"`
	Rule          string          `json:"rule,omitempty"`
	Values        []configGetItem `json:"values,omitempty"`
}

type configSetResponse struct {
	SchemaVersion int        `json:"schema_version"`
	Applied       bool       `json:"applied"`
	Target        string     `json:"target"`
	Key           schema.Key `json:"key"`
	OldValue      any        `json:"old_value,omitempty"`
	HadOld        bool       `json:"had_old"`
	NewValue      any        `json:"new_value"`
	// KeptCopy is the copy of the old file that an apply kept beside it.
	KeptCopy string `json:"kept_copy,omitempty"`
	// Rewrites says that the file exists and is written again from its values,
	// so that its comments, blank lines and key order are lost.
	Rewrites bool `json:"rewrites_file"`
}

type configValidateResponse struct {
	SchemaVersion int            `json:"schema_version"`
	Valid         bool           `json:"valid"`
	Target        string         `json:"target,omitempty"`
	Ready         bool           `json:"ready"`
	Fleet         bool           `json:"fleet"`
	Issues        []schema.Issue `json:"issues"`
}

func configRenderer(cmd *cobra.Command, asJSON bool) ui.Renderer {
	mode := ui.ModePlain
	if asJSON {
		mode = ui.ModeJSON
	}
	return ui.NewRenderer(mode, cmd.OutOrStdout(), cmd.ErrOrStderr())
}

func writeConfigResult(out ui.Renderer, result any, plain string) error {
	if err := out.WriteResult(result, plain); err != nil {
		return fmt.Errorf("write config result: %w", err)
	}
	return nil
}

func newConfigCommand(opts Options, shared *sharedFlags) *cobra.Command {
	cfgFlags := &configFlags{}
	cfg := newGroupCommand(contract.CmdConfig.String(), "Show, change and check layered configuration")
	cfg.GroupID = groupConfig
	pf := cfg.PersistentFlags()
	pf.StringVar(&cfgFlags.fleetConfig, flagFleetConfig, "", "read fleet configuration layer from this TOML file")
	pf.StringVar(&cfgFlags.userConfig, flagUserConfig, "", "read or write user configuration layer in this TOML file")
	pf.StringArrayVar(&cfgFlags.sets, flagSet, nil, "override a configuration value as KEY=VALUE (repeatable)")

	cfg.AddCommand(
		newConfigGetCommand(opts, shared, cfgFlags),
		newConfigSetCommand(opts, shared, cfgFlags),
		newConfigExplainCommand(opts, shared, cfgFlags),
		newConfigValidateCommand(opts, shared, cfgFlags),
	)
	return cfg
}

func newConfigGetCommand(opts Options, shared *sharedFlags, cfgFlags *configFlags) *cobra.Command {
	return &cobra.Command{
		Use:   cmdConfigGet + " [KEY]",
		Short: "Show a value and the layer it comes from",
		Args:  cobra.MaximumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveConfigLayers(opts, shared, cfgFlags)
			if err != nil {
				return mapSchemaError(err)
			}
			out := configRenderer(cmd, shared.json)
			if len(args) == 0 {
				return writeConfigGetAll(out, shared.json, resolved)
			}
			return writeConfigGetOne(out, resolved, schema.Key(args[0]))
		}),
	}
}

func newConfigSetCommand(opts Options, shared *sharedFlags, cfgFlags *configFlags) *cobra.Command {
	return &cobra.Command{
		Use:   cmdConfigSet + " KEY VALUE",
		Short: "Set a value (previews unless --apply is given)",
		Args:  cobra.ExactArgs(2),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			rawKey, rawVal := args[0], args[1]
			targetLayer := schema.LayerMachine
			targetPath := shared.config
			if cfgFlags.userConfig != "" {
				targetLayer = schema.LayerUser
				targetPath = cfgFlags.userConfig
			}

			parsed, err := schema.ParseValueForKey(targetLayer, rawKey, rawVal)
			if err != nil {
				return mapSchemaError(err)
			}
			key := schema.Key(rawKey)
			if issues := schema.ValidateFieldValue(key, parsed); len(issues) > 0 {
				return mapSchemaError(&schema.ValidationError{Issues: issues})
			}
			if targetPath == "" {
				return &Error{
					Class: ClassUsage,
					Err:   fmt.Errorf("%w: set requires --config or --user-config", ErrUsage),
				}
			}

			target, err := resolveConfigTarget(targetPath)
			if err != nil {
				return err
			}
			snap, err := target.readSnapshot()
			if err != nil {
				return err
			}
			old := snap.data
			doc := make(map[string]any)
			const defaultPerm = fs.FileMode(0o600)
			switch {
			case snap.existed:
				loaded, loadErr := schema.LoadRawTOML(old)
				if loadErr != nil {
					return mapSchemaError(fmt.Errorf("cannot load %s: %w", targetPath, loadErr))
				}
				if dupErr := schema.CheckNoDuplicateKeys(loaded); dupErr != nil {
					return mapSchemaError(dupErr)
				}
				doc = loaded
			case targetLayer == schema.LayerUser:
				// User override files may be created on first --apply.
			default:
				return &Error{Class: ClassFailed, Err: fmt.Errorf("stat %s: %w", targetPath, os.ErrNotExist)}
			}

			oldVal, hadOld := schema.SetValueInMap(doc, key, parsed)
			if err := validateConfigSetResult(opts, shared, cfgFlags, targetLayer, targetPath, doc); err != nil {
				return mapSchemaError(err)
			}

			rendered, err := schema.RenderTOML(doc)
			if err != nil {
				return &Error{Class: ClassFailed, Err: err}
			}
			kept := ""
			if shared.apply {
				if kept, err = writeConfigSet(cmd, opts, target, snap, rendered, defaultPerm); err != nil {
					return err
				}
			}

			safeOld := schema.RedactValue(key, oldVal)
			safeNew := schema.RedactValue(key, parsed)
			resp := configSetResponse{
				SchemaVersion: configJSONVersion,
				Applied:       shared.apply,
				Target:        targetPath,
				Key:           key,
				OldValue:      safeOld,
				HadOld:        hadOld,
				NewValue:      safeNew,
				KeptCopy:      kept,
				Rewrites:      old != nil,
			}
			verb := "PREVIEW"
			if shared.apply {
				verb = "SET"
			}
			line := fmt.Sprintf("%s %s = %s in %s", verb, key, formatConfigValue(safeNew), targetPath)
			switch {
			case kept != "":
				line += "\nKEPT the old file as " + kept
			case old != nil && !shared.apply:
				line += "\n" + configRewriteNote
			}
			return writeConfigResult(configRenderer(cmd, shared.json), resp, line)
		}),
	}
}

// acquireConfigSetLock takes the account lock in writeConfigSet. Tests may wrap
// it to simulate an editor saving the file between readSnapshot and the
// pre-backup snapshot check.
var acquireConfigSetLock = holdConfigLock

// publishConfigSetFile is the snapshot-checked publisher used by writeConfigSet.
// Tests may wrap or replace it to simulate a write/sync error or a concurrent
// edit during backup.
var publishConfigSetFile = func(target configTarget, snap configSnapshot, rendered []byte, perm fs.FileMode) error {
	return target.publishSnapshot(snap, rendered, perm)
}

// keepConfigSetCopy is the backup helper used by writeConfigSet. Tests may wrap
// it to simulate an editor saving the file while the backup copy is being written.
var keepConfigSetCopy = func(target configTarget, old []byte, now time.Time) (string, error) {
	return target.keepCopy(old, now)
}

// writeConfigSet writes rendered under the lock of the account. It first checks
// that the file still has the snapshot snap that config set read, then keeps a
// copy of an existing file beside it, and then publishes against the checked
// snapshot (no-clobber for a new file, rechecked before atomic rename for an
// existing file). It returns the path of the copy, or "" for a new file.
func writeConfigSet(
	cmd *cobra.Command,
	opts Options,
	target configTarget,
	snap configSnapshot,
	rendered []byte,
	defaultPerm fs.FileMode,
) (string, error) {
	release, err := acquireConfigSetLock(cmd.Context(), opts, cmd.ErrOrStderr())
	if err != nil {
		return "", err
	}
	defer release()
	if err := target.checkUnchangedSnapshot(snap); err != nil {
		return "", err
	}
	kept := ""
	if snap.existed {
		if kept, err = keepConfigSetCopy(target, snap.data, time.Now()); err != nil {
			return "", err
		}
	}
	if err := publishConfigSetFile(target, snap, rendered, defaultPerm); err != nil {
		var cliErr *Error
		if kept != "" {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "KEPT the old file as %s\n", kept)
			if errors.As(err, &cliErr) {
				return kept, &Error{
					Class: cliErr.Class,
					Rule:  cliErr.Rule,
					Err:   fmt.Errorf("%w (kept a copy of the old file at %s)", cliErr.Err, kept),
				}
			}
			return kept, &Error{
				Class: ClassFailed,
				Err:   fmt.Errorf("%w (kept a copy of the old file at %s)", err, kept),
			}
		}
		if errors.As(err, &cliErr) {
			return "", cliErr
		}
		return "", &Error{Class: ClassFailed, Err: err}
	}
	return kept, nil
}

func validateConfigSetResult(
	opts Options,
	shared *sharedFlags,
	cfgFlags *configFlags,
	targetLayer schema.Layer,
	targetPath string,
	doc map[string]any,
) error {
	if targetLayer == schema.LayerMachine {
		ready := false
		if st, ok := doc[schema.KeyState.String()].(string); ok && st == schema.ProfileStateApproved.String() {
			ready = true
		}
		if issues := schema.ValidateRaw(doc, ready); len(issues) > 0 {
			return &schema.ValidationError{Issues: issues}
		}
		return nil
	}

	if issues := schema.ValidatePartialRaw(doc); len(issues) > 0 {
		return &schema.ValidationError{Issues: issues}
	}
	if shared.config == "" && cfgFlags.fleetConfig == "" {
		return nil
	}

	resOpts := schema.ResolveOptions{
		Getenv: opts.Getenv,
		User:   &schema.LayerSource{Path: targetPath, Data: doc},
	}
	if cfgFlags.fleetConfig != "" {
		data, err := schema.LoadRawFile(cfgFlags.fleetConfig)
		if err != nil {
			return fmt.Errorf("load fleet config: %w", err)
		}
		resOpts.Fleet = &schema.LayerSource{Path: cfgFlags.fleetConfig, Data: data}
	}
	if shared.config != "" {
		data, err := schema.LoadRawFile(shared.config)
		if err != nil {
			return fmt.Errorf("load machine config: %w", err)
		}
		resOpts.Machine = &schema.LayerSource{Path: shared.config, Data: data}
	}
	merged, err := schema.Resolve(resOpts)
	if err != nil {
		return fmt.Errorf("resolve merged config: %w", err)
	}
	explicit := merged.ToExplicitRawMap()
	if shared.config != "" {
		ready := false
		if st, ok := explicit[schema.KeyState.String()].(string); ok && st == schema.ProfileStateApproved.String() {
			ready = true
		}
		if issues := schema.ValidateRaw(explicit, ready); len(issues) > 0 {
			return &schema.ValidationError{Issues: issues}
		}
		return nil
	}
	if issues := schema.ValidatePartialRaw(explicit); len(issues) > 0 {
		return &schema.ValidationError{Issues: issues}
	}
	return nil
}

func newConfigExplainCommand(opts Options, shared *sharedFlags, cfgFlags *configFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbExplain.String() + " KEY",
		Short: "Explain a configuration field",
		Args:  cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveConfigLayers(opts, shared, cfgFlags)
			if err != nil {
				return mapSchemaError(err)
			}
			exp, err := resolved.Explain(schema.Key(args[0]))
			if err != nil {
				return mapSchemaError(err)
			}
			return writeConfigResult(configRenderer(cmd, shared.json), exp, formatConfigExplanation(exp))
		}),
	}
}

func newConfigValidateCommand(opts Options, shared *sharedFlags, cfgFlags *configFlags) *cobra.Command {
	var ready bool
	var fleet bool
	var expectedVersion string

	cmd := &cobra.Command{
		Use:   cmdConfigVal + " [PROFILE]",
		Short: "Check configuration against the schema",
		Args:  cobra.MaximumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			target := shared.config
			if len(args) == 1 {
				if target != "" {
					return &Error{
						Class: ClassUsage,
						Err:   fmt.Errorf("%w: supply either a positional path or --config, not both", ErrUsage),
					}
				}
				target = args[0]
			}
			if fleet {
				if target == "" {
					return &Error{
						Class: ClassUsage,
						Err:   fmt.Errorf("%w: --fleet requires a fleet directory path", ErrUsage),
					}
				}
				wantVersion, verErr := resolveFleetExpectedVersion(expectedVersion, opts.Version)
				if verErr != nil {
					return verErr
				}
				issues, err := schema.ValidateFleetDir(target, wantVersion)
				if err != nil {
					return &Error{Class: ClassFailed, Err: err}
				}
				return emitValidateResult(cmd, shared.json, target, true, true, issues)
			}

			hasOverlays := cfgFlags.fleetConfig != "" || cfgFlags.userConfig != "" || len(cfgFlags.sets) > 0
			if target != "" && !hasOverlays {
				envOverrides, envErr := schema.ResolveEnvLayer(opts.Getenv)
				if envErr != nil {
					return mapSchemaError(envErr)
				}
				raw, err := schema.LoadRawFile(target)
				if err != nil {
					return NewRefusal(ruleSchemaValidation, err)
				}
				if len(envOverrides) > 0 {
					fileIssues, fileErr := schema.CheckRawFileLayer(schema.LayerMachine, raw)
					if fileErr != nil {
						return mapSchemaError(fileErr)
					}
					if len(fileIssues) > 0 {
						return emitValidateResult(cmd, shared.json, target, ready, false, fileIssues)
					}
					for _, ov := range envOverrides {
						schema.SetValueInMap(raw, ov.Key, ov.Value)
					}
				} else if err := schema.CheckRawSafetyFloor(schema.LayerMachine, raw); err != nil {
					return mapSchemaError(err)
				}
				issues := schema.ValidateRaw(raw, ready)
				return emitValidateResult(cmd, shared.json, target, ready, false, issues)
			}

			localShared := *shared
			if target != "" {
				localShared.config = target
			}
			resolved, err := resolveConfigLayers(opts, &localShared, cfgFlags)
			if err != nil {
				return mapSchemaError(err)
			}
			issues := schema.ValidateRaw(resolved.ToExplicitRawMap(), ready)
			return emitValidateResult(cmd, shared.json, target, ready, false, issues)
		}),
	}
	cmd.Flags().BoolVar(&ready, flagReady, false, "require all apply-time decisions (approved state and no unresolved ask fields)")
	cmd.Flags().BoolVar(&fleet, flagFleet, false, "validate a fleet directory as one consistent unit")
	cmd.Flags().StringVar(&expectedVersion, flagExpectedVersion, "", "expected kit.lock version when validating with --fleet (defaults to running wskit version)")
	return cmd
}

func emitValidateResult(cmd *cobra.Command, asJSON bool, target string, ready, fleet bool, issues []schema.Issue) error {
	out := configRenderer(cmd, asJSON)
	if len(issues) > 0 {
		for _, iss := range issues {
			if err := out.WriteDiagnostic(fmt.Sprintf("ERROR %s: %s", iss.Path, iss.Message)); err != nil {
				return fmt.Errorf("write validation error: %w", err)
			}
		}
		return NewRefusal(ruleSchemaValidation, &schema.ValidationError{Issues: issues})
	}
	resp := configValidateResponse{
		SchemaVersion: configJSONVersion,
		Valid:         true,
		Target:        target,
		Ready:         ready,
		Fleet:         fleet,
		Issues:        []schema.Issue{},
	}
	label := target
	if label == "" {
		label = "layered-config"
	}
	kind := "profile"
	if fleet {
		kind = "fleet"
	}
	return writeConfigResult(out, resp, fmt.Sprintf("PASS %s %s", kind, label))
}

func resolveFleetExpectedVersion(explicit, runningVersion string) (string, error) {
	if v := strings.TrimSpace(explicit); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(runningVersion); v != "" && v != version.Dev {
		return v, nil
	}
	cwd, err := os.Getwd()
	if err == nil {
		if repoVer, ok := findRepoVersionFile(cwd); ok {
			return repoVer, nil
		}
	}
	return "", &Error{
		Class: ClassUsage,
		Err: fmt.Errorf(
			"%w: cannot check kit.lock pin for a %s build without a readable repository VERSION file; pass --%s",
			ErrUsage, version.Dev, flagExpectedVersion,
		),
	}
}

func findRepoVersionFile(startDir string) (string, bool) {
	dir := filepath.Clean(startDir)
	for {
		modPath := filepath.Join(dir, "go.mod")
		modBytes, err := os.ReadFile(modPath) //nolint:gosec // walking ancestors for this kit's go.mod
		if err == nil {
			if !isKitGoMod(modBytes) {
				return "", false
			}
			data, readErr := os.ReadFile(filepath.Join(dir, "VERSION")) //nolint:gosec // walking ancestors for this kit's VERSION file
			if readErr == nil {
				if v := strings.TrimSpace(string(data)); v != "" {
					return v, true
				}
			}
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func isKitGoMod(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		return len(fields) == 2 && fields[0] == "module" && fields[1] == kitModulePath
	}
	return false
}

func resolveConfigLayers(opts Options, shared *sharedFlags, cfgFlags *configFlags) (*schema.ResolvedConfig, error) {
	resOpts := schema.ResolveOptions{Getenv: opts.Getenv}
	if cfgFlags.fleetConfig != "" {
		data, err := schema.LoadRawFile(cfgFlags.fleetConfig)
		if err != nil {
			return nil, fmt.Errorf("load fleet config: %w", err)
		}
		resOpts.Fleet = &schema.LayerSource{Path: cfgFlags.fleetConfig, Data: data}
	}
	if shared.config != "" {
		data, err := schema.LoadRawFile(shared.config)
		if err != nil {
			return nil, fmt.Errorf("load machine config: %w", err)
		}
		resOpts.Machine = &schema.LayerSource{Path: shared.config, Data: data}
	}
	if cfgFlags.userConfig != "" {
		data, err := schema.LoadRawFile(cfgFlags.userConfig)
		if err != nil {
			return nil, fmt.Errorf("load user config: %w", err)
		}
		resOpts.User = &schema.LayerSource{Path: cfgFlags.userConfig, Data: data}
	}
	for _, expr := range cfgFlags.sets {
		k, v, ok := strings.Cut(expr, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, &Error{
				Class: ClassUsage,
				Err:   fmt.Errorf("%w: --set %q must be KEY=VALUE", ErrUsage, expr),
			}
		}
		resOpts.Flags = append(resOpts.Flags, schema.FlagOverride{
			Key:      strings.TrimSpace(k),
			RawValue: v,
		})
	}
	resolved, err := schema.Resolve(resOpts)
	if err != nil {
		return nil, fmt.Errorf("resolve configuration layers: %w", err)
	}
	return resolved, nil
}

func mapSchemaError(err error) error {
	var cliErr *Error
	if errors.As(err, &cliErr) {
		return cliErr
	}
	var sfErr *schema.SafetyFloorError
	if errors.As(err, &sfErr) {
		return NewRefusal(sfErr.Rule.String(), sfErr)
	}
	var valErr *schema.ValidationError
	if errors.As(err, &valErr) {
		return NewRefusal(ruleSchemaValidation, valErr)
	}
	if errors.Is(err, schema.ErrUnknownKey) || errors.Is(err, schema.ErrInvalidValue) {
		return &Error{Class: ClassUsage, Err: fmt.Errorf("%w: %w", ErrUsage, err)}
	}
	return &Error{Class: ClassFailed, Err: err}
}

func writeConfigGetOne(out ui.Renderer, resolved *schema.ResolvedConfig, key schema.Key) error {
	if sf, ok := schema.LookupSafetyFloor(key); ok && !sf.HasRequiredValue {
		resp := configGetResponse{
			SchemaVersion: configJSONVersion,
			Key:           key,
			Value:         "enforced",
			HasValue:      true,
			Layer:         schema.LayerSafetyFloor,
			Rule:          sf.Rule.String(),
		}
		line := fmt.Sprintf("%s = enforced (layer: %s, rule: %s)", key, schema.LayerSafetyFloor, sf.Rule)
		return writeConfigResult(out, resp, line)
	}
	if _, ok := schema.LookupField(key); !ok {
		return mapSchemaError(fmt.Errorf("%w: %q", schema.ErrUnknownKey, key))
	}
	rv, found := resolved.Get(key)
	resp := configGetResponse{
		SchemaVersion: configJSONVersion,
		Key:           key,
		Value:         rv.Value,
		HasValue:      found,
		Layer:         rv.Layer,
		Source:        rv.Source,
		IsOverride:    rv.IsOverride,
	}
	if !found {
		return writeConfigResult(out, resp, fmt.Sprintf("%s = <unset>", key))
	}
	line := fmt.Sprintf("%s = %s (layer: %s", key, formatConfigValue(rv.Value), rv.Layer)
	if rv.Source != "" {
		line += ", source: " + rv.Source
	}
	return writeConfigResult(out, resp, line+")")
}

func appendf(b *bytes.Buffer, format string, args ...any) {
	b.Write(fmt.Appendf(nil, format, args...))
}

func writeConfigGetAll(out ui.Renderer, asJSON bool, resolved *schema.ResolvedConfig) error {
	all := resolved.All()
	if asJSON {
		items := make([]configGetItem, len(all))
		for i, rv := range all {
			items[i] = configGetItem{
				Key:        rv.Key,
				Value:      rv.Value,
				HasValue:   true,
				Layer:      rv.Layer,
				Source:     rv.Source,
				IsOverride: rv.IsOverride,
			}
		}
		return writeConfigResult(out, configGetResponse{
			SchemaVersion: configJSONVersion,
			Values:        items,
		}, "")
	}
	var b bytes.Buffer
	for _, rv := range all {
		appendf(&b, "%s = %s (layer: %s)\n", rv.Key, formatConfigValue(rv.Value), rv.Layer)
	}
	if b.Len() == 0 {
		return nil
	}
	return writeConfigResult(out, nil, strings.TrimSuffix(b.String(), "\n"))
}

func formatConfigExplanation(exp schema.FieldExplanation) string {
	var b bytes.Buffer
	appendf(&b, "key:          %s\n", exp.Key)
	if exp.HasValue {
		appendf(&b, "value:        %s\n", formatConfigValue(exp.Value))
		appendf(&b, "layer:        %s\n", exp.Layer)
		if exp.Source != "" {
			appendf(&b, "source:       %s\n", exp.Source)
		}
	} else {
		b.WriteString("value:        <unset>\n")
		b.WriteString("layer:        unset\n")
	}
	appendf(&b, "configurable: %t\n", exp.Configurable)
	if exp.Rule != "" {
		appendf(&b, "rule:         %s\n", exp.Rule)
	}
	if exp.HasDefault {
		appendf(&b, "default:      %s\n", formatConfigValue(exp.Default))
	}
	if exp.EnvVar != "" {
		appendf(&b, "env:          %s\n", exp.EnvVar)
	}
	if exp.Stage != "" {
		appendf(&b, "stage:        %s\n", exp.Stage)
	}
	appendf(&b, "what:         %s\n", exp.What)
	appendf(&b, "why:          %s\n", exp.Why)
	if len(exp.Options) > 0 {
		b.WriteString("options:\n")
		for _, opt := range exp.Options {
			b.WriteString("  - " + opt + "\n")
		}
	}
	if exp.Recommended != "" {
		appendf(&b, "recommended:  %s\n", exp.Recommended)
	}
	appendf(&b, "risk:         %s\n", exp.Risk)
	appendf(&b, "undo:         %s\n", exp.Undo)
	if exp.ManualEquivalent != "" {
		appendf(&b, "manual:       %s\n", exp.ManualEquivalent)
	}
	if len(exp.Layers) > 0 {
		b.WriteString("layers:\n")
		for _, entry := range exp.Layers {
			if entry.Source != "" {
				appendf(&b, "  %s: %s (%s)\n", entry.Layer, formatConfigValue(entry.Value), entry.Source)
			} else {
				appendf(&b, "  %s: %s\n", entry.Layer, formatConfigValue(entry.Value))
			}
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func formatConfigValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "<nil>"
	case string:
		return x
	case []string:
		return "[" + strings.Join(x, ", ") + "]"
	case []any:
		parts := make([]string, len(x))
		for i, item := range x {
			parts[i] = fmt.Sprint(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return fmt.Sprint(v)
	}
}
