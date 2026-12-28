package doctor

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"time"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// CheckSystemSupport is the check of the end of support of the system.
	CheckSystemSupport contract.CheckName = "doctor.system_support"

	// SupportFile is the one file with the dates and their sources.
	SupportFile = "registry/platforms.toml"

	monthLayout = "2006-01"
)

// SupportOptions configure SystemSupportCheck. The zero value reads this
// machine and the list in the program.
type SupportOptions struct {
	// Release returns the release of the machine, such as "ubuntu-24.04".
	Release func(ctx context.Context) (string, error)
	// Registry is the content of SupportFile; nil uses the one in the program.
	Registry []byte
	// Now overrides time.Now.
	Now func() time.Time
}

// SystemSupportCheck warns when the vendor soon ends the support of the system.
func SystemSupportCheck(opts SupportOptions) Check {
	if opts.Release == nil {
		opts.Release = platform.HostRelease
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return Check{Name: CheckSystemSupport, Read: func(ctx context.Context) (CheckHealth, error) {
		data := opts.Registry
		if data == nil {
			var err error
			if data, err = fs.ReadFile(wskit.RegistryFS(), SupportFile); err != nil {
				return CheckHealth{}, fmt.Errorf("read %s: %w", SupportFile, err)
			}
		}
		registry, err := platform.ReadRegistry(data)
		if err != nil {
			return CheckHealth{}, fmt.Errorf("read %s: %w", SupportFile, err)
		}
		release, err := opts.Release(ctx)
		if err != nil {
			return CheckHealth{}, fmt.Errorf("find the release of this system: %w", err)
		}
		return systemSupport(registry, release, opts.Now())
	}}
}

func systemSupport(registry platform.Registry, release string, now time.Time) (CheckHealth, error) {
	row, listed := registry.Find(release)
	if !listed {
		names := make([]string, 0, len(registry.Platforms))
		for _, p := range registry.Platforms {
			names = append(names, p.ID)
		}
		return CheckHealth{
			State: CheckFails, Detail: release + " is not a system that the kit supports",
			Next: "Move to a supported system: " + strings.Join(names, ", ") + ".",
		}, nil
	}
	if row.SupportEnds == "" {
		return CheckHealth{
			State:  CheckOK,
			Detail: "the kit supports " + release + ". The vendor publishes no date for the end of support",
		}, nil
	}
	month, err := time.Parse(monthLayout, row.SupportEnds)
	if err != nil {
		return CheckHealth{}, fmt.Errorf("the date %q for %s in %s is not a month: %w", row.SupportEnds, release, SupportFile, err)
	}
	// The vendor names a month and no day. The warning counts to its first day,
	// and the support counts as ended when the month is over.
	const upgrade = "Plan the move to a newer release."
	left := EvaluateOSLifecycle(release, now, month)
	switch {
	case !now.Before(month.AddDate(0, 1, 0)):
		return CheckHealth{
			State: CheckFails, Detail: release + " has no vendor support since the end of " + row.SupportEnds,
			Next: "Move to a newer release now. The system gets no security updates.",
		}, nil
	case left.Severity == severityFail || !now.Before(month):
		return CheckHealth{State: CheckWarns, Detail: "the vendor support of " + release + " ends this month", Next: upgrade}, nil
	case left.Severity == severityWarn:
		return CheckHealth{
			State: CheckWarns, Detail: fmt.Sprintf("the vendor support of %s ends in %s, in %d days", release, row.SupportEnds, left.DaysRemaining),
			Next: upgrade,
		}, nil
	}
	return CheckHealth{State: CheckOK, Detail: "the vendor supports " + release + " until " + row.SupportEnds}, nil
}

// CrashReportsCheck puts CheckCrashReports into the health check.
func CrashReportsCheck(opts CrashCheckOptions) Check {
	return Check{Name: CheckCrashReportsName, Read: func(ctx context.Context) (CheckHealth, error) {
		rep, err := CheckCrashReports(ctx, opts)
		if err != nil {
			return CheckHealth{}, err
		}
		h := CheckHealth{State: CheckOK, Detail: rep.Detail}
		switch rep.Status {
		case CrashStatusSkipped:
			h.State = CheckSkipped
		case CrashStatusAlarm:
			h.State = CheckFails
			h.Next = "Look at each report, find the cause, and then delete it."
		}
		return h, nil
	}}
}
