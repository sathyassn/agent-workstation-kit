package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Values of ServiceBootKey.
const (
	// ServiceOn starts with the machine.
	ServiceOn = "on"
	// ServiceOff does not start with the machine. A service that is not installed
	// reads as off, so an undo of "on" is complete after its files are gone too.
	ServiceOff = "off"
	// ServiceMasked cannot be started at all. launchd does not have it.
	ServiceMasked = "masked"
	// ServiceStatic has no switch, because only another unit starts it. launchd
	// does not have it.
	ServiceStatic = "static"
)

// Values of ServiceRunningKey.
const (
	// ServiceRunning is a unit that is active, or a job that launchd has loaded.
	// launchd starts some jobs, such as sshd, only when somebody connects.
	ServiceRunning = "running"
	ServiceStopped = "stopped"
)

const (
	serviceBootSuffix    = "/boot"
	serviceRunningSuffix = "/running"
	servicesSnapshotVer  = 1
)

// Sentinel errors of the services.
var (
	// ErrServiceMissing reports a change to a service that is not installed.
	ErrServiceMissing = errors.New("the service is not installed")
	// ErrServiceState reports a state that the kit could not put back.
	ErrServiceState = errors.New("the service is in a state that the kit does not change")
	// ErrServiceNotChanged reports a change that the system accepted and that the
	// next look does not show.
	ErrServiceNotChanged = errors.New("the service did not change")
	// ErrServiceName reports a name that is not one service.
	ErrServiceName = errors.New("invalid service name")
)

var serviceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_.@-]{0,254}$`)

// ServiceBootKey is the key for whether the service starts with the machine.
func ServiceBootKey(name string) contract.StateKey {
	return contract.StateKey(name + serviceBootSuffix)
}

// ServiceRunningKey is the key for whether the service runs now.
func ServiceRunningKey(name string) contract.StateKey {
	return contract.StateKey(name + serviceRunningSuffix)
}

// ServiceState is how one service is now.
type ServiceState struct {
	// Installed is false when the system does not know the service. A masked one
	// counts as installed.
	Installed bool
	// Boot is one of the four values above, or the system's own word for a state
	// that the kit does not change.
	Boot string
	// Running is ServiceRunning or ServiceStopped.
	Running string
	// PID is the main process, or 0 when there is none or the system names none.
	PID int
}

func (s ServiceState) bootKnown() bool {
	return slices.Contains([]string{ServiceOn, ServiceOff, ServiceMasked, ServiceStatic}, s.Boot)
}

// ServiceManager is what systemd and launchd do differently.
type ServiceManager interface {
	Look(ctx context.Context, name string) (ServiceState, error)
	SetBoot(ctx context.Context, name string, now ServiceState, want string) error
	SetRunning(ctx context.Context, name string, now ServiceState, running bool) error
	Reload(ctx context.Context, name string) error
	// Command is what a person types for the same change, or empty for a value
	// that the system does not have.
	Command(name, value string) string
}

// Services are the services that one part switches. It implements
// contract.StateProvider with two keys for each service.
//
// Give the settings of a part in this order: running before boot to turn a
// service off, boot before running to turn it on. An undo goes the other way.
type Services struct {
	provider contract.StateProviderName
	manager  ServiceManager
	names    []string
}

var _ contract.StateProvider = (*Services)(nil)

// NewServices is for the packages linux and darwin. A part uses the function of
// the same name there.
func NewServices(provider contract.StateProviderName, manager ServiceManager, names ...string) (*Services, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: none given", ErrServiceName)
	}
	for i, name := range names {
		if !serviceName.MatchString(name) || slices.Contains(names[:i], name) {
			return nil, fmt.Errorf("%w: %q", ErrServiceName, name)
		}
	}
	return &Services{provider: provider, manager: manager, names: slices.Clone(names)}, nil
}

// Name returns the name of the provider.
func (s *Services) Name() contract.StateProviderName { return s.provider }

// bootSteps is a ServiceManager whose SetBoot takes more than one step, so that a
// cut can leave a boot value between from and to.
type bootSteps interface {
	BootBetween(from, to string) []string
}

// IntermediateStates are the boot values that a cut can leave between from and to,
// such as a unit without its mask that is not yet enabled. The recovery of a run
// counts them as the kit's own, and its take-back writes from back.
func (s *Services) IntermediateStates(key contract.StateKey, from, to string) []string {
	m, ok := s.manager.(bootSteps)
	if _, boot, err := s.split(key); err != nil || !boot || !ok || from == to {
		return nil
	}
	return m.BootBetween(from, to)
}

// Keys are the keys of all services.
func (s *Services) Keys() []contract.StateKey {
	keys := make([]contract.StateKey, 0, 2*len(s.names))
	for _, name := range s.names {
		keys = append(keys, ServiceBootKey(name), ServiceRunningKey(name))
	}
	return keys
}

// Look returns how a service is now.
func (s *Services) Look(ctx context.Context, name string) (ServiceState, error) {
	if !slices.Contains(s.names, name) {
		return ServiceState{}, fmt.Errorf("%w: %q", ErrStateKeyNotFound, name)
	}
	state, err := s.manager.Look(ctx, name)
	if err != nil {
		return ServiceState{}, fmt.Errorf("look at service %s: %w", name, err)
	}
	return state, nil
}

// Reload makes a running service read its files again. A stopped one stays
// stopped. After a cut the service can be stopped, so write
// ServiceRunning afterwards when it must run.
func (s *Services) Reload(ctx context.Context, name string) error {
	if !slices.Contains(s.names, name) {
		return fmt.Errorf("%w: %q", ErrStateKeyNotFound, name)
	}
	if err := s.manager.Reload(ctx, name); err != nil {
		return fmt.Errorf("reload service %s: %w", name, err)
	}
	return nil
}

func (s *Services) split(key contract.StateKey) (name string, boot bool, err error) {
	name, boot = strings.CutSuffix(string(key), serviceBootSuffix)
	if !boot {
		name = strings.TrimSuffix(string(key), serviceRunningSuffix)
	}
	if name == string(key) || !slices.Contains(s.names, name) {
		return "", false, fmt.Errorf("%w: %q", ErrStateKeyNotFound, key)
	}
	return name, boot, nil
}

// Read returns the value of key. It refuses a state that no write could bring
// back, so a preview stops there and nothing is changed.
func (s *Services) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	name, boot, err := s.split(key)
	if err != nil {
		return contract.State{}, err
	}
	now, err := s.Look(ctx, name)
	if err != nil {
		return contract.State{}, err
	}
	if !boot {
		return contract.State{Value: now.Running}, nil
	}
	if !now.bootKnown() {
		return contract.State{}, fmt.Errorf("%w: %s is %q", ErrServiceState, name, now.Boot)
	}
	return contract.State{Value: now.Boot}, nil
}

// Write changes key and looks again, because a system tool can end without an
// error and still change nothing.
func (s *Services) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	name, boot, err := s.split(key)
	if err != nil {
		return err
	}
	if s.SetCommand(key, want) == "" {
		return fmt.Errorf("%w: %s cannot be %q", ErrInvalidStateValue, key, want.Value)
	}
	now, err := s.Look(ctx, name)
	if err != nil {
		return err
	}
	value := func(st ServiceState) string {
		if boot {
			return st.Boot
		}
		return st.Running
	}
	switch {
	case value(now) == want.Value:
		return nil
	case boot && !now.bootKnown():
		return fmt.Errorf("%w: %s is %q", ErrServiceState, name, now.Boot)
	case boot:
		err = s.manager.SetBoot(ctx, name, now, want.Value)
	default:
		err = s.manager.SetRunning(ctx, name, now, want.Value == ServiceRunning)
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	after, err := s.Look(ctx, name)
	if err != nil {
		return err
	}
	if value(after) != want.Value {
		return fmt.Errorf("%w: %s is %s, wanted %s", ErrServiceNotChanged, key, value(after), want.Value)
	}
	return nil
}

// SetCommand is the shell command with which a person sets key to want, or empty
// for a key or value that Write refuses.
func (s *Services) SetCommand(key contract.StateKey, want contract.State) string {
	name, boot, err := s.split(key)
	running := want.Value == ServiceRunning || want.Value == ServiceStopped
	if err != nil || boot == running {
		return ""
	}
	return s.manager.Command(name, want.Value)
}

type servicesSnapshot struct {
	Version  int            `json:"version"`
	Services []savedService `json:"services"`
}

type savedService struct {
	Name    string `json:"name"`
	Boot    string `json:"boot"`
	Running string `json:"running"`
}

// Snapshot records every service.
func (s *Services) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	snap := servicesSnapshot{Version: servicesSnapshotVer}
	for _, name := range s.names {
		now, err := s.Look(ctx, name)
		if err != nil {
			return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", s.provider, err)
		}
		snap.Services = append(snap.Services, savedService{Name: name, Boot: now.Boot, Running: now.Running})
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", s.provider, err)
	}
	return contract.Snapshot{Provider: s.provider, Data: data}, nil
}

func (s *Services) decode(data []byte) ([]savedService, error) {
	var snap servicesSnapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptSnapshot, err)
	}
	if snap.Version != servicesSnapshotVer {
		return nil, fmt.Errorf("%w: unsupported snapshot version %d", ErrCorruptSnapshot, snap.Version)
	}
	seen := map[string]bool{}
	for _, one := range snap.Services {
		if !slices.Contains(s.names, one.Name) || seen[one.Name] || one.Boot == "" ||
			(one.Running != ServiceRunning && one.Running != ServiceStopped) {
			return nil, fmt.Errorf("%w: service %q", ErrCorruptSnapshot, one.Name)
		}
		seen[one.Name] = true
	}
	return snap.Services, nil
}

// SavedValues reads the values that a snapshot of this provider holds.
func (s *Services) SavedValues(snapshot []byte) (map[contract.StateKey]string, error) {
	saved, err := s.decode(snapshot)
	if err != nil {
		return nil, err
	}
	values := map[contract.StateKey]string{}
	for _, one := range saved {
		values[ServiceBootKey(one.Name)] = one.Boot
		values[ServiceRunningKey(one.Name)] = one.Running
	}
	return values, nil
}

// Restore puts every service back as snap has it. It stops first and starts
// last, because a socket cannot start while its service runs. One service that
// cannot go back does not keep the others from it.
func (s *Services) Restore(ctx context.Context, snap contract.Snapshot) error {
	if snap.Provider != s.provider {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q", ErrSnapshotProviderMismatch, snap.Provider, s.provider)
	}
	saved, err := s.decode(snap.Data)
	if err != nil {
		return err
	}
	var failed []error
	back := func(key contract.StateKey, value string) {
		if err := s.Write(ctx, key, contract.State{Value: value}); err != nil {
			failed = append(failed, err)
		}
	}
	for _, one := range slices.Backward(saved) {
		if one.Running == ServiceStopped {
			back(ServiceRunningKey(one.Name), one.Running)
		}
	}
	for _, one := range saved {
		if one.Boot == ServiceMasked {
			continue
		}
		if (ServiceState{Boot: one.Boot}).bootKnown() {
			back(ServiceBootKey(one.Name), one.Boot)
			continue
		}
		// Write never changes such a state, so it must still be the same.
		if now, err := s.Look(ctx, one.Name); err != nil || now.Boot != one.Boot {
			failed = append(failed, errors.Join(fmt.Errorf("%w: %s was %q", ErrServiceState, one.Name, one.Boot), err))
		}
	}
	for _, one := range saved {
		if one.Running == ServiceRunning {
			back(ServiceRunningKey(one.Name), one.Running)
		}
	}
	for _, one := range saved { // a masked service cannot start any more
		if one.Boot == ServiceMasked {
			back(ServiceBootKey(one.Name), one.Boot)
		}
	}
	if err := errors.Join(failed...); err != nil {
		return fmt.Errorf("restore %s: %w", s.provider, err)
	}
	return nil
}

// Within returns r with the runner that the engine put into ctx, so that a
// command of a provider belongs to the run. Without one it returns r.
func (r HostReader) Within(ctx context.Context) HostReader {
	if runner := CommandRunnerFromContext(ctx); runner != nil {
		r.Runner = runner
	}
	return r
}
