package asaccount

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const shell = "/bin/sh"

// me is the account that runs the tests. Only an administrator can change to another
// one, and that is tried in a virtual machine.
func me(t *testing.T) Account {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("the tests of this package need an ordinary account")
	}
	return Account{Name: "tester", UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), Home: t.TempDir()} //nolint:gosec // numbers of an account fit
}

// otherAccountEnv names the account for TestRunAsAnotherAccount.
const otherAccountEnv = "WSKIT_TEST_OTHER_ACCOUNT"

// The rights that the program loses cannot be seen when it runs as the account of the
// test, so the other tests here pass without that. This one shows them. It runs only as
// administrator in a virtual machine, on Ubuntu and on macOS: step 10 of the steps for
// the mark stable, see docs/stable-point.md, "Not proven yet".
func TestRunAsAnotherAccount(t *testing.T) {
	name := os.Getenv(otherAccountEnv)
	if name == "" || os.Geteuid() != 0 {
		t.Skip("only an administrator can run a program as another account; set " + otherAccountEnv + " in a virtual machine")
	}
	a, err := Lookup(name)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Run(t.Context(), a, shell, "-c", "id -u; id -g; id -G")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("id -u, id -g and id -G as %s: %q", name, got.Stdout)
	if want := fmt.Sprintf("%d\n%d\n%d\n", a.UID, a.GID, a.GID); string(got.Stdout) != want {
		t.Errorf("the program has the numbers %q, want %q", got.Stdout, want)
	}
}

// It runs as the account of the test, so it says nothing about the rights of the
// program. TestRunAsAnotherAccount does.
func TestRunGivesNothingOfTheCaller(t *testing.T) {
	t.Setenv("WSKIT_TEST_VALUE", "of the caller")
	t.Setenv("XDG_STATE_HOME", "/of/the/caller")
	a := me(t)
	got, err := Run(t.Context(), a, shell, "-c", `echo "$HOME|$USER|$LOGNAME|$PWD|$WSKIT_TEST_VALUE|$XDG_STATE_HOME"; cat; (: </dev/tty) 2>/dev/null && echo terminal; echo "said" >&2; exit 7`)
	if err != nil {
		t.Fatal(err)
	}
	if want := a.Home + "|tester|tester|/||\n"; got.ExitCode != 7 || string(got.Stdout) != want || got.Stderr != "said\n" {
		t.Errorf("Run = %d %q %q, want 7 %q", got.ExitCode, got.Stdout, got.Stderr, want)
	}
}

func TestRunRefuses(t *testing.T) {
	a := me(t)
	for name, tc := range map[string]struct {
		account Account
		argv    []string
		want    error
	}{
		"root":                       {Account{Name: "root", Home: "/root"}, []string{shell, "-c", "true"}, ErrAdministrator},
		"a program that is not here": {a, []string{filepath.Join(a.Home, "none")}, os.ErrNotExist},
		"a long answer":              {a, []string{shell, "-c", "head -c 1100000 /dev/zero"}, ErrTooLong},
	} {
		if _, err := Run(t.Context(), tc.account, tc.argv...); !errors.Is(err, tc.want) {
			t.Errorf("%s: Run = %v, want %v", name, err, tc.want)
		}
	}
	for _, argv := range [][]string{nil, {"sh"}} {
		if _, err := Run(t.Context(), a, argv...); !errors.Is(err, ErrNoPath) {
			t.Errorf("Run(%v) = %v, want %v", argv, err, ErrNoPath)
		}
	}
	// An ordinary account cannot become another one, and nothing runs as itself instead.
	other := a
	other.UID++
	if got, err := Run(t.Context(), other, shell, "-c", "echo ran"); !errors.Is(err, os.ErrPermission) || len(got.Stdout) > 0 {
		t.Errorf("as another account Run = %q, %v", got.Stdout, err)
	}
}

// The time limit also ends what the program started, and what ignores the first signal.
func TestRunEndsEverythingAtTheLimit(t *testing.T) {
	a := me(t)
	file := filepath.Join(a.Home, "pid")
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Run(ctx, a, shell, "-c", `trap '' TERM; (trap '' TERM; exec sleep 60) & echo $! >`+file+`.new; mv `+file+`.new `+file+`; wait; sleep 60`)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 20*time.Second {
		t.Fatalf("Run = %v after %v", err, time.Since(start))
	}
	text, err := os.ReadFile(file) //nolint:gosec // the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("the program %d that it started still runs", pid)
}

func TestFromUser(t *testing.T) {
	t.Parallel()
	got, err := fromUser(&user.User{Username: "agent", Uid: "1001", Gid: "1002", HomeDir: "/srv/agent/"})
	if want := (Account{Name: "agent", UID: 1001, GID: 1002, Home: "/srv/agent"}); err != nil || got != want {
		t.Errorf("fromUser = %+v, %v, want %+v", got, err, want)
	}
	for name, u := range map[string]*user.User{
		"root":             {Username: "root", Uid: "0", Gid: "0", HomeDir: "/root"},
		"root by a number": {Username: "toor", Uid: "00", Gid: "0", HomeDir: "/root"},
		"no home":          {Username: "agent", Uid: "1001", Gid: "1002"},
		"home is /":        {Username: "agent", Uid: "1001", Gid: "1002", HomeDir: "/"},
		"no number":        {Username: "agent", Uid: "-2", Gid: "1002", HomeDir: "/srv/agent"},
		"no group":         {Username: "agent", Uid: "1001", Gid: "x", HomeDir: "/srv/agent"},
	} {
		if got, err := fromUser(u); err == nil {
			t.Errorf("%s: fromUser = %+v", name, got)
		}
	}
	if _, err := Lookup("no-such-account-here"); err == nil {
		t.Error("Lookup found an account that is not there")
	}
}

func TestEnvironmentNamesTheSession(t *testing.T) {
	a := me(t)
	top := t.TempDir()
	dir := filepath.Join(top, strconv.Itoa(os.Geteuid()))
	session := "XDG_RUNTIME_DIR=" + dir
	if env := environment(a, top); slices.Contains(env, session) || len(env) != 4 {
		t.Errorf("without a session: %q", env)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if env := environment(a, top); !slices.Contains(env, session) || !slices.Contains(env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+dir+"/bus") {
		t.Errorf("with a session: %q", env)
	}
	other := a
	other.UID++
	if err := os.Mkdir(filepath.Join(top, strconv.Itoa(int(other.UID))), 0o700); err != nil {
		t.Fatal(err)
	}
	if env := environment(other, top); len(env) != 4 {
		t.Errorf("the folder of somebody else: %q", env)
	}
}
