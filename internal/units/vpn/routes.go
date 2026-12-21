package vpn

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The vpn-routes state provider and its one key. The key starts with the
// provider name and a dot, which is how the engine matches a declared key to
// its provider for the pre-apply snapshot.
const (
	ProviderRoutes contract.StateProviderName = "vpn-routes"
	StateKeyRoutes contract.StateKey          = contract.StateKey(string(ProviderRoutes) + ".host-routes")
)

const (
	routeStateMagic = "wskit-vpn-routes/1"
	// unsaltedMarker stands in for the salt when live routes exist with no
	// resolved record, such as routes left by an interrupted run. Reading
	// and restoring that state must still work.
	unsaltedMarker   = "unsalted"
	routeSnapshotVer = 1
	saltBytes        = 16
)

// RouteState is the canonical value of StateKeyRoutes: the unit's host
// routes on the tunnel interface. The salt makes the digests in receipts
// and events unguessable, so a digest never reveals an address.
type RouteState struct {
	Salt     string
	Prefixes []netip.Prefix
}

// Encode returns the canonical value. No routes encode as "", whatever the
// salt, so an empty table always reads the same.
func (s RouteState) Encode() string {
	ps := sortPrefixes(s.Prefixes)
	if len(ps) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(routeStateMagic)
	b.WriteByte(' ')
	if validSalt(s.Salt) {
		b.WriteString(s.Salt)
	} else {
		b.WriteString(unsaltedMarker)
	}
	for _, p := range ps {
		b.WriteByte('\n')
		b.WriteString(p.String())
	}
	return b.String()
}

// DecodeRouteState parses a canonical value. It refuses anything Encode
// would not produce: no header, a bad salt, a non-host prefix, disorder or a
// duplicate. The error never quotes the value.
func DecodeRouteState(v string) (RouteState, error) {
	if v == "" {
		return RouteState{Prefixes: []netip.Prefix{}}, nil
	}
	lines := strings.Split(v, "\n")
	salt, ok := strings.CutPrefix(lines[0], routeStateMagic+" ")
	if salt == unsaltedMarker {
		salt = ""
	} else if !validSalt(salt) {
		ok = false
	}
	if !ok || len(lines) < 2 {
		return RouteState{}, fmt.Errorf("%w: bad header", ErrRouteState)
	}
	out := RouteState{Salt: salt, Prefixes: make([]netip.Prefix, 0, len(lines)-1)}
	for i, line := range lines[1:] {
		p, err := netip.ParsePrefix(line)
		if err != nil || !p.IsSingleIP() || p.Addr().Zone() != "" || p.Addr().Is4In6() {
			return RouteState{}, fmt.Errorf("%w: line %d is not a host prefix", ErrRouteState, i+2)
		}
		out.Prefixes = append(out.Prefixes, p)
	}
	if out.Encode() != v {
		return RouteState{}, fmt.Errorf("%w: not canonical", ErrRouteState)
	}
	return out, nil
}

