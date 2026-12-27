package linux_test

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// answer is a tool that always writes the same text.
type answer struct {
	res  platform.ExecResult
	err  error
	argv []string
}

func (a *answer) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	a.argv = spec.Argv
	return a.res, a.err
}

func connections(a *answer, proc string) linux.ConnectionReader {
	return linux.ConnectionReader{
		Host: platform.HostReader{Runner: a, CheckTool: func(string) error { return nil }}, ProcRoot: proc,
	}
}

func TestConnectedReadsWhatSSWrites(t *testing.T) {
	t.Parallel()
	inside := func(v4 string) string { // an IPv4 address inside an IPv6 one
		return "[" + netip.AddrFrom16(netip.MustParseAddr(v4).As16()).String() + "]"
	}
	a := &answer{res: platform.ExecResult{Stdout: "" +
		"0      0           192.0.2.1:22          192.0.2.7:50411 users:((\"sshd-session\",pid=812,fd=4),(\"sshd-session\",pid=799,fd=4))\n" +
		"0      36  " + inside("192.0.2.1") + ":22 " + inside("192.0.2.8") + ":50412 users:((\"sshd\",pid=900,fd=3))\n" +
		"0      0   [2001:db8::1%eth0]:22 [2001:db8::2%eth0]:50413\n" +
		"0      0   192.0.2.1%eth0:68 192.0.2.9:67 users:((\"a pid=7 name\",pid=33,fd=3))\n\n"}}
	got, err := connections(a, "").Connected(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, c := range got {
		lines = append(lines, c.Local.String()+" "+c.Remote.String()+" "+strings.Trim(strings.Join(strings.Fields(sprintInts(c.PIDs)), ","), "[]"))
	}
	want := []string{
		"192.0.2.1:22 192.0.2.7:50411 812,799", "192.0.2.1:22 192.0.2.8:50412 900",
		"[2001:db8::1%eth0]:22 [2001:db8::2%eth0]:50413 ", "192.0.2.1:68 192.0.2.9:67 33",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("Connected = %q, want %q", lines, want)
	}
	if a.argv[0] != "/usr/bin/ss" || !slices.Contains(a.argv, "established") {
		t.Errorf("command = %q", a.argv)
	}
}

// Everybody chooses the name of their own program, up to 15 bytes, and ss does not
// quote it. No name may add a process or hide one, or stop the reading.
func TestANameOfAProgramAddsNoProcess(t *testing.T) {
	t.Parallel()
	const ends = "0 0 192.0.2.1:50000 192.0.2.9:443 users:("
	for _, name := range []string{
		"pid=812", ",pid=812", "x\",pid=812,fd=3", "\",pid=812,fd=3)", "\",pid=8,fd=3),(", "users:((\"a\"", "\n0 0 a b users", "a\nb", "\n", "", "),(\"", "a  b",
		"\xff\xfe\xfd", "ééééééé",
	} {
		if len(name) > 15 {
			t.Fatalf("the system never shows %q", name)
		}
		a := &answer{res: platform.ExecResult{Stdout: "" +
			ends + "(\"" + name + "\",pid=33,fd=3),(\"" + name + "\",pid=34,fd=3))\n" + ends + "(\"last\",pid=35,fd=3))\n"}}
		got, err := connections(a, "").Connected(t.Context())
		if err != nil || len(got) != 2 || !slices.Equal(got[0].PIDs, []int{33, 34}) || !slices.Equal(got[1].PIDs, []int{35}) {
			t.Errorf("%q: Connected = %+v, %v, want 33 and 34, then 35", name, got, err)
		}
	}
}

func sprintInts(all []int) string {
	out := make([]string, len(all))
	for i, n := range all {
		out[i] = strconv.Itoa(n)
	}
	return strings.Join(out, " ")
}

func TestConnectedRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	for name, a := range map[string]*answer{
		"no answer":   {err: errors.New("no ss")},
		"a failure":   {res: platform.ExecResult{ExitCode: 1, Stderr: "no"}},
		"cut off":     {res: platform.ExecResult{Stdout: "0 0 192.0.2.1:22\n"}},
		"no port":     {res: platform.ExecResult{Stdout: "0 0 192.0.2.1 192.0.2.7:1\n"}},
		"a bad port":  {res: platform.ExecResult{Stdout: "0 0 192.0.2.1:22 192.0.2.7:ssh\n"}},
		"a bad name":  {res: platform.ExecResult{Stdout: "0 0 host:22 192.0.2.7:1\n"}},
		"a new list":  {res: platform.ExecResult{Stdout: "0 0 192.0.2.1:22 192.0.2.7:1 users:((sshd,812,4))\n"}},
		"half a list": {res: platform.ExecResult{Stdout: "0 0 192.0.2.1:22 192.0.2.7:1 users:((\"sshd\",pid=812,fd=4),(\"ss\n"}},
	} {
		if got, err := connections(a, "").Connected(t.Context()); !errors.Is(err, platform.ErrSocketList) {
			t.Errorf("%s: Connected = %v, %v", name, got, err)
		} else if strings.Contains(err.Error(), "192.0.2") {
			t.Errorf("%s: the error names an address: %v", name, err)
		}
	}
}

