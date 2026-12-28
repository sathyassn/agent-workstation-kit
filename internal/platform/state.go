package platform

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors returned by StateProvider implementations and the provider
// registry. They are sentinels for errors.Is and are never reassigned.
var (
	// ErrStateKeyNotFound reports a StateKey a provider does not own or know.
	ErrStateKeyNotFound = errors.New("state key not found")
	// ErrStateNotSet reports a key that the provider knows and that has no value
	// now. An empty value is something else and is no error. The engine only asks
	// whether there is a value, so for it this is an ErrStateKeyNotFound.
	ErrStateNotSet = fmt.Errorf("the setting has no value: %w", ErrStateKeyNotFound)
	// ErrInvalidStateValue reports a state value that violates the provider's
	// syntax or safety rules.
	ErrInvalidStateValue = errors.New("invalid state value")
	// ErrSnapshotProviderMismatch reports Restore called with a snapshot
	// captured by a different StateProvider.
	ErrSnapshotProviderMismatch = errors.New("snapshot provider mismatch")
	// ErrCorruptSnapshot reports snapshot data that cannot be decoded
	// strictly into the provider's versioned format.
	ErrCorruptSnapshot = errors.New("snapshot data is corrupt")
	// ErrProviderNotRegistered reports a lookup for a StateProviderName that
	// is not registered.
	ErrProviderNotRegistered = errors.New("state provider not registered")
	// ErrProviderCommandFailed reports an OS state tool exiting non-zero.
	ErrProviderCommandFailed = errors.New("state provider command failed")
	// ErrInvalidProvider reports a nil provider or one with an empty or
	// duplicate Name.
	ErrInvalidProvider = errors.New("invalid state provider")
)

// Unsetter is a provider whose keys can be without a value. Read then returns
// ErrStateNotSet, and Unset takes a value away. Write with "" sets an empty value.
type Unsetter interface {
	Unset(ctx context.Context, key contract.StateKey) error
}

// Remover is an Unsetter that does not take away everything. Before an undo, CanGo
// says of a key why it stays as it is (stays), or what a person must do first
// (first). Both are whole sentences for that person, and empty when the key can
// go. going are all keys that the same undo takes away.
type Remover interface {
	Unsetter
	CanGo(ctx context.Context, key contract.StateKey, going []contract.StateKey) (stays, first string, err error)
}

// Keeper is a Remover for things that can hold the work of a person. A run that was cut
// off is put back also when such a new thing cannot go: it stays, and the run is closed.
// Otherwise it would keep every other change of an administrator part out for good.
type Keeper interface {
	Remover
	// Keeps says that key, which the interrupted run made, stays. It is empty when the key
	// can go, and also for every other obstacle: that one is an error of Unset, and the
	// run stays open. refused is the error of an Unset before, or nil. An error of Keeps
	// names what a person must do first.
	Keeps(ctx context.Context, key contract.StateKey, refused error) (Kept, error)
	// HalfMade reports a value that only a write of the kit leaves when it is cut off.
	HalfMade(value string) bool
}

// LeftBy says what left a key for a person.
type LeftBy string

const (
	// LeftByUndo is an undo of the part.
	LeftByUndo LeftBy = "undo"
	// LeftByRollback is the way back of an interrupted apply.
	LeftByRollback LeftBy = "rollback"
)

// Noun begins a sentence about what left a key.
func (b LeftBy) Noun() string {
	if b == LeftByRollback {
		return "An interrupted apply"
	}
	return "An undo"
}

// Releaser is a Remover that leaves some keys for a person and remembers them after the
// undo or the rollback, when the record of the part can be gone.
type Releaser interface {
	// Released runs in the undo, before its record goes, and in the rollback, with the keys
	// that stay. said are the sentences of an undo about everything that stays.
	Released(ctx context.Context, by LeftBy, keys []contract.StateKey, said []string) error
	// Remaining are whole sentences about what is still there of them, for the status.
	Remaining(ctx context.Context) ([]string, error)
	// LastUndo are the sentences said of the last undo, for an undo that goes on after its
	// record went.
	LastUndo(ctx context.Context) ([]string, error)
}

// Kept is something new that stays after its run is put back. Both texts are whole
// sentences for a person.
type Kept struct {
	// Stays says what stays and why, and that the kit does not remove it later.
	Stays string
	// Instead is what a person can do before, so that the kit removes it.
	Instead string
}

// KeptError reports that a run is put back except for the new things that stay.
type KeptError struct {
	// Kept are the texts Kept.Stays.
	Kept []string
}

func (err *KeptError) Error() string { return strings.Join(err.Kept, " ") }

// State keys for the hostname provider (contract.ProviderHostname).
const (
	// HostnameKeyStatic is the persistent system hostname: hostnamectl
	// --static on Linux, scutil HostName on macOS.
	HostnameKeyStatic contract.StateKey = "hostname.static"
	// HostnameKeyPretty is the human-readable computer name: hostnamectl
	// --pretty on Linux, scutil ComputerName on macOS.
	HostnameKeyPretty contract.StateKey = "hostname.pretty"
	// HostnameKeyTransient is the kernel transient hostname on Linux
	// (hostnamectl --transient).
	HostnameKeyTransient contract.StateKey = "hostname.transient"
	// HostnameKeyLocal is the Bonjour local hostname on macOS
	// (scutil LocalHostName).
	HostnameKeyLocal contract.StateKey = "hostname.localname"
)