func validSalt(s string) bool {
	if len(s) != 2*saltBytes {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func newSalt(r io.Reader) (string, error) {
	b := make([]byte, saltBytes)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", fmt.Errorf("vpn route salt: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// RouteTable is the OS route table as the provider needs it. Only host
// routes on the tunnel interface that the kit tagged count as managed.
type RouteTable interface {
	// Managed lists the kit's host routes on the tunnel interface.
	Managed(ctx context.Context) ([]netip.Prefix, error)
	// Add installs one host route on the tunnel interface.
	Add(ctx context.Context, p netip.Prefix) error
	// Delete removes one of the kit's host routes.
	Delete(ctx context.Context, p netip.Prefix) error
	// Protected lists every other route and the default gateways.
	Protected(ctx context.Context) (Protected, error)
}

// SaltReader returns the salt of the current resolved file, or "" when
// there is none. The provider reads it so Read is stable across runs.
type SaltReader func(ctx context.Context) (string, error)

// RouteProvider is the vpn-routes contract.StateProvider. Write changes
// only the difference between the live table and the wanted set, so a
// repeated Write and a Restore are idempotent.
type RouteProvider struct {
	Table RouteTable
	Salt  SaltReader

	// hasRestored and restoredSalt record the salt from the last successful
	// Restore (including "" for an unsalted snapshot) so the engine's
	// immediate post-restore Snapshot check matches before files are
	// restored, whether the resolved file is absent or carries another salt.
	// The next successful Write clears it.
	mu           sync.Mutex
	hasRestored  bool
	restoredSalt string
}

var _ contract.StateProvider = (*RouteProvider)(nil)

// Name returns ProviderRoutes.
func (p *RouteProvider) Name() contract.StateProviderName { return ProviderRoutes }

func checkKey(key contract.StateKey) error {
	if key != StateKeyRoutes {
		return fmt.Errorf("%w: unknown key %q", ErrRouteState, key)
	}
	return nil
}

// Read returns the canonical value of the live managed routes.
func (p *RouteProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if err := checkKey(key); err != nil {
		return contract.State{}, err
	}
	live, err := p.Table.Managed(ctx)
	if err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	p.mu.Lock()
	salt, useRestored := p.restoredSalt, p.hasRestored
	p.mu.Unlock()
	if !useRestored && p.Salt != nil {
		if salt, err = p.Salt(ctx); err != nil {
			return contract.State{}, fmt.Errorf("read %s salt: %w", key, err)
		}
	}
	return contract.State{Value: RouteState{Salt: salt, Prefixes: live}.Encode()}, nil
}

// Write makes the managed routes equal the wanted set: stale routes are
// deleted first, then missing ones added.
func (p *RouteProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if _, err := p.writeState(ctx, key, want); err != nil {
		return err
	}
	p.mu.Lock()
	p.hasRestored = false
	p.restoredSalt = ""
	p.mu.Unlock()
	return nil
}

func (p *RouteProvider) writeState(ctx context.Context, key contract.StateKey, want contract.State) (RouteState, error) {
	if err := checkKey(key); err != nil {
		return RouteState{}, err
	}
	ws, err := DecodeRouteState(want.Value)
	if err != nil {
		return RouteState{}, err
	}
	live, err := p.Table.Managed(ctx)
	if err != nil {
		return RouteState{}, fmt.Errorf("write %s: %w", key, err)
	}
	add, del := diffPrefixes(live, ws.Prefixes)
	for _, d := range del {
		if err := p.Table.Delete(ctx, d); err != nil {
			return RouteState{}, fmt.Errorf("write %s: %w", key, err)
		}
	}
	for _, a := range add {
		if err := p.Table.Add(ctx, a); err != nil {
			return RouteState{}, fmt.Errorf("write %s: %w", key, err)
		}
	}
	return ws, nil
}

type routeSnapshot struct {
	Version int    `json:"version"`
	Value   string `json:"value"`
}

// Snapshot captures the live value.
func (p *RouteProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	st, err := p.Read(ctx, StateKeyRoutes)
	if err != nil {
		return contract.Snapshot{}, err
	}
	data, err := json.Marshal(routeSnapshot{Version: routeSnapshotVer, Value: st.Value})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("%w: encode snapshot: %w", ErrRouteState, err)
	}
	return contract.Snapshot{Provider: ProviderRoutes, Data: data}, nil
}

// Restore writes the snapshot's value back.
func (p *RouteProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != ProviderRoutes {
		return fmt.Errorf("%w: snapshot from provider %q", ErrRouteState, s.Provider)
	}
	dec := json.NewDecoder(bytes.NewReader(s.Data))
	dec.DisallowUnknownFields()
	var snap routeSnapshot
	if err := dec.Decode(&snap); err != nil || snap.Version != routeSnapshotVer {
		return fmt.Errorf("%w: corrupt snapshot", ErrRouteState)
	}
	ws, err := p.writeState(ctx, StateKeyRoutes, contract.State{Value: snap.Value})
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.hasRestored = true
	p.restoredSalt = ws.Salt
	p.mu.Unlock()
	return nil
}

// diffPrefixes returns what to add to have and what to delete from it to
// reach want, both sorted.
func diffPrefixes(have, want []netip.Prefix) (add, del []netip.Prefix) {
	h := make(map[netip.Prefix]bool, len(have))
	for _, p := range have {
		h[p] = true
	}
	w := make(map[netip.Prefix]bool, len(want))
	for _, p := range want {
		w[p] = true
		if !h[p] {
			add = append(add, p)
		}
	}
	for _, p := range have {
		if !w[p] {
			del = append(del, p)
		}
	}
	return sortPrefixes(add), sortPrefixes(del)
}