// proc writes a folder as /proc is, with one process.
func proc(t *testing.T, status, stat string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{
		"sys/kernel/random/boot_id": "boot-1\n", "812/status": status, "812/stat": stat, "version": "x\n", "acpi/x": "x\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// It ended after the folder was listed.
	if err := os.Mkdir(filepath.Join(dir, "813"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunningReadsTheProcesses(t *testing.T) {
	t.Parallel()
	const (
		status = "Name:\tsshd-session\nUmask:\t0022\nPid:\t812\nPPid:\t799\nUid:\t1000\t0\t0\t0\n"
		stat   = "812 (sshd (x) y) S 799 812 812 0 -1 4194624 1 0 0 0 0 0 0 0 20 0 1 0 4711 1 1"
	)
	got, err := connections(nil, proc(t, status, stat)).Running(t.Context())
	want := platform.RunningProcess{
		ProcessIdentity: platform.ProcessIdentity{BootID: "boot-1", PID: 812, StartTime: "4711"},
		Parent:          799, UID: 0, Name: "sshd-session", Started: 4711,
	}
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("Running = %+v, %v, want %+v", got, err, want)
	}
	for name, bad := range map[string][2]string{
		"no account": {"Name:\ta\nPPid:\t1\n", stat}, "no parent": {"Name:\ta\nUid:\t0\t0\n", stat},
		"a bad account": {"Name:\ta\nPPid:\t1\nUid:\tx\tx\n", stat}, "half an account": {"Name:\ta\nPPid:\t1\nUid:\t0\n", stat},
		"no start time": {status, "812 (a) S 1"},
	} {
		if got, err := connections(nil, proc(t, bad[0], bad[1])).Running(t.Context()); err == nil {
			t.Errorf("%s: Running = %+v", name, got)
		}
	}
	if _, err := connections(nil, t.TempDir()).Running(t.Context()); err == nil {
		t.Error("a machine without a boot number was read")
	}
}

// Everybody can give a program the name of the NoMachine server, and in a container
// also its path. Only the account and the program together prove it.
func TestRunningKnowsTheNoMachineServer(t *testing.T) {
	t.Parallel()
	const (
		stat     = "812 (nx) S 1 812 812 0 -1 4194624 1 0 0 0 0 0 0 0 20 0 1 0 4711 1 1"
		accounts = "root:x:0:0:root:/root:/bin/bash\nnx:x:110:110::/var/NX/nx:/etc/NX/nxserver\nlab:x:1000:1000::/srv/lab:/bin/bash\n"
		server   = "/usr/NX/bin/nxserver.bin"
	)
	for name, tc := range map[string]struct {
		name, uid, program, accounts string
		want                         bool
	}{
		"the server":                      {"nxserver.bin", "110", server, accounts, true},
		"as administrator":                {"nxd", "0", "/usr/NX/bin/nxd", accounts, true},
		"after an update":                 {"nxserver.bin", "110", server + " (deleted)", accounts, true},
		"another program with the name":   {"nxserver.bin", "1000", "/srv/lab/nxserver.bin", accounts, false},
		"another program of the account":  {"nxserver.bin", "110", "/usr/bin/nc", accounts, false},
		"another program beside it":       {"nxserver.bin", "110", "/usr/NX/bin/../../bin/nc", accounts, false},
		"the program started by a person": {"nxnode.bin", "1000", "/usr/NX/bin/nxnode.bin", accounts, false},
		"no account of the server":        {"nxserver.bin", "110", server, "", false},
		"not shown by the system":         {"nxserver.bin", "110", "", accounts, false},
		"another name":                    {"sshd", "0", server, accounts, false},
	} {
		dir := proc(t, "Name:\t"+tc.name+"\nPPid:\t1\nUid:\t"+tc.uid+"\t"+tc.uid+"\t0\t0\n", stat)
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "etc"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "etc", "passwd"), []byte(tc.accounts), 0o600); err != nil {
			t.Fatal(err)
		}
		if tc.program != "" {
			if err := os.Symlink(tc.program, filepath.Join(dir, "812", "exe")); err != nil {
				t.Fatal(err)
			}
		}
		r := connections(nil, dir)
		r.Host.Root = root
		got, err := r.Running(t.Context())
		if err != nil || len(got) != 1 || got[0].NoMachineServer != tc.want {
			t.Errorf("%s: Running = %+v, %v, want NoMachineServer = %t", name, got, err, tc.want)
		}
	}
}
