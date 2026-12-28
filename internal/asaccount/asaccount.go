// Package asaccount asks another account of this machine a question: an administrator
// runs one program as that account and reads what it prints.
//
// The program gets nothing of the administrator: no terminal, no input, no variables
// and no groups. What it prints comes from the other account, so the caller treats it
// as the word of that account.
package asaccount

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

const (
	maxOutput = 1 << 20
	// endAfter is how long a program has to end after it was told to.
	endAfter = 2 * time.Second

	searchPath = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	runtimeTop = "/run/user"
	busName    = "bus"
)

// Errors of this package. They are never reassigned.
var (
	// ErrAdministrator refuses the account root, because its answer would say nothing
	// about another account.
	ErrAdministrator = errors.New("this is the account of the administrator")
	// ErrNoHome refuses an account without a home folder.
	ErrNoHome = errors.New("the account has no home folder")
	// ErrNoPath refuses a program that is not named with its whole path.
	ErrNoPath = errors.New("the program needs its whole path")
	// ErrTooLong says that the program printed more than an answer has.
	ErrTooLong = errors.New("the answer is too long")
)

// Account is an account of this machine.
type Account struct {
	Name     string
	UID, GID uint32
	Home     string
}

// Lookup finds an account by its name.
func Lookup(name string) (Account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return Account{}, fmt.Errorf("find the account: %w", err)
	}
	return fromUser(u)
}

func fromUser(u *user.User) (Account, error) {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return Account{}, fmt.Errorf("the number of the account %s: %w", u.Username, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return Account{}, fmt.Errorf("the group of the account %s: %w", u.Username, err)
	}
	switch {
	case uid == 0:
		return Account{}, fmt.Errorf("%s: %w", u.Username, ErrAdministrator)
	case !filepath.IsAbs(u.HomeDir) || filepath.Clean(u.HomeDir) == "/":
		return Account{}, fmt.Errorf("%s: %w", u.Username, ErrNoHome)
	}
	return Account{Name: u.Username, UID: uint32(uid), GID: uint32(gid), Home: filepath.Clean(u.HomeDir)}, nil
}

// Answer is what a program printed and how it ended.
type Answer struct {
	ExitCode int
	Stdout   []byte
	Stderr   string
}

// Run runs argv as the account a and waits for it, at most until ctx ends. An exit
// code other than 0 is an answer and no error.
func Run(ctx context.Context, a Account, argv ...string) (Answer, error) {
	if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
		return Answer{}, fmt.Errorf("run as %s: %w", a.Name, ErrNoPath)
	}
	if a.UID == 0 {
		return Answer{}, fmt.Errorf("run as %s: %w", a.Name, ErrAdministrator)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the caller names a program of the kit, and no shell reads it
	cmd.Dir, cmd.Env = "/", environment(a, runtimeTop)
	// In a session of its own the program has no terminal in which it could type for
	// the administrator, and all that it starts ends with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if int(a.UID) != os.Geteuid() {
		// Only the first group: with fewer rights than a sign-in gives, a check can
		// fail, and it never passes by mistake. Go gives the list to setgroups on both
		// systems, also an empty one (syscall/exec_libc2.go and exec_linux.go). What
		// macOS makes of an empty list is not known here, so the list is never empty.
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: a.UID, Gid: a.GID, Groups: []uint32{a.GID}}
	}
	cmd.Cancel = func() error { return signalGroup(cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = endAfter
	stdout, stderr := &capped{}, &capped{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		return Answer{}, fmt.Errorf("run as %s: %w", a.Name, err)
	}
	err := cmd.Wait()
	if ctx.Err() != nil {
		_ = signalGroup(cmd.Process.Pid, syscall.SIGKILL) // what did not listen to the first signal
		return Answer{}, fmt.Errorf("run as %s: %w", a.Name, ctx.Err())
	}
	var ended *exec.ExitError
	if err != nil && !errors.As(err, &ended) {
		return Answer{}, fmt.Errorf("run as %s: %w", a.Name, err)
	}
	if stdout.over {
		return Answer{}, fmt.Errorf("run as %s: %w", a.Name, ErrTooLong)
	}
	return Answer{ExitCode: cmd.ProcessState.ExitCode(), Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.String()}, nil
}

func signalGroup(pid int, sig syscall.Signal) error {
	err := syscall.Kill(-pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if err != nil {
		return fmt.Errorf("end the program: %w", err)
	}
	return nil
}

// environment is all that the program gets. top holds a folder for each account that is
// signed in on Linux; with it a program finds the desktop session of the account.
func environment(a Account, top string) []string {
	env := []string{"HOME=" + a.Home, "USER=" + a.Name, "LOGNAME=" + a.Name, "PATH=" + searchPath}
	dir := filepath.Join(top, strconv.FormatUint(uint64(a.UID), 10))
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return env
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != a.UID {
		return env
	}
	return append(env, "XDG_RUNTIME_DIR="+dir, "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(dir, busName))
}

// capped keeps the first maxOutput bytes and takes the rest without an error, so that
// the program ends by itself.
type capped struct {
	buf  bytes.Buffer
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	keep := min(len(p), maxOutput-c.buf.Len())
	c.over = c.over || keep < len(p)
	c.buf.Write(p[:keep])
	return len(p), nil
}
