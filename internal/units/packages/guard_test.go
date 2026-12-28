package packages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// tool writes a made-up program for a script of this package.
func tool(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // a made-up program of the test
		t.Fatal(err)
	}
	return path
}

// runScript runs script with args and returns its status and what it said on stderr.
func runScript(t *testing.T, script string, args ...string) (int, string) {
	t.Helper()
	var said strings.Builder
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), shellTool, append([]string{"-c", script, "sh"}, args...)...) //nolint:gosec // the script of this package
	cmd.Stderr = &said
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), said.String()
	} else if err != nil {
		t.Fatal(err)
	}
	return 0, said.String()
}

// TestCheckRefusesWhatAnotherProgramBrings runs the shell line that the apply runs after
// `apt-get update`, with a made-up apt-get. It stops before the installation when a
// program brings the SSH server new, never for an update of it, and passes on the status
// of apt when apt fails, such as 100 for a program that Ubuntu does not offer.
func TestCheckRefusesWhatAnotherProgramBrings(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		said   string // what apt-get --simulate prints
		apt    int    // its status
		status int
		words  string
	}{
		"brings it":       {said: "Inst openssh-server (1:9.9-1 Ubuntu [amd64])\nInst ssh (1:9.9-1 Ubuntu [all])\n", status: 3, words: "Name openssh-server yourself"},
		"other type":      {said: "Inst openssh-server:amd64 (1:9.9-1 Ubuntu [amd64])\n", status: 3, words: "brings openssh-server"},
		"an update of it": {said: "Inst openssh-server [1:9.6-1] (1:9.9-1 Ubuntu [amd64])\n"},
		"not this one":    {said: "Inst ripgrep (15.1.0-1 Ubuntu [amd64])\n"},
		"not offered":     {apt: 100, status: 100, words: "cannot say"},
	} {
		dir := t.TempDir()
		said := filepath.Join(dir, "said")
		if err := os.WriteFile(said, []byte(tc.said), 0o600); err != nil {
			t.Fatal(err)
		}
		aptGet := tool(t, dir, "apt-get", "cat '"+said+"'\nexit "+strconv.Itoa(tc.apt))
		status, words := runScript(t, checkScript, aptGet, "openssh-server charon-systemd", "--", "ssh")
		if status != tc.status || !strings.Contains(words, tc.words) {
			t.Errorf("%s: status %d and %q, want %d and %q", name, status, words, tc.status, tc.words)
		}
	}
}

