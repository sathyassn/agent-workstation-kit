package vpn

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The real shell runs nothingLeft, with made-up tools. Without an answer of a tool
// nobody knows that everything is gone.
func TestNothingLeftInTheRealShell(t *testing.T) {
	t.Parallel()
	const lo, own = "1: lo: <UP> mtu 65536", "7: wskit-vpn@NONE: <UP> mtu 1400"
	for name, tc := range map[string]struct {
		on, daemon  bool
		links, open string
		broken      string // the tool that fails
		fails       bool
	}{
		"applied":                       {on: true, daemon: true, links: lo + "\n" + own, open: "wskit-vpn: #1"},
		"undone":                        {links: lo},
		"undone, strongSwan goes on":    {daemon: true, links: lo + "\n8: wskit-vpn2@NONE: <UP>\n9: my-wskit-vpn: <UP>"},
		"the interface is there":        {links: lo + "\n" + own, fails: true},
		"the interface, in other words": {links: "7: wskit-vpn: <UP>", fails: true},
		"the tunnel is there":           {daemon: true, links: lo, open: "wskit-vpn: #1", fails: true},
		"no list of interfaces":         {links: lo, broken: "ip", fails: true},
		"strongSwan does not answer":    {daemon: true, links: lo, broken: "swanctl", fails: true},
	} {
		dir := t.TempDir()
		status := func(on bool) string { return map[bool]string{true: "0", false: "3"}[on] }
		argv := nothingLeft()
		for i, tool := range map[int]struct{ name, text string }{
			4: {"systemctl", "case \"$3\" in " + interfaceUnit + ") exit " + status(tc.on) + ";; " + daemonUnit + ") exit " + status(tc.daemon) + ";; esac; exit 9"},
			7: {"ip", "printf '%s\\n' '" + tc.links + "'"},
			9: {"swanctl", "printf '%s' '" + tc.open + "'"},
		} {
			if tool.name == tc.broken {
				tool.text = "exit 1"
			}
			argv[i] = filepath.Join(dir, tool.name)
			if err := os.WriteFile(argv[i], []byte("#!/bin/sh\n"+tool.text+"\n"), 0o700); err != nil { //nolint:gosec // the test runs it
				t.Fatal(err)
			}
		}
		if err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).Run(); (err != nil) != tc.fails { //nolint:gosec // a fixed line of the package
			t.Errorf("%s: %v, want an error = %t", name, err, tc.fails)
		}
	}
}

// systemd runs ExecStop only after a start that worked, and the others always. So only
// ExecStop may remove the interface.
func TestTheServiceRemovesOnlyItsOwnInterface(t *testing.T) {
	t.Parallel()
	starts := 0
	for line := range strings.Lines(string(interfaceText())) {
		if strings.HasPrefix(line, "ExecStart=") {
			starts++
		}
		if strings.Contains(line, "link delete") && !strings.HasPrefix(line, "ExecStop=") {
			t.Errorf("it can remove an interface of somebody else: %s", line)
		}
	}
	if starts != 1 { // a second one could fail after the first and leave the interface
		t.Errorf("%d commands start the service, want 1", starts)
	}
}

// The real shell runs the lines of restart and runJob, with a made-up systemctl.
func TestConnectionCommandsInTheRealShell(t *testing.T) {
	t.Parallel()
	const restarts, starts = "--no-ask-password restart strongswan.service\n", "--no-ask-password start wskit-vpn-refresh.service\n"
	for name, tc := range map[string]struct {
		argv           []string
		active, change string // how systemctl ends
		want           int
		calls          string
	}{
		"restart, running":           {restart(daemonUnit), "0", "0", 0, restarts},
		"restart, it fails":          {restart(daemonUnit), "0", "1", 1, restarts},
		"restart, stopped":           {restart(daemonUnit), "3", "1", 0, ""},
		"restart, not installed":     {restart(daemonUnit), "4", "1", 0, ""},
		"restart, no answer":         {restart(daemonUnit), "1", "0", 1, ""},
		"job, with the interface":    {runJob(), "0", "0", 0, starts},
		"job, it fails":              {runJob(), "0", "1", 1, starts}, // A42
		"job, without the interface": {runJob(), "3", "0", 0, ""},
		"job, no answer":             {runJob(), "1", "0", 1, ""},
	} {
		dir := t.TempDir()
		tool, note := filepath.Join(dir, "systemctl"), filepath.Join(dir, "calls")
		script := "#!/bin/sh\nif [ \"$1\" = is-active ]; then exit " + tc.active + "; fi\necho \"$@\" >> " + note + "\nexit " + tc.change + "\n"
		if err := os.WriteFile(tool, []byte(script), 0o700); err != nil { //nolint:gosec // the test runs it
			t.Fatal(err)
		}
		tc.argv[4] = tool
		err := exec.CommandContext(t.Context(), tc.argv[0], tc.argv[1:]...).Run() //nolint:gosec // a fixed line of the package
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(note) //nolint:gosec // below the test's own folder
		if code != tc.want || string(data) != tc.calls {
			t.Errorf("%s: status %d, calls %q, want %d, %q", name, code, data, tc.want, tc.calls)
		}
	}
}
