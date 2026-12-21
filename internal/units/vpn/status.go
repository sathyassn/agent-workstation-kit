package vpn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"syscall"
	"time"
)

// StatusSchema names the one schema of the published status file.
const StatusSchema = "wskit.vpn-status/1"

// Bounds the reader enforces.
const (
	maxStatusBytes = 64 << 10
	// DefaultStatusMaxAge is how old a status may be before it reads as
	// unknown.
	DefaultStatusMaxAge = 15 * time.Minute
)

// LinkState is the published tunnel state.
type LinkState string

// Link states.
const (
	StateUp       LinkState = "up"
	StateDegraded LinkState = "degraded"
	StateDown     LinkState = "down"
	StateUnknown  LinkState = "unknown"
)

// AllLinkStates returns every LinkState in a stable order.
func AllLinkStates() []LinkState { return []LinkState{StateUp, StateDegraded, StateDown, StateUnknown} }

// Valid reports whether s is a known LinkState.
func (s LinkState) Valid() bool { return slices.Contains(AllLinkStates(), s) }

// DestinationStatus is one destination's route presence, by name only.
type DestinationStatus struct {
	Name    string `json:"name"`
	Kind    Kind   `json:"kind"`
	Routes  int    `json:"routes"`
	Present int    `json:"present"`
}

// PublishedStatus is the sanitised status every local user may read:
// state, time, counts and names. It never holds an address.
type PublishedStatus struct {
	Schema        string              `json:"schema"`
	State         LinkState           `json:"state"`
	Updated       time.Time           `json:"updated"`
	Provider      Provider            `json:"provider"`
	RoutesWanted  int                 `json:"routes_wanted"`
	RoutesPresent int                 `json:"routes_present"`
	Destinations  []DestinationStatus `json:"destinations"`
}

// UnknownStatus is what a reader reports for a missing, stale, unsafe or
// malformed file.
func UnknownStatus() PublishedStatus {
	return PublishedStatus{Schema: StatusSchema, State: StateUnknown, Destinations: []DestinationStatus{}}
}

// Validate enforces the schema. Writer and reader both call it.
func (s PublishedStatus) Validate() error {
	if s.Schema != StatusSchema {
		return fmt.Errorf("%w: schema must be %s", ErrStatusSchema, StatusSchema)
	}
	if !s.State.Valid() {
		return fmt.Errorf("%w: unknown state", ErrStatusSchema)
	}
	if s.State == StateUnknown {
		// Unknown carries no claim: no counts, no destinations, and at most
		// a known provider.
		if s.Provider != "" && !s.Provider.Valid() {
			return fmt.Errorf("%w: unknown provider", ErrStatusSchema)
		}
		if s.RoutesWanted != 0 || s.RoutesPresent != 0 || s.Destinations == nil || len(s.Destinations) != 0 {
			return fmt.Errorf("%w: an unknown status carries no counts or destinations", ErrStatusSchema)
		}
		return nil
	}
	if s.Updated.IsZero() {
		return fmt.Errorf("%w: updated time missing", ErrStatusSchema)
	}
	if !s.Provider.Valid() {
		return fmt.Errorf("%w: unknown provider", ErrStatusSchema)
	}
	if err := checkCounts(s.RoutesWanted, s.RoutesPresent); err != nil {
		return err
	}
	if s.Destinations == nil || len(s.Destinations) > MaxDestinations {
		return fmt.Errorf("%w: destinations missing or too many", ErrStatusSchema)
	}
	wanted, present := 0, 0
	for i, d := range s.Destinations {
		if ValidateName(d.Name) != nil || !d.Kind.Valid() {
			return fmt.Errorf("%w: destination %d has a bad name or kind", ErrStatusSchema, i)
		}
		if i > 0 && s.Destinations[i-1].Name >= d.Name {
			return fmt.Errorf("%w: destinations not sorted and unique", ErrStatusSchema)
		}
		if err := checkCounts(d.Routes, d.Present); err != nil {
			return err
		}
		wanted += d.Routes
		present += d.Present
	}
	if wanted < s.RoutesWanted || present < s.RoutesPresent {
		return fmt.Errorf("%w: totals exceed the destinations' counts", ErrStatusSchema)
	}
	return nil
}

func checkCounts(wanted, present int) error {
	if wanted < 0 || present < 0 || wanted > MaxRoutesLimit || present > wanted {
		return fmt.Errorf("%w: route counts out of range", ErrStatusSchema)
	}
	return nil
}

// EncodeStatus validates s and returns the file bytes.
func EncodeStatus(s PublishedStatus) ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	s.Updated = s.Updated.UTC()
	b, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("%w: encode: %w", ErrStatusSchema, err)
	}
	return append(b, '\n'), nil
}

// DecodeStatus parses and validates status bytes strictly: unknown fields,
// non-integer or out-of-range numbers, trailing data and oversize input are
// refused.
func DecodeStatus(b []byte) (PublishedStatus, error) {
	if len(b) > maxStatusBytes {
		return PublishedStatus{}, fmt.Errorf("%w: file too large", ErrStatusSchema)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var s PublishedStatus
	if err := dec.Decode(&s); err != nil {
		return PublishedStatus{}, fmt.Errorf("%w: malformed", ErrStatusSchema)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return PublishedStatus{}, fmt.Errorf("%w: trailing data", ErrStatusSchema)
	}
	if err := s.Validate(); err != nil {
		return PublishedStatus{}, err
	}
	return s, nil
}

// ReadOptions controls ReadStatusFile.
type ReadOptions struct {
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// MaxAge is how old a status may be; zero is DefaultStatusMaxAge.
	MaxAge time.Duration
	// OwnerUID is the only owner a reader trusts: 0 in production.
	OwnerUID uint32
}

// ReadStatusFile reads the published status without privilege. A missing or
// stale file reads as unknown with no error. A symlink, a non-regular file,
// a file owned by anyone but OwnerUID or writable by group or others, and a
// file that breaks the schema read as unknown with an error, so a caller
// can report it and still exit cleanly.
func ReadStatusFile(path string, opts ReadOptions) (PublishedStatus, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // reading the caller-named status path is the purpose; O_NOFOLLOW and the owner check guard it
	if errors.Is(err, fs.ErrNotExist) {
		return UnknownStatus(), nil
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return UnknownStatus(), fmt.Errorf("%w: symlink", ErrStatusUnsafe)
		}
		return UnknownStatus(), fmt.Errorf("%w: open: %w", ErrStatusUnsafe, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return UnknownStatus(), fmt.Errorf("%w: stat: %w", ErrStatusUnsafe, err)
	}
	if !fi.Mode().IsRegular() {
		return UnknownStatus(), fmt.Errorf("%w: not a regular file", ErrStatusUnsafe)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return UnknownStatus(), fmt.Errorf("%w: writable by group or others", ErrStatusUnsafe)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != opts.OwnerUID {
		return UnknownStatus(), fmt.Errorf("%w: wrong owner", ErrStatusUnsafe)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxStatusBytes+1))
	if err != nil {
		return UnknownStatus(), fmt.Errorf("%w: read: %w", ErrStatusUnsafe, err)
	}
	s, err := DecodeStatus(b)
	if err != nil {
		return UnknownStatus(), err
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	maxAge := opts.MaxAge
	if maxAge <= 0 {
		maxAge = DefaultStatusMaxAge
	}
	if s.State != StateUnknown && now().Sub(s.Updated) > maxAge {
		return UnknownStatus(), nil
	}
	return s, nil
}
