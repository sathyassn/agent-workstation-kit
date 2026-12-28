package darwin_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

// answer is a tool that always writes the same text.
type answer struct {
	res platform.ExecResult
	err error
}

func (a answer) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return a.res, a.err
}

func connected(t *testing.T, a answer) ([]platform.NetworkConnection, error) {
	t.Helper()
	return darwin.ConnectionReader{Host: platform.HostReader{Runner: a, CheckTool: func(string) error { return nil }}}.Connected(t.Context())
}

func TestConnectedReadsWhatLsofWrites(t *testing.T) {
	t.Parallel()
	got, err := connected(t, answer{res: platform.ExecResult{Stdout: "" +
		"p799\nf4\nn192.0.2.1:22->192.0.2.7:50411\nf5\nn192.0.2.1:22->192.0.2.7:50411\n" +
		"p812\nf4\nn192.0.2.1:22->192.0.2.7:50411\n" +
		"p900\nf3\nn[2001:db8::1]:22->[2001:db8::2]:50412\n"}})
	if err != nil || len(got) != 2 {
		t.Fatalf("Connected = %+v, %v", got, err)
	}
	if c := got[0]; c.Local.String() != "192.0.2.1:22" || c.Remote.String() != "192.0.2.7:50411" ||
		!slices.Contains(c.PIDs, 799) || !slices.Contains(c.PIDs, 812) || slices.Contains(c.PIDs, 900) {
		t.Errorf("the first connection = %+v", c)
	}
	if c := got[1]; c.Local.String() != "[2001:db8::1]:22" || !slices.Equal(c.PIDs, []int{900}) {
		t.Errorf("the second connection = %+v", c)
	}
	if got, err := connected(t, answer{res: platform.ExecResult{ExitCode: 1}}); err != nil || len(got) != 0 {
		t.Errorf("a Mac without a connection: %+v, %v", got, err)
	}
}

func TestConnectedRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	for name, a := range map[string]answer{
		"no answer":   {err: errors.New("no lsof")},
		"a failure":   {res: platform.ExecResult{ExitCode: 1, Stderr: "lsof: no access"}},
		"half a list": {res: platform.ExecResult{ExitCode: 1, Stdout: "p1\n"}},
		"one end":     {res: platform.ExecResult{Stdout: "p1\nf4\nn192.0.2.1:22\n"}},
		"no process":  {res: platform.ExecResult{Stdout: "n192.0.2.1:22->192.0.2.7:1\n"}},
		"a bad end":   {res: platform.ExecResult{Stdout: "p1\nn192.0.2.1:22->host:1\n"}},
		"a bad start": {res: platform.ExecResult{Stdout: "p1\nnhost:22->192.0.2.1:1\n"}},
		"a bad pid":   {res: platform.ExecResult{Stdout: "px\n"}},
	} {
		if got, err := connected(t, a); !errors.Is(err, platform.ErrSocketList) {
			t.Errorf("%s: Connected = %v, %v", name, got, err)
		} else if strings.Contains(err.Error(), "192.0.2") {
			t.Errorf("%s: the error names an address: %v", name, err)
		}
	}
}
