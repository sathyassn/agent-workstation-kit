package remotedesktop

import (
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted in contract.Inputs.Config.
const (
	ConfigKeyMode    contract.ConfigKey = "remote_desktop.mode"
	ConfigKeyPrivacy contract.ConfigKey = "remote_desktop.privacy"

	osLinux = "linux"
	osMacOS = "macos"
)

// Mode is the closed enum of allowed values for remote_desktop.mode.
type Mode string

// Allowed remote_desktop.mode values (TSK-048 AC-1).
const (
	ModePhysical Mode = "physical"
	ModeVirtual  Mode = "virtual"
)

// Valid reports whether m is a supported Mode.
func (m Mode) Valid() bool {
	return m == ModePhysical || m == ModeVirtual
}

// Config is the validated remote-desktop configuration.
type Config struct {
	Mode           Mode
	DefaultMode    Mode
	Privacy        bool
	DefaultPrivacy bool
	NonDefaults    []contract.ConfigKey
}

// ParseConfig validates remote_desktop.mode and remote_desktop.privacy for
// osName and whether a person logs in locally on the host. On macOS, virtual
// mode is refused with the reason (TSK-048 AC-1).
func ParseConfig(osName string, localLogin bool, raw map[contract.ConfigKey]string) (Config, error) {
	if osName != osLinux && osName != osMacOS {
		return Config{}, fmt.Errorf("%w: %q", ErrUnsupportedOS, osName)
	}
	preset, err := PresetDefaults()
	if err != nil {
		return Config{}, err
	}

	defaultMode := preset.ModeLocalLogin
	if osName == osLinux && !localLogin {
		defaultMode = preset.ModeHeadless
	}

	mode := defaultMode
	var nonDefaults []contract.ConfigKey
	if val, ok := raw[ConfigKeyMode]; ok {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return Config{}, &ValidationError{
				Field:   ConfigKeyMode,
				Message: fmt.Sprintf("must not be empty when set (want %q or %q)", ModePhysical, ModeVirtual),
			}
		}
		m := Mode(trimmed)
		if !m.Valid() {
			return Config{}, &ValidationError{
				Field:   ConfigKeyMode,
				Message: fmt.Sprintf("invalid value %q (want %q or %q)", val, ModePhysical, ModeVirtual),
			}
		}
		mode = m
	}

	if osName == osMacOS && mode == ModeVirtual {
		return Config{}, &ValidationError{
			Field:   ConfigKeyMode,
			Message: "virtual mode is not supported on macOS: Screen Sharing and NoMachine always share the physical console session",
		}
	}
	if osName == osLinux && localLogin && mode == ModeVirtual {
		return Config{}, &ValidationError{
			Field:   ConfigKeyMode,
			Message: "virtual mode is allowed only on headless Linux machines where no person logs in locally; use physical to share the console desktop",
		}
	}
	if mode != defaultMode {
		nonDefaults = append(nonDefaults, ConfigKeyMode)
	}

	privacy := preset.Privacy
	if val, ok := raw[ConfigKeyPrivacy]; ok {
		trimmed := strings.ToLower(strings.TrimSpace(val))
		switch trimmed {
		case "true", "on", "1", "yes":
			privacy = true
		case "false", "off", "0", "no":
			privacy = false
		default:
			return Config{}, &ValidationError{
				Field:   ConfigKeyPrivacy,
				Message: fmt.Sprintf("invalid boolean %q (want true/false or on/off)", val),
			}
		}
	}
	if privacy != preset.Privacy {
		nonDefaults = append(nonDefaults, ConfigKeyPrivacy)
	}

	return Config{
		Mode:           mode,
		DefaultMode:    defaultMode,
		Privacy:        privacy,
		DefaultPrivacy: preset.Privacy,
		NonDefaults:    nonDefaults,
	}, nil
}
