package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/orcaseat"
)

// fixture is a home folder and a source build beside a fake installer.
type fixture struct {
	home, source string
	e            env
}

func newFixture(t *testing.T, homeName string) fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := filepath.Join(root, homeName)
	bin := filepath.Join(root, "kit-bin")
	for _, dir := range []string{root, h, bin} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // test temp dir needs the install mode
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // test temp dir needs the install mode
			t.Fatal(err)
		}
	}
	src := filepath.Join(bin, orcaseat.Name)
	if err := os.WriteFile(src, []byte("build\x00"+orcaseat.Marker), 0o755); err != nil { //nolint:gosec // test temp file is an executable build
		t.Fatal(err)
	}
	return fixture{home: h, source: src, e: env{
		goos: "linux",
		uid:  os.Getuid(),
		home: func(int) (string, error) { return h, nil },
		executable: func() (string, error) {
			return filepath.Join(bin, prog), nil
		},
	}}
}

func call(t *testing.T, e env, args ...string) (contract.ExitCode, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, e, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestInstallCommandLifecycle(t *testing.T) {
	f := newFixture(t, "home")
	steps := []struct {
		args   []string
		code   contract.ExitCode
		prefix string
	}{
		{[]string{"verify"}, contract.ExitFailed, "FAIL\t"},
		{[]string{"plan"}, contract.ExitDone, "INFO\t"},
		{[]string{"apply"}, contract.ExitDone, "PASS\tinstalled"},
		{[]string{"verify"}, contract.ExitDone, "PASS\t"},
		{[]string{"verify", "--source", "SRC"}, contract.ExitDone, "PASS\t"},
		{[]string{"revert"}, contract.ExitDone, "PASS\tremoved"},
		{[]string{"revert"}, contract.ExitDone, "INFO\tunchanged"},
	}
	for _, s := range steps {
		args := make([]string, len(s.args))
		for i, a := range s.args {
			if a == "SRC" {
				a = f.source
			}
			args[i] = a
		}
		code, out, errOut := call(t, f.e, args...)
		if code != s.code || !strings.HasPrefix(out, s.prefix) || errOut != "" {
			t.Fatalf("%q: code %d out %q err %q", args, code, out, errOut)
		}
		if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
			t.Fatalf("%q: output is not one line: %q", args, out)
		}
	}
}

func TestInstallCommandRefusesForeignFile(t *testing.T) {
	f := newFixture(t, "home")
	dest := orcaseat.Destination(f.home)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil { //nolint:gosec // test temp dir
		t.Fatal(err)
	}
	foreign := []byte("#!/bin/sh\necho mine\n")
	if err := os.WriteFile(dest, foreign, 0o755); err != nil { //nolint:gosec // test temp file is an executable
		t.Fatal(err)
	}
	for _, action := range []string{"plan", "apply", "verify", "revert"} {
		code, out, _ := call(t, f.e, action)
		if code != contract.ExitFailed || !strings.HasPrefix(out, "FAIL\t") {
			t.Errorf("%s: code %d out %q", action, code, out)
		}
	}
	if data, err := os.ReadFile(dest); err != nil || !bytes.Equal(data, foreign) { //nolint:gosec // test temp file
		t.Fatalf("foreign file changed: %q, %v", data, err)
	}
}

func TestInstallCommandEscapesPathsInRecords(t *testing.T) {
	f := newFixture(t, "home\nPASS\tforged")
	code, out, _ := call(t, f.e, "plan")
	if code != contract.ExitDone {
		t.Fatalf("code %d out %q", code, out)
	}
	if strings.Count(out, "\n") != 1 || strings.Count(out, "\t") != 1 || !strings.Contains(out, `home\nPASS\tforged`) {
		t.Fatalf("record not escaped: %q", out)
	}
}

func TestInstallCommandFailures(t *testing.T) {
	f := newFixture(t, "home")

	noMarker := filepath.Join(filepath.Dir(f.source), "plain")
	if err := os.WriteFile(noMarker, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // test temp file is an executable
		t.Fatal(err)
	}
	other := f.e
	other.goos = "windows"
	noHome := f.e
	noHome.home = func(int) (string, error) { return "", errors.New("no such account") }

	cases := []struct {
		name string
		e    env
		args []string
		want string
	}{
		{"missing source", f.e, []string{"apply", "--source", filepath.Join(f.home, "absent")}, "read source build"},
		{"source without marker", f.e, []string{"apply", "--source", noMarker}, "managed marker"},
		{"unsupported OS", other, []string{"plan"}, "Linux and macOS only"},
		{"no account home", noHome, []string{"verify"}, "no such account"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, _ := call(t, tc.e, tc.args...)
			if code != contract.ExitFailed || !strings.HasPrefix(out, "FAIL\t") || !strings.Contains(out, tc.want) {
				t.Fatalf("code %d out %q", code, out)
			}
			if _, err := os.Lstat(orcaseat.Destination(f.home)); err == nil {
				t.Fatal("a failure wrote the destination")
			}
		})
	}
}

func TestInstallCommandUsage(t *testing.T) {
	f := newFixture(t, "home")
	for _, args := range [][]string{nil, {"install"}, {"apply", "extra"}, {"apply", "--source"},
		{"apply", "--source", ""}, {"apply", "--src", "x"}, {"--source", "x", "apply"}} {
		code, out, errOut := call(t, f.e, args...)
		if code != contract.ExitRefused || out != "" || !strings.HasPrefix(errOut, "usage: ") {
			t.Errorf("%q: code %d out %q err %q", args, code, out, errOut)
		}
	}
}
