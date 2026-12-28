package sysjob

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	systemdFolder = "/etc/systemd/system"
	systemdPrefix = "wskit-safety-timer-"
	serviceSuffix = ".service"
	timerSuffix   = ".timer"
)

// NewSystemd returns the job as a timer of systemd.
func NewSystemd(o Options) (*Job, error) { return newJob(o, systemd{o}) }

type systemd struct{ o Options }

func (systemd) folder() string { return systemdFolder }

func (systemd) main(run contract.RunID) string { return systemdPrefix + string(run) + serviceSuffix }

func (systemd) timer(run contract.RunID) string { return systemdPrefix + string(run) + timerSuffix }

func (systemd) run(name string) contract.RunID {
	middle, ok := strings.CutPrefix(name, systemdPrefix)
	if !ok {
		return ""
	}
	run, ok := strings.CutSuffix(middle, serviceSuffix)
	if !ok || platform.ValidateRunID(contract.RunID(run)) != nil {
		return ""
	}
	return contract.RunID(run)
}

func (systemd) checksum() string { return "/usr/bin/sha256sum --check --status" }

func (systemd) repeats() bool { return false }

// early is the check after OnActiveSec. The next one comes 30 seconds later.
func (systemd) early() int { return 1 }

// texts are the service with the check and its timer. The timer is on, so it runs
// again after a restart, and OnActiveSec counts from there. OnBootSec would run at
// once on a machine that is up for longer.
func (d systemd) texts(run contract.RunID, guardLine string, argv []string) (map[string]string, error) {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = systemdQuote(a)
	}
	about := "Description=Safety timer of the Agent Workstation Kit for run " + string(run) + "\n"
	seconds := strconv.Itoa(int(interval.Seconds()))
	return map[string]string{
		d.main(run): "# " + guardLine + "\n[Unit]\n" + about +
			"RequiresMountsFor=" + systemdQuote(d.o.Dir) + "\n" +
			"\n[Service]\nType=oneshot\nTimeoutStartSec=20min\nExecStart=" + strings.Join(words, " ") + "\n",
		d.timer(run): "[Unit]\n" + about +
			"\n[Timer]\nOnActiveSec=5s\nOnUnitInactiveSec=" + seconds + "s\nAccuracySec=1s\n" +
			"\n[Install]\nWantedBy=timers.target\n",
	}, nil
}

// systemdQuote writes one word of a command line. systemd replaces what follows $
// and %, also between quotes.
func systemdQuote(word string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", "$$", "%", "%%", "\n", `\n`).Replace(word) + `"`
}

func (d systemd) services(run contract.RunID) (*platform.Services, error) {
	s, err := linux.NewServices(d.o.Host, d.timer(run))
	if err != nil {
		return nil, fmt.Errorf("safety timer: %w", err)
	}
	return s, nil
}

func (d systemd) reload(ctx context.Context) error {
	if _, err := d.o.Host.Tool(ctx, linux.ReloadUnits()...); err != nil {
		return fmt.Errorf("make systemd read the units: %w", err)
	}
	return nil
}

func (d systemd) start(ctx context.Context, run contract.RunID) error {
	if err := d.reload(ctx); err != nil {
		return err
	}
	return set(ctx, d.services, run, d.timer(run), platform.ServiceOn, platform.ServiceRunning)
}

// remove stops the timer first. The service that runs this program goes on to its
// end.
func (d systemd) remove(ctx context.Context, run contract.RunID, drop func(string) error) error {
	if err := set(ctx, d.services, run, d.timer(run), platform.ServiceOff, platform.ServiceStopped); err != nil {
		return err
	}
	for _, name := range []string{d.timer(run), d.main(run)} {
		if err := drop(name); err != nil {
			return err
		}
	}
	return d.reload(ctx)
}

// set gives the job its two values and checks each. A job that is not installed is
// off and stopped already.
func set(
	ctx context.Context, open func(contract.RunID) (*platform.Services, error), run contract.RunID, name, boot, running string,
) error {
	s, err := open(run)
	if err != nil {
		return err
	}
	for _, step := range []struct {
		key   contract.StateKey
		value string
	}{{platform.ServiceBootKey(name), boot}, {platform.ServiceRunningKey(name), running}} {
		if err := s.Write(ctx, step.key, contract.State{Value: step.value}); err != nil {
			return fmt.Errorf("safety timer: %w", err)
		}
	}
	return nil
}
