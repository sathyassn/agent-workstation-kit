package vpn

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors. Messages that wrap them name destinations, config keys
// and counts only, never an address.
var (
	// ErrConfig reports a missing, malformed or unknown VPN config value.
	ErrConfig = errors.New("vpn config invalid")
	// ErrAddressInConfig reports a config value that is an address or
	// prefix: tracked config carries names only.
	ErrAddressInConfig = errors.New("vpn config holds an address; tracked config carries names only")
	// ErrRefusedAddress reports a resolved address the safety rules refuse.
	ErrRefusedAddress = errors.New("vpn destination address refused")
	// ErrResolve reports a destination that could not be resolved.
	ErrResolve = errors.New("vpn destination did not resolve")
	// ErrSourceUnavailable reports a destination kind with no source wired.
	ErrSourceUnavailable = errors.New("vpn destination source unavailable")
	// ErrRouteCap reports more routes than the configured cap.
	ErrRouteCap = errors.New("vpn route count exceeds the cap")
	// ErrConfirmationRequired reports a large route change nobody confirmed.
	ErrConfirmationRequired = errors.New("vpn large route change needs confirmation")
	// ErrDeadManUnavailable reports a route change with no dead-man timer
	// wired: the safeguard ships before what it protects.
	ErrDeadManUnavailable = errors.New("vpn route change refused: dead-man timer unavailable")
	// ErrDeadManArm reports a failed arm or re-arm; no route changed after a
	// failed arm.
	ErrDeadManArm = errors.New("vpn dead-man timer arm failed")
	// ErrRoutesUnavailable reports a route change with no route provider.
	ErrRoutesUnavailable = errors.New("vpn route provider unavailable")
	// ErrPlanUnknown reports an Apply or Verify for a plan this unit did not
	// produce, so the approved preview and the run cannot differ.
	ErrPlanUnknown = errors.New("vpn plan unknown to this unit")
	// ErrReceiptMismatch reports a receipt for another unit, or one that did
	// not write the unit's current resolved record and was not the one a
	// finished revert undid.
	ErrReceiptMismatch = errors.New("vpn receipt does not match the unit's state")
	// ErrRevertHistory reports a revert past the oldest record the unit
	// keeps: the earlier state is no longer known, so nothing is changed.
	ErrRevertHistory = errors.New("vpn revert target is older than the kept history")
	// ErrForeignRoutes reports host routes on the tunnel interface that the
	// unit cannot tell from its own (macOS has no route tag), found where
	// the unit has no record of routing anything.
	ErrForeignRoutes = errors.New("vpn tunnel interface already has host routes the unit did not record")
	// ErrUnsupportedPlatform reports an OS the unit does not support.
	ErrUnsupportedPlatform = errors.New("vpn unsupported platform")
	// ErrRouteTable reports a failed route-table read or change.
	ErrRouteTable = errors.New("vpn route table command failed")
	// ErrRouteState reports a malformed vpn-routes state value or snapshot.
	ErrRouteState = errors.New("vpn route state invalid")
	// ErrStatusSchema reports a published status that breaks the schema.
	ErrStatusSchema = errors.New("vpn status breaks the schema")
	// ErrStatusUnsafe reports a status file a reader must not trust: a
	// symlink, not a regular file, the wrong owner or writable by others.
	ErrStatusUnsafe = errors.New("vpn status file unsafe")
	// ErrResolvedFile reports a malformed root-only resolved file.
	ErrResolvedFile = errors.New("vpn resolved file invalid")
	// ErrClusterList reports a cloud cluster list that could not be read: the
	// CLI did not run or failed, or its output is malformed.
	ErrClusterList = errors.New("vpn cloud cluster list unreadable")
)

// Reason says why a resolved address was refused. It is a constant, so it
// is safe to show.
type Reason string

// Refusal reasons.
const (
	ReasonUnspecified    Reason = "unspecified"
	ReasonLoopback       Reason = "loopback"
	ReasonPrivate        Reason = "private"
	ReasonLinkLocal      Reason = "link-local"
	ReasonSharedAddress  Reason = "shared-address-space"
	ReasonMulticast      Reason = "multicast"
	ReasonReserved       Reason = "reserved"
	ReasonDocumentation  Reason = "documentation"
	ReasonNotGlobal      Reason = "not-global-unicast"
	ReasonZoned          Reason = "zoned"
	ReasonLocalRoute     Reason = "overlaps-local-route"
	ReasonDefaultGateway Reason = "overlaps-default-gateway"
)

// RefusedError names the destination and the reason, never the address.
type RefusedError struct {
	Destination string
	Reason      Reason
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("vpn destination %q: address refused (%s)", e.Destination, e.Reason)
}

// Unwrap lets errors.Is match ErrRefusedAddress.
func (e *RefusedError) Unwrap() error { return ErrRefusedAddress }

// ResolveError names the destination that failed to resolve. The resolver's
// own text is dropped: it can carry the resolver's address.
type ResolveError struct {
	Destination string
	// Empty is true when the lookup succeeded with no address.
	Empty bool
	// cause is a context error when the lookup was cancelled, else nil.
	cause error
}

func (e *ResolveError) Error() string {
	switch {
	case e.Empty:
		return fmt.Sprintf("vpn destination %q resolved to no address", e.Destination)
	case e.cause != nil:
		return fmt.Sprintf("vpn destination %q: lookup stopped: %v", e.Destination, e.cause)
	default:
		return fmt.Sprintf("vpn destination %q did not resolve", e.Destination)
	}
}

// ClusterMissingError names a cloud-cluster destination whose include list
// names clusters that no target project lists. The names are config names,
// never addresses.
type ClusterMissingError struct {
	Destination string
	Clusters    []string
}

func (e *ClusterMissingError) Error() string {
	return fmt.Sprintf("vpn destination %q: included clusters not found: %s", e.Destination, strings.Join(e.Clusters, ", "))
}

// Unwrap lets errors.Is match ErrResolve.
func (e *ClusterMissingError) Unwrap() error { return ErrResolve }

// Unwrap lets errors.Is match ErrResolve and a context error.
func (e *ResolveError) Unwrap() []error {
	if e.cause != nil {
		return []error{ErrResolve, e.cause}
	}
	return []error{ErrResolve}
}