// TestLookAfterTheInstallation runs the installation inside the shell line of the look,
// with a made-up apt-get, dpkg-query and systemctl. A refused program that was not there
// before and is there afterwards fails the apply, also when apt failed, and the text names
// it and its services that run. A service that runs afterwards and did not before fails it
// too, whatever dpkg says. wskit stops and disables nothing.
func TestLookAfterTheInstallation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before, brings string
		// ran is the unit that runs before the installation, and active the one after.
		ran, active string
		apt, status int
		says        string
	}{
		"nothing comes":         {},
		"there before":          {before: "openssh-server", brings: "openssh-server", ran: "ssh.socket", active: "ssh.socket"},
		"came, does not run":    {brings: "openssh-server", status: 1, says: "Its services do not run now"},
		"came and runs":         {brings: "openssh-server", active: "ssh.socket", status: 1, says: "Its service runs now: ssh.socket. wskit does not know who brought it"},
		"apt failed, came":      {brings: "openssh-server", active: "ssh.socket", apt: 100, status: 100, says: "openssh-server is installed now and was not before"},
		"apt failed, none came": {apt: 100, status: 100},
		// dpkg alone does not say it: the package was there, or is not fully installed
		// afterwards, and its service started.
		"there before, starts now": {before: "openssh-server", brings: "openssh-server", active: "ssh.socket", status: 1, says: "A service of openssh-server runs now and did not run before the installation: ssh.socket"},
		"half installed, runs":     {active: "strongswan.service", status: 1, says: "A service of charon-systemd runs now and did not run before the installation: strongswan.service"},
		"apt failed, started":      {active: "ssh.service", apt: 100, status: 100, says: "did not run before the installation: ssh.service"},
	} {
		dir := t.TempDir()
		log := filepath.Join(dir, "log")
		installed := filepath.Join(dir, "installed")
		done := filepath.Join(dir, "done")
		if err := os.WriteFile(installed, []byte(tc.before+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		aptGet := tool(t, dir, "apt-get", "echo '"+tc.brings+"' >> '"+installed+"'\n: > '"+done+"'\nexit "+strconv.Itoa(tc.apt))
		dpkgQuery := tool(t, dir, "dpkg-query", `/usr/bin/grep -qx -- "$3" '`+installed+`' && printf installed; exit 0`)
		systemctl := tool(t, dir, "systemctl", `case "$1" in
is-active) if [ -e '`+done+`' ]; then [ "$3" = "`+tc.active+`" ]; else [ "$3" = "`+tc.ran+`" ]; fi ;;
*) echo "$1 $2" >> '`+log+`' ;;
esac`)
		status, words := runScript(t, lookScript, dpkgQuery, systemctl, "openssh-server=ssh.service,ssh.socket", "charon-systemd=strongswan.service", "--", aptGet, "install", "ripgrep")
		if status != tc.status || !strings.Contains(words, tc.says) || (tc.says == "" && words != "") {
			t.Errorf("%s: status %d and %q, want %d and %q", name, status, words, tc.status, tc.says)
		}
		if data, _ := os.ReadFile(log); len(data) != 0 { //nolint:gosec // in the test's own folder
			t.Errorf("%s: it changed services: %q", name, data)
		}
	}
}

// TestMaskWritesTheRecordFirst runs the mask line in a made-up unit folder. The record
// holds the inode of the link, a mask that is there already stays without a record, and
// another file at the place of the link stops it.
func TestMaskWritesTheRecordFirst(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the mask line uses GNU stat and mv")
	}
	dir := t.TempDir()
	units, untilStart := filepath.Join(dir, "system"), filepath.Join(dir, "run")
	marks := filepath.Join(dir, "lib", "masks")
	for _, folder := range []string{units, untilStart} {
		if err := os.Mkdir(folder, 0o755); err != nil { //nolint:gosec // a folder of the test
			t.Fatal(err)
		}
	}
	for _, link := range []string{filepath.Join(units, "ssh.socket"), filepath.Join(untilStart, "fail2ban.service")} {
		if err := os.Symlink("/dev/null", link); err != nil {
			t.Fatal(err)
		}
	}
	systemctl := tool(t, dir, "systemctl", "exit 0")
	mask := func(names ...string) (int, string) {
		return runScript(t, maskScript, append([]string{systemctl, marks, units, untilStart}, names...)...)
	}
	want := func(unit string) string {
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(units, unit), &st); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d\n%s", st.Ino, time.Unix(st.Ctim.Unix()).Format(linux.MaskTimeLayout))
	}
	if status, words := mask("ssh.service", "ssh.socket", "fail2ban.service"); status != 0 {
		t.Fatalf("status %d: %s", status, words)
	}
	record, err := os.ReadFile(filepath.Join(marks, "ssh.service")) //nolint:gosec // in the test's own folder
	if err != nil || strings.TrimSpace(string(record)) != want("ssh.service") {
		t.Errorf("record %q, %v; want the inode and change time %s", record, err, want("ssh.service"))
	}
	for _, unit := range []string{"ssh.socket", "fail2ban.service"} {
		if _, err := os.Stat(filepath.Join(marks, unit)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a record for a mask of %s that was there before: %v", unit, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(units, "fail2ban.service")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a lasting mask over a mask in /run: %v", err)
	}
	// A cut left the record with the inode alone: the next run leaves it so, and the
	// mask counts as a person's.
	ino, _, _ := strings.Cut(want("ssh.service"), "\n")
	if err := os.WriteFile(filepath.Join(marks, "ssh.service"), []byte(ino+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status, words := mask("ssh.service"); status != 0 {
		t.Fatalf("again: status %d: %s", status, words)
	}
	if record, err := os.ReadFile(filepath.Join(marks, "ssh.service")); err != nil || string(record) != ino+"\n" { //nolint:gosec // in the test's own folder
		t.Errorf("after the cut, record %q, %v; want the inode alone, untouched", record, err)
	}
	if err := os.WriteFile(filepath.Join(units, "strongswan.service"), []byte("[Unit]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status, _ := mask("strongswan.service"); status == 0 {
		t.Error("it masked over a file of a person")
	}
}
