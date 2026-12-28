package darwin

import (
	"context"
	"fmt"
	"os/user"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const microsecondsPerSecond = 1_000_000

var _ platform.ConnectionReader = ConnectionReader{}

// Running lists every process.
func (ConnectionReader) Running(ctx context.Context) ([]platform.RunningProcess, error) {
	boot, err := NewProcessInspector().BootID(ctx)
	if err != nil {
		return nil, err
	}
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("list the processes: %w", err)
	}
	out := make([]platform.RunningProcess, 0, len(all))
	for i := range all {
		p := &all[i]
		name, uid := unix.ByteSliceToString(p.Proc.P_comm[:]), int(p.Eproc.Ucred.Uid)
		out = append(out, platform.RunningProcess{
			ProcessIdentity: platform.ProcessIdentity{BootID: boot, PID: int(p.Proc.P_pid), StartTime: startText(p.Proc.P_starttime)},
			Parent:          int(p.Eproc.Ppid),
			UID:             uid,
			Name:            name,
			Started:         p.Proc.P_starttime.Sec*microsecondsPerSecond + int64(p.Proc.P_starttime.Usec),
			NoMachineServer: ofNoMachine(name, uid, lookupAccount),
			// launchd starts it as root when somebody connects over Screen Sharing.
			ScreenSharingServer: name == platform.ScreenSharingName && uid == 0,
		})
	}
	return out, nil
}

func lookupAccount(name string) (uid string, err error) {
	u, err := user.Lookup(name)
	if err != nil {
		return "", err //nolint:wrapcheck // the caller only asks whether there is one
	}
	return u.Uid, nil
}

// ofNoMachine reports whether a process with this name and account belongs to a
// NoMachine server. Everybody can name a program so, but nobody without administrator
// rights can run one with the account of the server.
func ofNoMachine(name string, uid int, lookup func(string) (string, error)) bool {
	if !slices.Contains(platform.NoMachinePrograms(), name) {
		return false
	}
	if uid == 0 {
		return true
	}
	account, err := lookup(platform.NoMachineAccount)
	return err == nil && account == strconv.Itoa(uid)
}
