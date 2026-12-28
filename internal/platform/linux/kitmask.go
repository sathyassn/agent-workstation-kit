package linux

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// KitMaskDir holds one file for each systemd unit that the part packages masked, named
// after the unit. The part masks the services of a program that a person names and that
// its apply installs new, such as ssh.socket of openssh-server, so that they cannot start
// before the part that turns them on. The file names the link to /dev/null that is the
// mask on two lines: its inode number, and its change time to the nanosecond as
// `stat -c %z` prints it. A record without both lines proves nothing.
const KitMaskDir = "/var/lib/agent-workstation-kit/masks"

// MaskTimeLayout is the change time of `stat -c %z` on Linux, which always has nine
// digits after the second, such as "2026-12-27 22:40:01.123456789 +0000". A time with
// fewer digits does not parse, so a record in whole seconds does not count.
const MaskTimeLayout = "2006-01-02 15:04:05.000000000 -0700"

// UnitFolder is where `systemctl mask` and the part packages put a mask.
const UnitFolder = "/etc/systemd/system"

// RuntimeUnitFolder is where `systemctl mask --runtime` puts a mask, which lasts until
// the next start of the machine.
const RuntimeUnitFolder = "/run/systemd/system"

// KitMasked says that unit is masked by the kit: the mask is a link to /dev/null, and it
// is the very link that the record of the part packages names, by inode and change time
// together. A mask that a person made later, also with an inode number used again, is
// another link and does not count. Anything that cannot be read counts as a mask whose
// origin the kit cannot prove.
func KitMasked(host interface{ Path(string) string }, unit string) bool {
	if unit == "" || filepath.Base(unit) != unit {
		return false
	}
	record, err := os.ReadFile(host.Path(filepath.Join(KitMaskDir, unit)))
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSuffix(string(record), "\n"), "\n")
	if len(lines) != 2 {
		return false
	}
	ino, err := strconv.ParseUint(lines[0], 10, 64)
	if err != nil {
		return false
	}
	changed, err := time.Parse(MaskTimeLayout, lines[1])
	if err != nil {
		return false
	}
	link := host.Path(filepath.Join(UnitFolder, unit))
	var st unix.Stat_t
	if err := unix.Lstat(link, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return false
	}
	if uint64(st.Ino) != ino || !time.Unix(st.Ctim.Unix()).Equal(changed) { //nolint:unconvert // the types differ between systems
		return false
	}
	target, err := os.Readlink(link)
	return err == nil && target == "/dev/null"
}
