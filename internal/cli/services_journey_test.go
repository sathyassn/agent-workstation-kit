package cli

import (
	"context"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// servicePart writes one file and turns one service on, as a part with a program
// that always runs does.
func servicePart(file, name string, services func(platform.HostReader) (*platform.Services, error), reload []string) func(*partsLab) managedPart {
	return func(l *partsLab) managedPart {
		return managedPart{
			id: contract.UnitMachineIdentity, sel: planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed},
			new: func() (*managed.Unit, error) {
				s, err := services(labHost(l))
				if err != nil {
					return nil, err
				}
				return managed.New(managed.Options{
					Unit: contract.UnitMachineIdentity, Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/machine-identity",
					Paths: []string{file}, Reload: [][]string{reload},
					Providers: []contract.StateProvider{s}, Keys: s.Keys(),
					Want: func(context.Context, contract.Inputs) (managed.Want, error) {
						return managed.Want{
							Files: []managed.File{{Path: file, Data: []byte("kit\n"), Shared: true}},
							Settings: []managed.Setting{
								{Provider: s, Key: platform.ServiceBootKey(name), Value: platform.ServiceOn, Label: name + " at the start of the machine"},
								{Provider: s, Key: platform.ServiceRunningKey(name), Value: platform.ServiceRunning, Label: name + " now"},
							},
						}, nil
					},
				})
			},
		}
	}
}

// A part switches a service of the system through the real commands and the
// engine, and gets the earlier state back, also after a cut at any change.
func TestAPartThatTurnsAServiceOn(t *testing.T) {
	t.Parallel()
	const (
		unit  = "demo.service"
		label = "com.example.demo"
		plist = "/Library/LaunchDaemons/com.example.demo.plist"
		off   = `<plist version="1.0"><dict><key>ProgramArguments</key><array><string>/usr/local/bin/demo</string></array><key>Disabled</key><true/></dict></plist>`
	)
	systemd := func(before platformtest.Unit) func() journey {
		return func() journey {
			var tool *platformtest.Systemctl
			part := servicePart("/etc/demo.conf", unit, func(h platform.HostReader) (*platform.Services, error) {
				return linux.NewServices(h, unit)
			}, linux.ReloadService(unit))
			return journey{
				before: map[string]string{"/etc/demo.conf": "system\n", "/bin/sh": "a shell\n"},
				part: func(l *partsLab) managedPart {
					tool = platformtest.NewSystemctl(map[string]platformtest.Unit{unit: before})
					return part(l)
				},
				command: func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
					return tool.Command(ctx, spec)
				},
				settings: func() string { return tool.State() },
				undoSays: []string{unit + " now: now running, becomes stopped"},
			}
		}
	}
	launchd := func() journey {
		var tool *platformtest.Launchctl
		part := servicePart("/etc/demo.conf", label, func(h platform.HostReader) (*platform.Services, error) {
			return darwin.NewServices(h, darwin.Daemon{Label: label, Plist: plist})
		}, darwin.RestartDaemon(label))
		return journey{
			before: map[string]string{"/etc/demo.conf": "system\n", "/bin/sh": "a shell\n", plist: off},
			part: func(l *partsLab) managedPart {
				tool = platformtest.NewLaunchctl(map[string]platformtest.Job{label: {Plist: plist, Off: true}})
				return part(l)
			},
			command: func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
				return tool.Command(ctx, spec)
			},
			settings: func() string { return tool.State() },
			undoSays: []string{label + " at the start of the machine: now on, becomes off"},
		}
	}
	for name, j := range map[string]func() journey{
		"systemd, off":    systemd(platformtest.Unit{File: "disabled"}),
		"systemd, masked": systemd(platformtest.Unit{File: "masked", Under: "disabled"}),
		"launchd":         launchd,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("whole way", func(t *testing.T) { t.Parallel(); j().run(t) })
			// Each has services of its own, because both run at the same time.
			t.Run("cut off, apply", func(t *testing.T) { t.Parallel(); j().cutApply(t) })
			t.Run("cut off, undo", func(t *testing.T) { t.Parallel(); j().cutUndo(t) })
		})
	}
}
