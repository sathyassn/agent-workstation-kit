package orcaseat_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/orcaseat"
)

func TestCleanEnvDropsInjectionAndRemoteVariables(t *testing.T) {
	in := []string{
		"HOME=/home/agent", "LANG=C.UTF-8", "TERM=xterm", "ORCA_SESSION_ID=abc",
		"ORCA_PAIRING_CODE=pair", "ORCA_ENVIRONMENT=remote", "ORCA_CLI_COMMAND=/tmp/evil",
		"LD_PRELOAD=/tmp/x.so", "LD_LIBRARY_PATH=/tmp", "LD_AUDIT=/tmp/a.so",
		"DYLD_INSERT_LIBRARIES=/tmp/x.dylib", "DYLD_LIBRARY_PATH=/tmp",
		"BASH_ENV=/tmp/rc", "ENV=/tmp/rc", "BASH_FUNC_orca%%=() { :; }", "SHELLOPTS=xtrace",
		"BASHOPTS=x", "PS4=$(id)", "IFS=x", "CDPATH=/tmp", "GLOBIGNORE=*",
		"NODE_OPTIONS=--require /tmp/x.js", "NODE_PATH=/tmp", "NODE_EXTRA_CA_CERTS=/tmp/ca",
		"ELECTRON_RUN_AS_NODE=1", "ELECTRON_ENABLE_LOGGING=1",
		"PYTHONPATH=/tmp", "PYTHONSTARTUP=/tmp/s.py",
		"APPDIR=/tmp", "APPIMAGE=/tmp/x", "ARGV0=x", "OWD=/tmp",
		"PERL5LIB=/tmp", "PERL5OPT=-x", "PERLLIB=/tmp", "RUBYOPT=-r/tmp/x", "RUBYLIB=/tmp",
		"PATH=/usr/bin::.:bin:/bin:",
		"NOEQUALS",
	}
	got := orcaseat.CleanEnv(in)
	want := []string{"HOME=/home/agent", "LANG=C.UTF-8", "TERM=xterm", "ORCA_SESSION_ID=abc", "PATH=/usr/bin:/bin"}
	if !slices.Equal(got, want) {
		t.Fatalf("CleanEnv =\n%q\nwant\n%q", got, want)
	}
}

func TestCleanEnvPathFallback(t *testing.T) {
	for _, in := range [][]string{nil, {"PATH="}, {"PATH=.:bin::"}} {
		got := orcaseat.CleanEnv(in)
		if len(got) != 1 || got[0] != "PATH=/usr/bin:/bin" {
			t.Errorf("CleanEnv(%q) = %q, want the fallback PATH only", in, got)
		}
	}
}

func TestCleanEnvKeepsValuesLiterally(t *testing.T) {
	got := orcaseat.CleanEnv([]string{"MSG=a=b; $(x)", "PATH=/bin"})
	if !slices.Contains(got, "MSG=a=b; $(x)") {
		t.Fatalf("value changed: %q", got)
	}
	for _, kv := range got {
		if strings.HasPrefix(kv, "PATH=") && kv != "PATH=/bin" {
			t.Fatalf("PATH changed: %q", kv)
		}
	}
}
