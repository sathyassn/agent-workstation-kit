package sysjob

import (
	"context"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	launchdFolder = "/Library/LaunchDaemons"
	launchdPrefix = "dev.agent-workstation-kit.safety-timer."
	plistSuffix   = ".plist"
)

// NewLaunchd returns the job as a daemon of launchd.
func NewLaunchd(o Options) (*Job, error) { return newJob(o, launchd{o}) }

type launchd struct{ o Options }

func (launchd) folder() string { return launchdFolder }

func (launchd) label(run contract.RunID) string { return launchdPrefix + string(run) }

func (d launchd) main(run contract.RunID) string { return d.label(run) + plistSuffix }

func (launchd) run(name string) contract.RunID {
	middle, ok := strings.CutPrefix(name, launchdPrefix)
	if !ok {
		return ""
	}
	run, ok := strings.CutSuffix(middle, plistSuffix)
	if !ok || platform.ValidateRunID(contract.RunID(run)) != nil {
		return ""
	}
	return contract.RunID(run)
}

func (launchd) checksum() string { return "/usr/bin/shasum -a 256 -c --status" }

func (launchd) repeats() bool { return true }

func (launchd) early() int { return 2 }

// texts is the daemon. It stays and repeats the check itself. KeepAlive starts it again
// when it ends, and StartInterval does so too. Without Interactive and LegacyTimers,
// macOS may put off what the daemon wants to do at a certain time. launchd keeps no
// output of a job, so what it cannot say in the state goes into a file.
func (d launchd) texts(run contract.RunID, guardLine string, argv []string) (map[string]string, error) {
	var b strings.Builder
	b.WriteString(xml.Header)
	b.WriteString("<!-- " + guardLine + " -->\n<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("<key>Label</key><string>" + d.label(run) + "</string>\n<key>ProgramArguments</key>\n<array>\n")
	for _, a := range argv {
		// The way back does not depend on how launchd reads a line break.
		text, err := darwin.PlistLine(a)
		if err != nil {
			return nil, fmt.Errorf("write the job of the safety timer: %w", err)
		}
		b.WriteString("<string>" + text + "</string>\n")
	}
	errorLog, err := darwin.PlistLine(filepath.Join(d.o.Dir, errorsName))
	if err != nil {
		return nil, fmt.Errorf("write the job of the safety timer: %w", err)
	}
	b.WriteString("</array>\n<key>RunAtLoad</key><true/>\n<key>KeepAlive</key><true/>\n<key>StartInterval</key><integer>" +
		strconv.Itoa(int(interval.Seconds())) + "</integer>\n<key>ProcessType</key><string>Interactive</string>\n" +
		"<key>LegacyTimers</key><true/>\n<key>StandardErrorPath</key><string>" + errorLog + "</string>\n</dict>\n</plist>\n")
	return map[string]string{d.main(run): b.String()}, nil
}

func (d launchd) services(run contract.RunID) (*platform.Services, error) {
	s, err := darwin.NewServices(d.o.Host, darwin.Daemon{Label: d.label(run), Plist: launchdFolder + "/" + d.main(run)})
	if err != nil {
		return nil, fmt.Errorf("safety timer: %w", err)
	}
	return s, nil
}

func (d launchd) start(ctx context.Context, run contract.RunID) error {
	return set(ctx, d.services, run, d.label(run), platform.ServiceOn, platform.ServiceRunning)
}

// remove deletes the definition first, because launchd ends this program when it
// is the job itself. Without the definition, the job does not come back at the next
// start.
func (d launchd) remove(ctx context.Context, run contract.RunID, drop func(string) error) error {
	if err := drop(d.main(run)); err != nil {
		return err
	}
	s, err := d.services(run)
	if err != nil {
		return err
	}
	if err := s.Write(ctx, platform.ServiceRunningKey(d.label(run)), contract.State{Value: platform.ServiceStopped}); err != nil {
		return fmt.Errorf("safety timer: %w", err)
	}
	return nil
}
