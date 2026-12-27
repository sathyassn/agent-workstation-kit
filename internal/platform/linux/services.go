package linux

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	unitStateDisabled = "disabled"
	unitStateStatic   = "static"
	unitStateIndirect = "indirect"

	unitActive      = "active"
	unitReloading   = "reloading"
	unitRefreshing  = "refreshing"
	unitActivating  = "activating"
	unitAutoRestart = "auto-restart"

	systemctlReloadIfActive = "try-reload-or-restart"
)

// reloadScript reloads a unit only when it is active. systemctl refuses
// try-reload-or-restart for a masked unit, and an undo can leave one. Status 3
// is a unit that is not active, and 4 one that does not exist.
const reloadScript = `"$1" is-active --quiet "$2"; case $? in 0) exec "$1" --no-ask-password ` + systemctlReloadIfActive + ` "$2";; 3|4) exit 0;; esac; exit 1`

// ReloadUnits is the command after a unit file changed.
func ReloadUnits() []string { return []string{systemctlTool, "daemon-reload"} }

// ReloadService is the command that makes unit read its files again if it runs.
// It does nothing for a unit that is stopped, masked or not installed, so it can
// run after an apply, an undo and a take-back.
func ReloadService(unit string) []string {
	return []string{shellBin, "-c", reloadScript, "sh", systemctlTool, unit}
}

// NewServices returns the systemd units of a part. The provider is
// contract.ProviderServices. The zero host is this machine.
func NewServices(host platform.HostReader, units ...string) (*platform.Services, error) {
	s, err := platform.NewServices(contract.ProviderServices, systemd{host}, units...)
	if err != nil {
		return nil, fmt.Errorf("systemd: %w", err)
	}
	return s, nil
}

type systemd struct{ host platform.HostReader }

var _ platform.ServiceManager = systemd{}

func (m systemd) systemctl(ctx context.Context, args ...string) (string, error) {
	out, err := m.host.Within(ctx).Tool(ctx, append([]string{systemctlTool, "--no-ask-password", "--no-pager"}, args...)...)
	if err != nil {
		return "", fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func (m systemd) Look(ctx context.Context, unit string) (platform.ServiceState, error) {
	out, err := m.systemctl(ctx, "show", "--property=LoadState,UnitFileState,ActiveState,SubState,MainPID", unit)
	if err != nil {
		return platform.ServiceState{}, err
	}
	props := map[string]string{}
	for line := range strings.Lines(out) {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[name] = value
		}
	}
	load, active := props["LoadState"], props["ActiveState"]
	file, ok := props["UnitFileState"]
	if load == "" || active == "" || !ok {
		return platform.ServiceState{}, fmt.Errorf("%w: systemctl does not say how %s is", platform.ErrProviderCommandFailed, unit)
	}
	state := platform.ServiceState{Installed: load != loadNotFound, Running: platform.ServiceStopped}
	switch active {
	case unitActive, unitReloading, unitRefreshing:
		state.Running = platform.ServiceRunning
	case unitActivating:
		// A service that ends at once again and again does not run.
		if !strings.HasPrefix(props["SubState"], unitAutoRestart) {
			state.Running = platform.ServiceRunning
		}
	}
	if state.PID, err = strconv.Atoi(props["MainPID"]); err != nil {
		state.PID = 0 // a socket or a timer has no process
	}
	switch file {
	case unitStateEnabled:
		state.Boot = platform.ServiceOn
	case unitStateDisabled:
		state.Boot = platform.ServiceOff
	case unitStateMasked:
		state.Boot = platform.ServiceMasked
	case unitStateStatic, unitStateIndirect:
		state.Boot = platform.ServiceStatic
	case "":
		state.Boot = "without a unit file"
		if !state.Installed {
			state.Boot = platform.ServiceOff
		}
	default:
		state.Boot = file
	}
	return state, nil
}

func (m systemd) SetBoot(ctx context.Context, unit string, now platform.ServiceState, want string) (err error) {
	if now.Boot == platform.ServiceMasked {
		// What was there before the mask appears again.
		if _, err := m.systemctl(ctx, "unmask", unit); err != nil {
			return err
		}
		defer func() {
			if err != nil { // two steps count as one
				_, again := m.systemctl(context.WithoutCancel(ctx), "mask", unit)
				err = errors.Join(err, again)
			}
		}()
		if now, err = m.Look(ctx, unit); err != nil || now.Boot == want {
			return err
		}
	}
	verb := ""
	switch want {
	case platform.ServiceMasked:
		verb = "mask"
	case platform.ServiceOn:
		verb = "enable"
	case platform.ServiceOff:
		verb = "disable"
	}
	switch {
	case want != platform.ServiceMasked && !now.Installed:
		return fmt.Errorf("%w: %s", platform.ErrServiceMissing, unit)
	case want != platform.ServiceMasked && (verb == "" || now.Boot == platform.ServiceStatic):
		return fmt.Errorf("%w: %s is %s and cannot be %s", platform.ErrServiceState, unit, now.Boot, want)
	}
	_, err = m.systemctl(ctx, verb, unit)
	return err
}

func (m systemd) SetRunning(ctx context.Context, unit string, now platform.ServiceState, running bool) error {
	verb := "stop"
	if running {
		if !now.Installed {
			return fmt.Errorf("%w: %s", platform.ErrServiceMissing, unit)
		}
		verb = "start"
	}
	_, err := m.systemctl(ctx, verb, unit)
	return err
}

func (m systemd) Reload(ctx context.Context, unit string) error {
	for _, argv := range [][]string{ReloadUnits(), ReloadService(unit)} {
		if _, err := m.host.Within(ctx).Tool(ctx, argv...); err != nil {
			return fmt.Errorf("systemctl: %w", err)
		}
	}
	return nil
}

func (systemd) Command(unit, value string) string {
	line := func(verbs ...string) string {
		for i, verb := range verbs {
			verbs[i] = "sudo " + systemctlTool + " " + verb + " " + unit
		}
		return strings.Join(verbs, " && ")
	}
	switch value {
	case platform.ServiceOn:
		return line("unmask", "enable")
	case platform.ServiceOff:
		return line("unmask", "disable")
	case platform.ServiceMasked:
		return line("mask")
	case platform.ServiceStatic:
		return line("unmask")
	case platform.ServiceRunning:
		return line("start")
	case platform.ServiceStopped:
		return line("stop")
	}
	return ""
}