// State keys for the Linux GNOME gsettings provider (contract.ProviderGSettings).
const (
	// GSettingsKeyNotificationsShowInLockScreen controls
	// org.gnome.desktop.notifications show-in-lock-screen.
	GSettingsKeyNotificationsShowInLockScreen contract.StateKey = "gsettings.gnome.notifications.show-in-lock-screen"
	// GSettingsKeyNotificationsSettingsDaemonEnable controls
	// org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/ enable.
	GSettingsKeyNotificationsSettingsDaemonEnable contract.StateKey = "gsettings.gnome.notifications.gnome-settings-daemon.enable"

	gsettingsBoolTrue  = "true"
	gsettingsBoolFalse = "false"
)

// State keys for the macOS power provider (contract.ProviderPower). Both are
// the settings that macOS uses while the Mac runs on wall power.
const (
	// PowerKeyACSleep is the number of minutes without use after which the
	// Mac sleeps; 0 is never.
	PowerKeyACSleep contract.StateKey = "power.ac.sleep"
	// PowerKeyACAutoRestart is 1 when the Mac starts again by itself after a
	// power failure.
	PowerKeyACAutoRestart contract.StateKey = "power.ac.autorestart"
)

// The values the kit sets on a Mac that must always be on.
const (
	PowerValueNeverSleep        = "0"
	PowerValueStartAfterFailure = "1"
)

const (
	maxHostnameLen       = 253
	maxHostnameLabelLen  = 63
	maxPrettyHostnameLen = 253
)

// ProviderRegistry holds a validated set of StateProviders keyed by Name.
type ProviderRegistry struct {
	mu        sync.RWMutex
	providers map[contract.StateProviderName]contract.StateProvider
}

// NewProviderRegistry builds a registry from providers, refusing nil entries,
// empty names and duplicates.
func NewProviderRegistry(providers ...contract.StateProvider) (*ProviderRegistry, error) {
	m := make(map[contract.StateProviderName]contract.StateProvider, len(providers))
	for _, p := range providers {
		if p == nil {
			return nil, fmt.Errorf("%w: nil provider", ErrInvalidProvider)
		}
		name := p.Name()
		if name == "" {
			return nil, fmt.Errorf("%w: empty provider name", ErrInvalidProvider)
		}
		if _, dup := m[name]; dup {
			return nil, fmt.Errorf("%w: duplicate provider %q", ErrInvalidProvider, name)
		}
		m[name] = p
	}
	return &ProviderRegistry{providers: m}, nil
}

// Get returns the registered provider for name.
func (r *ProviderRegistry) Get(name contract.StateProviderName) (contract.StateProvider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

// Require returns the registered provider for name or ErrProviderNotRegistered.
func (r *ProviderRegistry) Require(name contract.StateProviderName) (contract.StateProvider, error) {
	p, ok := r.Get(name)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrProviderNotRegistered, name)
	}
	return p, nil
}

// Names returns all registered provider names in sorted order.
func (r *ProviderRegistry) Names() []contract.StateProviderName {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]contract.StateProviderName, 0, len(r.providers))
	for k := range r.providers {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// Map returns a shallow copy of the registered providers map.
func (r *ProviderRegistry) Map() map[contract.StateProviderName]contract.StateProvider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[contract.StateProviderName]contract.StateProvider, len(r.providers))
	for k, v := range r.providers {
		out[k] = v
	}
	return out
}

// ValidateHostnameStatic checks that s is a valid RFC 1123 hostname (single
// label or dotted labels), non-empty, and cannot be parsed as a CLI flag.
func ValidateHostnameStatic(s string) error {
	if s == "" || len(s) > maxHostnameLen {
		return fmt.Errorf("%w: hostname %q must be 1..%d characters", ErrInvalidStateValue, s, maxHostnameLen)
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%w: hostname %q must not start with '-'", ErrInvalidStateValue, s)
	}
	for _, label := range strings.Split(s, ".") {
		if err := ValidateHostnameLabel(label); err != nil {
			return err
		}
	}
	return nil
}

// ValidateHostnameLabel checks that s is a single RFC 1123 DNS label
// (1..63 ASCII letters, digits or hyphens, not starting or ending with '-').
func ValidateHostnameLabel(s string) error {
	if s == "" || len(s) > maxHostnameLabelLen {
		return fmt.Errorf("%w: hostname label %q must be 1..%d characters", ErrInvalidStateValue, s, maxHostnameLabelLen)
	}
	if s[0] == '-' || s[len(s)-1] == '-' {
		return fmt.Errorf("%w: hostname label %q must not start or end with '-'", ErrInvalidStateValue, s)
	}
	for i := range len(s) {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit && c != '-' {
			return fmt.Errorf("%w: hostname label %q contains invalid byte 0x%02x", ErrInvalidStateValue, s, c)
		}
	}
	return nil
}

// ValidateHostnamePretty checks that s is a safe human-readable computer name.
// An empty string is allowed so the pretty name can be cleared; control
// characters and leading '-' are refused.
func ValidateHostnamePretty(s string) error {
	if len(s) > maxPrettyHostnameLen {
		return fmt.Errorf("%w: pretty hostname exceeds %d bytes", ErrInvalidStateValue, maxPrettyHostnameLen)
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%w: pretty hostname %q must not start with '-'", ErrInvalidStateValue, s)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: pretty hostname contains control character U+%04X", ErrInvalidStateValue, r)
		}
	}
	return nil
}

// ValidateGSettingsBool checks that s is an exact GSettings boolean literal
// ("true" or "false").
func ValidateGSettingsBool(s string) error {
	if s != gsettingsBoolTrue && s != gsettingsBoolFalse {
		return fmt.Errorf("%w: gsettings boolean %q must be %q or %q",
			ErrInvalidStateValue, s, gsettingsBoolTrue, gsettingsBoolFalse)
	}
	return nil
}
