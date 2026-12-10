package firewall

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// State keys managed by the firewall unit.
const (
	StateKeyUFWMDNS         contract.StateKey = "ufw:mdns"
	StateKeyAppFirewallMDNS contract.StateKey = "app-firewall:mdns"
	StateKeyAvahiService    contract.StateKey = "service:avahi-daemon"

	osLinux = "linux"
	osMacOS = "macos"
)

// FileState is the read-only metadata and content of one host file.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// ServiceStatus is the observed systemd service state on Linux.
type ServiceStatus struct {
	Enabled bool `json:"enabled"`
	Running bool `json:"running"`
}

// EncodeServiceStatus encodes s as canonical JSON for drift/backup checks.
func EncodeServiceStatus(s ServiceStatus) ([]byte, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encode service status: %w", err)
	}
	return b, nil
}

// DecodeServiceStatus decodes canonical JSON service status bytes.
func DecodeServiceStatus(b []byte) (ServiceStatus, error) {
	var out ServiceStatus
	if err := json.Unmarshal(b, &out); err != nil {
		return ServiceStatus{}, fmt.Errorf("decode service status: %w", err)
	}
	return out, nil
}

// UDPListener is one observed live UDP 5353 listener on the host (e.g. from
// ss -ulnp on Linux or lsof -iUDP:5353 on macOS).
type UDPListener struct {
	Process   string
	Interface string
	Address   string
}

// UFWState is the canonical JSON state stored under StateKeyUFWMDNS for
// Linux UFW 5353/udp rules.
type UFWState struct {
	// AllowedInterfaces lists the interfaces on which kit UFW rules allow
	// 5353/udp. Always empty when mdns=off and never contains mesh interfaces.
	AllowedInterfaces []string `json:"allowed_interfaces"`
	// DeniedMeshInterfaces lists mesh-VPN interfaces explicitly denied 5353/udp.
	DeniedMeshInterfaces []string `json:"denied_mesh_interfaces"`
	// UnscopedMDNSOpen is true when an unmanaged/unscoped 5353/udp allow rule
	// exists in UFW outside the kit's per-interface rules.
	UnscopedMDNSOpen bool `json:"unscoped_mdns_open,omitempty"`
}

// EncodeUFWState encodes s as canonical JSON for contract.State.Value.
func EncodeUFWState(s UFWState) (contract.State, error) {
	norm := UFWState{
		AllowedInterfaces:    sortedUniqueStrings(s.AllowedInterfaces),
		DeniedMeshInterfaces: sortedUniqueStrings(s.DeniedMeshInterfaces),
		UnscopedMDNSOpen:     s.UnscopedMDNSOpen,
	}
	if norm.AllowedInterfaces == nil {
		norm.AllowedInterfaces = []string{}
	}
	if norm.DeniedMeshInterfaces == nil {
		norm.DeniedMeshInterfaces = []string{}
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return contract.State{}, fmt.Errorf("encode UFW state: %w", err)
	}
	return contract.State{Value: string(b)}, nil
}

// DecodeUFWState decodes contract.State.Value into UFWState.
func DecodeUFWState(st contract.State) (UFWState, error) {
	if st.Value == "" {
		return UFWState{AllowedInterfaces: []string{}, DeniedMeshInterfaces: []string{}}, nil
	}
	var out UFWState
	if err := json.Unmarshal([]byte(st.Value), &out); err != nil {
		return UFWState{}, fmt.Errorf("decode UFW state: %w", err)
	}
	out.AllowedInterfaces = sortedUniqueStrings(out.AllowedInterfaces)
	out.DeniedMeshInterfaces = sortedUniqueStrings(out.DeniedMeshInterfaces)
	return out, nil
}

// AppFirewallState is the canonical JSON state stored under
// StateKeyAppFirewallMDNS for macOS Application Firewall (socketfilterfw).
// pf is never touched.
type AppFirewallState struct {
	StealthMode          bool `json:"stealth_mode"`
	AllowBonjourIncoming bool `json:"allow_bonjour_incoming"`
}

// EncodeAppFirewallState encodes s as canonical JSON for contract.State.Value.
func EncodeAppFirewallState(s AppFirewallState) (contract.State, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return contract.State{}, fmt.Errorf("encode AppFirewall state: %w", err)
	}
	return contract.State{Value: string(b)}, nil
}

// DecodeAppFirewallState decodes contract.State.Value into AppFirewallState.
func DecodeAppFirewallState(st contract.State) (AppFirewallState, error) {
	if st.Value == "" {
		return AppFirewallState{}, nil
	}
	var out AppFirewallState
	if err := json.Unmarshal([]byte(st.Value), &out); err != nil {
		return AppFirewallState{}, fmt.Errorf("decode AppFirewall state: %w", err)
	}
	return out, nil
}

// DeadManGate reports whether the EPC-015 dead-man timer is currently armed
// before a firewall apply or revert mutates the host.
type DeadManGate interface {
	IsArmed(ctx context.Context) (bool, error)
}

// Host is the read-only host view the firewall unit needs.
type Host interface {
	OS() string
	// LANInterfaces returns the live non-mesh, non-loopback LAN interfaces
	// currently present on the host.
	LANInterfaces(ctx context.Context) ([]string, error)
	// MeshInterfaces returns the mesh-VPN interfaces (e.g. tailscale0) present
	// on the host. mDNS is always kept off every mesh interface on Linux.
	MeshInterfaces(ctx context.Context) ([]string, error)
	// UDP5353Listeners returns live processes listening on UDP port 5353.
	UDP5353Listeners(ctx context.Context) ([]UDPListener, error)
	// ReadFile reads path without following symlinks.
	ReadFile(ctx context.Context, path string) (FileState, error)
	// DirExists reports whether dir exists as a real directory.
	DirExists(ctx context.Context, dir string) (bool, error)
	// ServiceState reads the live systemd unit state (Linux).
	ServiceState(ctx context.Context, name string) (ServiceStatus, error)
	// UFWProvider returns the Linux UFW StateProvider (nil on macOS).
	UFWProvider() contract.StateProvider
	// AppFirewallProvider returns the macOS Application Firewall StateProvider (nil on Linux).
	AppFirewallProvider() contract.StateProvider
	// RemoteAccessEnabled reports whether remote access is enabled on this
	// machine. When true, DeadMan() must be non-nil and armed before Apply or
	// Revert (EPC-015 AC-5/AC-8).
	RemoteAccessEnabled(ctx context.Context) (bool, error)
	// DeadMan returns the EPC-015 DeadManGate; nil is permitted only when
	// RemoteAccessEnabled returns false.
	DeadMan() DeadManGate
}

func equalStringSlices(a, b []string) bool {
	return slices.Equal(sortedUniqueStrings(a), sortedUniqueStrings(b))
}
