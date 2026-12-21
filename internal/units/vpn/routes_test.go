package vpn

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const testSalt = "00112233445566778899aabbccddeeff"

func TestRouteStateRoundTrip(t *testing.T) {
	s := RouteState{Salt: testSalt, Prefixes: []netip.Prefix{host(pub6(1)), host(pub4(2)), host(pub4(1)), host(pub4(1))}}
	v := s.Encode()
	got, err := DecodeRouteState(v)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.Salt != testSalt || len(got.Prefixes) != 3 || got.Encode() != v {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if (RouteState{Salt: testSalt}).Encode() != "" {
		t.Fatalf("empty state must encode as empty")
	}
	if empty, err := DecodeRouteState(""); err != nil || len(empty.Prefixes) != 0 {
		t.Fatalf("empty decode: %v", err)
	}
}

func TestRouteStateDecodeRefusals(t *testing.T) {
	good := RouteState{Salt: testSalt, Prefixes: []netip.Prefix{host(pub4(1)), host(pub4(2))}}.Encode()
	lines := strings.Split(good, "\n")
	bad := map[string]string{
		"no header":    strings.Join(lines[1:], "\n"),
		"bad salt":     routeStateMagic + " XYZ\n" + lines[1],
		"upper salt":   routeStateMagic + " " + strings.ToUpper(testSalt) + "\n" + lines[1],
		"header only":  lines[0],
		"not host":     lines[0] + "\n" + netip.PrefixFrom(pub4(0), 24).String(),
		"out of order": lines[0] + "\n" + lines[2] + "\n" + lines[1],
		"duplicate":    lines[0] + "\n" + lines[1] + "\n" + lines[1],
		"garbage":      lines[0] + "\nnot-a-prefix",
	}
	for name, v := range bad {
		_, err := DecodeRouteState(v)
		if !errors.Is(err, ErrRouteState) {
			t.Fatalf("%s: got %v", name, err)
		}
		if strings.Contains(err.Error(), pub4(1).String()) {
			t.Fatalf("%s: error quotes an address", name)
		}
	}
}

// TestRouteProviderContract checks the properties of
// contracttest.TestStateProvider with a valid route value: that suite
// writes a free-form string, which this typed provider refuses by design.
func TestRouteProviderContract(t *testing.T) {
	ctx := context.Background()
	table := newFakeTable(&opLog{})
	table.routes[host(pub4(7))] = true
	p := &RouteProvider{Table: table, Salt: func(context.Context) (string, error) { return testSalt, nil }}
	if p.Name() != ProviderRoutes {
		t.Fatalf("Name = %q", p.Name())
	}
	before, err := p.Read(ctx, StateKeyRoutes)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	snap, err := p.Snapshot(ctx)
	if err != nil || snap.Provider != ProviderRoutes {
		t.Fatalf("Snapshot: %+v %v", snap, err)
	}
	want := contract.State{Value: RouteState{Salt: testSalt, Prefixes: []netip.Prefix{host(pub4(5)), host(pub6(5))}}.Encode()}
	if err := p.Write(ctx, StateKeyRoutes, want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, err := p.Read(ctx, StateKeyRoutes); err != nil || got != want {
		t.Fatalf("read back = %+v %v, want %+v", got, err, want)
	}
	if err := p.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got, err := p.Read(ctx, StateKeyRoutes); err != nil || got != before {
		t.Fatalf("after Restore = %+v %v, want %+v", got, err, before)
	}
	if err := p.Restore(ctx, contract.Snapshot{Provider: "other-provider", Data: snap.Data}); err == nil {
		t.Fatalf("Restore accepted a snapshot from another provider")
	}
	if err := p.Write(ctx, StateKeyRoutes, contract.State{Value: "contracttest-written-value"}); !errors.Is(err, ErrRouteState) {
		t.Fatalf("free-form value accepted: %v", err)
	}
}

func TestRouteProviderWriteDiffsAndIsIdempotent(t *testing.T) {
	ops := &opLog{}
	table := newFakeTable(ops)
	table.routes[host(pub4(1))] = true
	table.routes[host(pub4(9))] = true
	p := &RouteProvider{Table: table}
	ctx := context.Background()
	want := RouteState{Salt: testSalt, Prefixes: []netip.Prefix{host(pub4(1)), host(pub4(2))}}.Encode()
	if err := p.Write(ctx, StateKeyRoutes, contract.State{Value: want}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := strings.Join(ops.list(), ","); got != "del,add" {
		t.Fatalf("ops = %s, want del,add", got)
	}
	if err := p.Write(ctx, StateKeyRoutes, contract.State{Value: want}); err != nil {
		t.Fatalf("second Write: %v", err)
	}
	if len(ops.list()) != 2 {
		t.Fatalf("repeated Write changed routes: %v", ops.list())
	}
	if err := p.Write(ctx, "other.key", contract.State{}); !errors.Is(err, ErrRouteState) {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := p.Read(ctx, "other.key"); !errors.Is(err, ErrRouteState) {
		t.Fatalf("unknown key read: %v", err)
	}
	if err := p.Restore(ctx, contract.Snapshot{Provider: "hostname"}); !errors.Is(err, ErrRouteState) {
		t.Fatalf("foreign snapshot: %v", err)
	}
	if err := p.Restore(ctx, contract.Snapshot{Provider: ProviderRoutes, Data: []byte(`{"version":2}`)}); !errors.Is(err, ErrRouteState) {
		t.Fatalf("bad snapshot version: %v", err)
	}
}

func TestRouteProviderTableErrors(t *testing.T) {
	table := newFakeTable(&opLog{})
	table.managedEr = errInjected
	p := &RouteProvider{Table: table}
	if _, err := p.Read(context.Background(), StateKeyRoutes); !errors.Is(err, errInjected) {
		t.Fatalf("Read: %v", err)
	}
	if _, err := p.Snapshot(context.Background()); !errors.Is(err, errInjected) {
		t.Fatalf("Snapshot: %v", err)
	}
}

func TestRouteProviderRestorePreservesSaltWhenResolvedAbsent(t *testing.T) {
	ctx := context.Background()
	table := newFakeTable(&opLog{})
	table.routes[host(pub4(7))] = true
	salt := testSalt
	p := &RouteProvider{Table: table, Salt: func(context.Context) (string, error) { return salt, nil }}
	snap, err := p.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	// Simulate a revert that removed routes and the resolved file before crashing.
	if err := p.Write(ctx, StateKeyRoutes, contract.State{Value: ""}); err != nil {
		t.Fatalf("clear Write: %v", err)
	}
	salt = ""
	if err := p.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	after, err := p.Snapshot(ctx)
	if err != nil {
		t.Fatalf("post-Restore Snapshot: %v", err)
	}
	if string(after.Data) != string(snap.Data) {
		t.Fatalf("post-Restore snapshot mismatch:\ngot:  %s\nwant: %s", after.Data, snap.Data)
	}
	// A subsequent Write clears the restored salt fallback.
	if err := p.Write(ctx, StateKeyRoutes, contract.State{Value: RouteState{Prefixes: []netip.Prefix{host(pub4(8))}}.Encode()}); err != nil {
		t.Fatalf("Write after Restore: %v", err)
	}
	got, err := p.Read(ctx, StateKeyRoutes)
	if err != nil {
		t.Fatalf("Read after Write: %v", err)
	}
	if !strings.Contains(got.Value, unsaltedMarker) {
		t.Fatalf("Read after Write kept restored salt: %q", got.Value)
	}
}

func TestRouteProviderRestoreOverridesFileSalt(t *testing.T) {
	const otherSalt = "ffeeddccbbaa99887766554433221100"
	cases := []struct {
		name         string
		initialSalt  string
		onDiskSalt   string
		wantSnapSalt string
	}{
		{
			name:         "unsalted snapshot with new file salt",
			initialSalt:  "",
			onDiskSalt:   otherSalt,
			wantSnapSalt: unsaltedMarker,
		},
		{
			name:         "salted snapshot with different file salt",
			initialSalt:  testSalt,
			onDiskSalt:   otherSalt,
			wantSnapSalt: testSalt,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			table := newFakeTable(&opLog{})
			table.routes[host(pub4(7))] = true
			salt := tc.initialSalt
			p := &RouteProvider{Table: table, Salt: func(context.Context) (string, error) { return salt, nil }}

			snap, err := p.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if !strings.Contains(string(snap.Data), tc.wantSnapSalt) {
				t.Fatalf("initial snapshot = %s, want salt %q", snap.Data, tc.wantSnapSalt)
			}

			// Simulate an apply that changed routes and wrote a resolved record
			// with onDiskSalt, then failed before the engine restores files.
			wantAfterApply := RouteState{Salt: tc.onDiskSalt, Prefixes: []netip.Prefix{host(pub4(8))}}.Encode()
			if err := p.Write(ctx, StateKeyRoutes, contract.State{Value: wantAfterApply}); err != nil {
				t.Fatalf("Write: %v", err)
			}
			salt = tc.onDiskSalt

			// Rollback restores state before files, so onDiskSalt is still on disk.
			if err := p.Restore(ctx, snap); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			after, err := p.Snapshot(ctx)
			if err != nil {
				t.Fatalf("post-Restore Snapshot: %v", err)
			}
			if string(after.Data) != string(snap.Data) {
				t.Fatalf("post-Restore snapshot mismatch:\ngot:  %s\nwant: %s", after.Data, snap.Data)
			}

			// A subsequent Write clears the restored salt override so Read uses the file salt again.
			if err := p.Write(ctx, StateKeyRoutes, contract.State{Value: wantAfterApply}); err != nil {
				t.Fatalf("Write after Restore: %v", err)
			}
			got, err := p.Read(ctx, StateKeyRoutes)
			if err != nil {
				t.Fatalf("Read after Write: %v", err)
			}
			if got.Value != wantAfterApply {
				t.Fatalf("Read after Write = %q, want %q", got.Value, wantAfterApply)
			}
		})
	}
}
