package browsertunnel_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

func answers(res platform.ExecResult, err error) *platformtest.Runner {
	return platformtest.NewRunner(func([]string) (platform.ExecResult, error) { return res, err })
}

func TestSystemdStartsOneBoundedUnit(t *testing.T) {
	t.Parallel()
	r := answers(platform.ExecResult{}, nil)
	s := browsertunnel.Systemd{Runner: r, Command: []string{"/opt/wskit", "tunnel", "run-job"}, Env: []string{"XDG_RUNTIME_DIR=/run/user/1000"}}
	spec := browsertunnel.SupervisorSpec{JobName: s.JobName(8400), Timeout: 90 * time.Second, RecordFile: "/run/r.json"}
	if err := s.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	argv := r.Calls()[0]
	split := slices.Index(argv, "--")
	if argv[0] != "/usr/bin/systemd-run" || split < 0 || strings.Join(argv[split+1:], " ") != "/opt/wskit tunnel run-job /run/r.json" {
		t.Fatalf("systemd got %q", argv)
	}
	for _, want := range []string{"--user", "--collect", "--unit=wskit-tunnel-8400", "--property=RuntimeMaxSec=90", "--property=KillMode=control-group", "--property=Restart=no"} {
		if !slices.Contains(argv[:split], want) {
			t.Errorf("systemd did not get %s: %q", want, argv)
		}
	}
	if got := r.Envs()[0]; !slices.Equal(got, s.Env) {
		t.Errorf("systemd-run got the variables %q", got)
	}
	s.Runner = answers(platform.ExecResult{ExitCode: 1, Stderr: "Failed to connect to bus\n"}, nil)
	if err := s.Start(t.Context(), spec); !errors.Is(err, browsertunnel.ErrServiceManager) || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Errorf("a failed start: %v", err)
	}
}

// Only a unit that systemd calls ended counts as ended.
func TestSystemdStopsAndAsks(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stop, show platform.ExecResult
		alive      bool
		askFails   bool
		stopFails  bool
	}{
		"stopped":          {show: platform.ExecResult{Stdout: "inactive\n"}},
		"failed at an end": {show: platform.ExecResult{Stdout: "failed\n"}},
		"not there":        {stop: platform.ExecResult{ExitCode: 5}, show: platform.ExecResult{Stdout: "inactive\n"}},
		"still there":      {show: platform.ExecResult{Stdout: "deactivating\n"}, alive: true, stopFails: true},
		"not stopped":      {stop: platform.ExecResult{ExitCode: 1}, show: platform.ExecResult{Stdout: "active\n"}, alive: true, stopFails: true},
		"another word":     {show: platform.ExecResult{Stdout: "resting\n"}, askFails: true, stopFails: true},
		"no answer":        {show: platform.ExecResult{ExitCode: 1}, askFails: true, stopFails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
				if argv[0] != "/usr/bin/systemctl" || argv[1] != "--user" || argv[len(argv)-1] != "wskit-tunnel-8400.service" {
					t.Errorf("it ran %q", argv)
				}
				if argv[2] == "stop" {
					return tc.stop, nil
				}
				return tc.show, nil
			})
			s := browsertunnel.Systemd{Runner: r}
			if alive, err := s.Alive(t.Context(), s.JobName(8400)); alive != tc.alive || (err != nil) != tc.askFails {
				t.Errorf("alive = %t, %v", alive, err)
			}
			if err := s.Stop(t.Context(), s.JobName(8400)); (err != nil) != tc.stopFails {
				t.Errorf("stop: %v", err)
			}
		})
	}
	s := browsertunnel.Systemd{Runner: answers(platform.ExecResult{}, errRepair)}
	if err := s.Stop(t.Context(), "x"); !errors.Is(err, errRepair) {
		t.Errorf("a systemctl that does not start: %v", err)
	}
}

func TestLaunchdHoldsTheJobOutsideTheAgents(t *testing.T) {
	t.Parallel()
	const uid = 501
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	l := browsertunnel.Launchd{UID: uid, Command: []string{"/opt/ws & kit", "tunnel", "run-job"}, Dir: dir, StopWait: 50 * time.Millisecond, Poll: time.Millisecond}
	name := l.JobName(8400)
	fake := platformtest.NewUserLaunchctl(uid, name)
	l.Runner = fake
	alive := func(want bool) {
		t.Helper()
		if got, err := l.Alive(t.Context(), name); err != nil || got != want {
			t.Errorf("alive = %t, %v, want %t", got, err, want)
		}
	}
	alive(false)
	if err := l.Stop(t.Context(), name); err != nil {
		t.Errorf("stop without a job: %v", err)
	}
	spec := browsertunnel.SupervisorSpec{JobName: name, RecordFile: filepath.Join(dir, "tunnel-8400.json")}
	if err := l.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	definition := filepath.Join(dir, name+".plist")
	arguments, _, path := fake.Running()
	if path != definition || !slices.Equal(arguments, append(slices.Clone(l.Command), spec.RecordFile)) {
		t.Errorf("launchd runs %q from %s", arguments, path)
	}
	data, err := os.ReadFile(definition) //nolint:gosec // a file of this test
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<key>KeepAlive</key><false/>", "<key>AbandonProcessGroup</key><false/>", "<string>/opt/ws &amp; kit</string>"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the definition does not hold %s:\n%s", want, data)
		}
	}
	if info, err := os.Stat(definition); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("rights of the definition: %v, %v", info, err)
	}
	alive(true)
	fake.Crash() // the program has ended, and launchd still knows the job
	alive(true)
	if err := l.Stop(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	alive(false)
	if exists(definition) {
		t.Error("the definition stays")
	}
	fake.SetSignedOut(true)
	if err := l.Start(t.Context(), spec); err == nil {
		t.Error("a start without a desktop session is no error")
	}
}

// launchd can cut a text at a line break, and then it would run something else. So a job
// with one never starts.
func TestLaunchdGetsNoTextOfSeveralLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := browsertunnel.Launchd{UID: 501, Command: []string{"/opt/ws\nkit", "tunnel", "run-job"}, Dir: dir}
	name := l.JobName(8400)
	fake := platformtest.NewUserLaunchctl(l.UID, name)
	l.Runner = fake
	err := l.Start(t.Context(), browsertunnel.SupervisorSpec{JobName: name, RecordFile: filepath.Join(dir, "tunnel-8400.json")})
	if !errors.Is(err, darwin.ErrPlistText) {
		t.Errorf("a program with a line break: %v, want ErrPlistText", err)
	}
	if arguments, _, _ := fake.Running(); arguments != nil {
		t.Errorf("launchd runs %q", arguments)
	}
	if exists(filepath.Join(dir, name+".plist")) {
		t.Error("a definition was written")
	}
}

const (
	procHead    = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	procLocal   = "0100007F:20D0"
	procLocal6  = "00000000000000000000000001000000:20D0"
	procNobody  = "00000000:0000"
	procNobody6 = "00000000000000000000000000000000:0000"

	listens, isOver, isOpen = "0A", "06", "01"
)

// procLine is one line of /proc/net/tcp.
func procLine(local, remote, state, inode string) string {
	return "   0: " + local + " " + remote + " " + state + " 00000000:00000000 00:00000000 00000000  1000        0 " + inode + " 1\n"
}

// macTools are lsof and netstat with one answer.
func macTools(res platform.ExecResult, err error) browsertunnel.MacProbe {
	return browsertunnel.MacProbe{Host: platform.HostReader{Runner: answers(res, err), CheckTool: func(string) error { return nil }}}
}

// Both systems say where ssh listens. An empty answer is certain.
func TestListenerProbes(t *testing.T) {
	t.Parallel()
	const (
		every   = "00000000:20D0"
		another = "0100007F:20D1"
		// Every process has files that are no sockets.
		files = "p42\nfcwd\nn/\nf0\nn/dev/null\n"
	)
	line := func(address, state, inode string) string { return procLine(address, procNobody, state, inode) }
	for name, tc := range map[string]struct {
		lsof      string
		tcp, tcp6 string
		want      []string
		fail      bool
	}{
		"here": {lsof: files + "f3\nPTCP\nn127.0.0.1:8400\nTST=LISTEN\nTQR=0\n", tcp: line(procLocal, listens, "111"), want: []string{"127.0.0.1:8400"}},
		"on both addresses": {
			lsof: files + "f3\nPTCP\nn127.0.0.1:8400\nTST=LISTEN\nf4\nPTCP\nn[::1]:8400\nTST=LISTEN\n",
			tcp:  line(procLocal, listens, "111"), tcp6: procLine(procLocal6, procNobody6, listens, "112"), want: []string{"127.0.0.1:8400", "[::1]:8400"},
		},
		"nowhere":           {lsof: files},
		"for everybody":     {lsof: files + "f3\nPTCP\nTST=LISTEN\nn*:8400\n", tcp: line(every, listens, "111"), want: []string{"*:8400", "0.0.0.0:8400"}},
		"on another port":   {lsof: files + "f3\nPTCP\nn127.0.0.1:8401\nTST=LISTEN\n", tcp: line(another, listens, "111"), want: []string{"127.0.0.1:8401"}},
		"another program":   {lsof: files, tcp: line(procLocal, listens, "222")},
		"only connected":    {lsof: files + "f3\nPTCP\nn127.0.0.1:8400->127.0.0.1:50000\nTST=ESTABLISHED\n", tcp: line(procLocal, isOpen, "111")},
		"an address is cut": {lsof: files + "f3\nPTCP\nTST=LISTEN\n", tcp: "   0: " + procLocal + "\n", fail: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, dir := range []string{"42/fd", "42/net"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			err := errors.Join(
				os.Symlink("socket:[111]", filepath.Join(root, "42/fd/3")),
				os.Symlink("socket:[112]", filepath.Join(root, "42/fd/4")),
				os.Symlink("/dev/null", filepath.Join(root, "42/fd/0")),
				os.WriteFile(filepath.Join(root, "42/net/tcp"), []byte(procHead+tc.tcp), 0o600),
			)
			if tc.tcp6 != "" {
				err = errors.Join(err, os.WriteFile(filepath.Join(root, "42/net/tcp6"), []byte(procHead+tc.tcp6), 0o600))
			}
			if err != nil {
				t.Fatal(err)
			}
			for system, p := range map[string]browsertunnel.SocketProbe{
				"lsof": macTools(platform.ExecResult{Stdout: tc.lsof}, nil), "proc": browsertunnel.ProcProbe{Root: root},
			} {
				got, err := p.Listeners(t.Context(), 42)
				if tc.fail {
					if !errors.Is(err, browsertunnel.ErrListeners) {
						t.Errorf("%s: %q, %v, want ErrListeners", system, got, err)
					}
					continue
				}
				// Each system has its own word for all addresses.
				want := tc.want
				if name == "for everybody" {
					want = tc.want[:1]
					if system == "proc" {
						want = tc.want[1:]
					}
				}
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("%s: %q, %v, want %q", system, got, err, want)
				}
			}
		})
	}
}

// An answer that is not a whole list of files says nothing about the port.
func TestAnUnclearListenerCheckIsAnError(t *testing.T) {
	t.Parallel()
	const good = "p42\nf0\nn/dev/null\nf3\nPTCP\nn127.0.0.1:8400\nTST=LISTEN\n"
	for name, tc := range map[string]struct {
		res platform.ExecResult
		err error
	}{
		"status 1 without a word":  {res: platform.ExecResult{ExitCode: 1}},
		"status 1 with a list":     {res: platform.ExecResult{ExitCode: 1, Stdout: good}},
		"no word":                  {},
		"a warning alone":          {res: platform.ExecResult{Stderr: "lsof: WARNING: can't stat()\n"}},
		"lsof does not start":      {err: errRepair},
		"another process":          {res: platform.ExecResult{Stdout: strings.Replace(good, "p42", "p43", 1)}},
		"a process without files":  {res: platform.ExecResult{Stdout: "p42\n"}},
		"only its folders":         {res: platform.ExecResult{Stdout: "p42\nfcwd\nn/\n"}},
		"a file without a process": {res: platform.ExecResult{Stdout: "f0\nn/dev/null\n"}},
		"a line without a file":    {res: platform.ExecResult{Stdout: "p42\nn127.0.0.1:8400\n"}},
		"a port without its state": {res: platform.ExecResult{Stdout: "p42\nf3\nPTCP\nn127.0.0.1:8400\n"}},
	} {
		if got, err := macTools(tc.res, tc.err).Listeners(t.Context(), 42); !errors.Is(err, browsertunnel.ErrListeners) || len(got) != 0 {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if _, err := (browsertunnel.ProcProbe{Root: t.TempDir()}).Listeners(t.Context(), 42); !errors.Is(err, browsertunnel.ErrListeners) {
		t.Errorf("a process that /proc does not show: %v", err)
	}
}

// The table of this machine says who connected to the port and whether that is over.
func TestConnectionsToThePort(t *testing.T) {
	t.Parallel()
	const (
		head   = "Active Internet connections (including servers)\nProto Recv-Q Send-Q  Local Address          Foreign Address        (state)    \n"
		port   = "tcp4       0      0  127.0.0.1.8400         *.*                    LISTEN     \n"
		client = "0100007F:C350" // port 50000
		other  = "0100007F:20D1"
	)
	mac := func(local, remote, state string) string {
		return "tcp4       0      0  " + local + "         " + remote + "        " + state + "\n"
	}
	open := procLine(procLocal, procNobody, listens, "111")
	peer := func(live bool) []browsertunnel.Connection {
		return []browsertunnel.Connection{{Peer: "127.0.0.1:50000", Live: live}}
	}
	for name, tc := range map[string]struct {
		mac, tcp, tcp6 string
		want           []browsertunnel.Connection
		fail           bool
	}{
		"nobody": {mac: port, tcp: open},
		"both ends are open": {
			mac:  port + mac("127.0.0.1.8400", "127.0.0.1.50000", "ESTABLISHED") + mac("127.0.0.1.50000", "127.0.0.1.8400", "ESTABLISHED"),
			tcp:  open + procLine(procLocal, client, isOpen, "112") + procLine(client, procLocal, isOpen, "113"),
			want: append(peer(true), peer(true)...),
		},
		"the end of ssh is over":         {mac: port + mac("127.0.0.1.8400", "127.0.0.1.50000", "TIME_WAIT"), tcp: open + procLine(procLocal, client, isOver, "0"), want: peer(false)},
		"the end of the browser is over": {mac: port + mac("127.0.0.1.50000", "127.0.0.1.8400", "TIME_WAIT"), tcp: open + procLine(client, procLocal, isOver, "0"), want: peer(false)},
		"one end closes":                 {mac: port + mac("127.0.0.1.8400", "127.0.0.1.50000", "CLOSE_WAIT"), tcp: open + procLine(procLocal, client, "08", "112"), want: peer(true)},
		"a state that nobody knows":      {mac: port + mac("127.0.0.1.8400", "127.0.0.1.50000", "NEW_STATE"), tcp: open + procLine(procLocal, client, "0F", "112"), want: peer(true)},
		"nothing has come together":      {mac: port + mac("127.0.0.1.50000", "127.0.0.1.8400", "SYN_SENT"), tcp: open + procLine(client, procLocal, "02", "112")},
		"another port":                   {mac: port + mac("127.0.0.1.8401", "127.0.0.1.50000", "TIME_WAIT"), tcp: open + procLine(other, client, isOver, "0")},
		"with IPv6": {
			mac:  "tcp6       0      0  ::1.8400               *.*                    LISTEN     \n" + mac("::1.8400", "::1.50000", "TIME_WAIT"),
			tcp6: procLine(procLocal6, procNobody6, listens, "111") + procLine(procLocal6, "00000000000000000000000001000000:C350", isOver, "0"),
			want: []browsertunnel.Connection{{Peer: "[::1]:50000"}},
		},
		// ssh listens there, so a table without this line was not read right.
		"the port itself is missing": {mac: mac("127.0.0.1.8400", "127.0.0.1.50000", "TIME_WAIT"), tcp: procLine(procLocal, client, isOver, "0"), fail: true},
		"nothing":                    {fail: true},
		"a line is cut":              {mac: port + "tcp4       0      0  127.0.0.1.8400\n", tcp: open + "   1: " + procLocal + "\n", fail: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			err := errors.Join(os.Mkdir(filepath.Join(root, "net"), 0o700), os.WriteFile(filepath.Join(root, "net/tcp"), []byte(procHead+tc.tcp), 0o600))
			if tc.tcp6 != "" {
				err = errors.Join(err, os.WriteFile(filepath.Join(root, "net/tcp6"), []byte(procHead+tc.tcp6), 0o600))
			}
			if err != nil {
				t.Fatal(err)
			}
			for system, p := range map[string]browsertunnel.SocketProbe{
				"netstat": macTools(platform.ExecResult{Stdout: head + tc.mac}, nil), "proc": browsertunnel.ProcProbe{Root: root},
			} {
				got, err := p.Connections(t.Context(), 8400)
				if !slices.Equal(got, tc.want) || errors.Is(err, browsertunnel.ErrListeners) != tc.fail || (err != nil) != tc.fail {
					t.Errorf("%s: %+v, %v, want %+v and an error: %t", system, got, err, tc.want, tc.fail)
				}
			}
		})
	}
	refused := platform.ExecResult{ExitCode: 1, Stderr: "netstat: sysctl: net.inet.tcp.pcblist_n: Operation not permitted\n"}
	if _, err := macTools(refused, nil).Connections(t.Context(), 8400); !errors.Is(err, browsertunnel.ErrListeners) || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Errorf("a system that refuses netstat: %v", err)
	}
	if _, err := (browsertunnel.ProcProbe{Root: t.TempDir()}).Connections(t.Context(), 8400); !errors.Is(err, browsertunnel.ErrListeners) {
		t.Errorf("a system without /proc: %v", err)
	}
}

// The real tools of this system find the ports of this test, and a connection to one of
// them. It runs alone, because other tests open ports in the same process.
func TestTheRealProbeFindsAPort(t *testing.T) { //nolint:paralleltest // see above
	var probe browsertunnel.SocketProbe = browsertunnel.ProcProbe{}
	if runtime.GOOS == "darwin" {
		probe = browsertunnel.MacProbe{}
	}
	if at, err := probe.Listeners(t.Context(), os.Getpid()); err != nil || len(at) != 0 {
		t.Errorf("before this program listens: %q, %v", at, err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	want := []string{ln.Addr().String()}
	if six, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp6", "[::1]:0"); err == nil {
		defer func() { _ = six.Close() }()
		want = append(want, six.Addr().String())
	}
	at, err := probe.Listeners(t.Context(), os.Getpid())
	slices.Sort(at)
	slices.Sort(want)
	if err != nil || !slices.Equal(at, want) {
		t.Errorf("this program listens on %q, and the system says %q, %v", want, at, err)
	}

	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("the port is %T", ln.Addr())
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp4", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	there, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	peer := conn.LocalAddr().String()
	found, err := probe.Connections(t.Context(), addr.Port)
	if err != nil && runtime.GOOS == "darwin" {
		_ = errors.Join(conn.Close(), there.Close())
		t.Skipf("netstat gives no list here, as in a sandbox: %v", err)
	}
	if err != nil || !slices.Contains(found, browsertunnel.Connection{Peer: peer, Live: true}) {
		t.Errorf("the open connection of %s: %+v, %v", peer, found, err)
	}
	if err := errors.Join(conn.Close(), there.Close()); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if found, err = probe.Connections(t.Context(), addr.Port); err == nil && !slices.Contains(found, browsertunnel.Connection{Peer: peer, Live: true}) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Closing both ends of a loopback TCP pair can leave one or two ended entries
	// (TIME_WAIT/CLOSED) for the same peer.
	ended := browsertunnel.Connection{Peer: peer}
	allEnded := len(found) > 0 && !slices.ContainsFunc(found, func(c browsertunnel.Connection) bool { return c != ended })
	if err != nil || !allEnded {
		t.Errorf("the connection of %s that is over: %+v, %v", peer, found, err)
	}
}

// A forward of the person's own settings would open together with the tunnel.
func TestSettingsWithAnotherForwardAreRefused(t *testing.T) {
	t.Parallel()
	const (
		first  = "localforward [127.0.0.1]:8400 [localhost]:8400\n"
		second = "localforward [::1]:8400 [localhost]:8400\n"
		own    = first + second
	)
	f := browsertunnel.Forward{Listen: []string{"127.0.0.1", "::1"}, Target: "localhost", Port: 8400}
	for settings, ok := range map[string]bool{
		"user agent\ngatewayports no\nforwardagent no\ntunnel false\n" + own: true,
		second + first: true,
		first:          false,
		second:         false,
		own + first:    false,
		"":             false,
		own + "localforward [0:0:0:0]:80 [db]:80\n": false,
		own + own: false,
		own + "remoteforward 9000 [127.0.0.1]:22\n":              false,
		own + "dynamicforward 1080\n":                            false,
		own + "gatewayports yes\n":                               false,
		own + "permitlocalcommand yes\n":                         false,
		own + "forwardagent yes\n":                               false,
		own + "controlmaster auto\n":                             false,
		"localforward 8400 [localhost]:8400\n" + own:             false,
		"localforward [127.0.0.1]:8400 [intranet]:80\n" + second: false,
	} {
		if err := browsertunnel.CheckOnlyForward(settings, f); (err == nil) != ok || (err != nil && !errors.Is(err, browsertunnel.ErrOtherForwards)) {
			t.Errorf("%q: %v", settings, err)
		}
	}
}

// The real ssh understands the options of the tunnel, and shows a forward from the
// settings of a person. It connects to nothing.
func TestTheRealSSHShowsAForwardOfThePerson(t *testing.T) {
	t.Parallel()
	f := browsertunnel.Forward{Listen: []string{"127.0.0.1", "::1"}, Target: "localhost", Port: 8400}
	args, err := browsertunnel.BuildSSHArgs(f, "lab", filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "config")
	for text, ok := range map[string]bool{
		"Host lab\n  HostName lab.example.test\n  GatewayPorts yes\n  ForwardAgent yes\n  ControlMaster auto\n  ControlPath /tmp/x\n": true,
		"Host lab\n  LocalForward 9000 intranet:80\n": false,
		"Host *\n  RemoteForward 9000 localhost:22\n": false,
		"Host *\n  DynamicForward 1080\n":             false,
	} {
		if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		res, err := platform.OSCommandRunner{}.Run(ctx, platform.ExecSpec{Argv: append([]string{browsertunnel.SSHProgram, "-F", config, "-G"}, args...), Env: []string{"HOME=/nonexistent"}})
		cancel()
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("ssh -G: %v, %+v", err, res)
		}
		if err := browsertunnel.CheckOnlyForward(res.Stdout, f); (err == nil) != ok {
			t.Errorf("with %q: %v", text, err)
		}
	}
}

// launchctl runs out of time for both questions while a person closes a tunnel. Nothing
// says that the job is gone, so the stop fails and the definition stays.
func TestLaunchdStopKeepsTheJobWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	l := browsertunnel.Launchd{UID: 501, Command: []string{"/opt/wskit", "tunnel", "run-job"}, Dir: dir, StopWait: 50 * time.Millisecond, Poll: time.Millisecond}
	name := l.JobName(8400)
	definition := filepath.Join(dir, name+".plist")
	if err := os.WriteFile(definition, []byte("a job\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.Runner = answers(platform.ExecResult{ExitCode: 143}, nil)
	if err := l.Stop(t.Context(), name); err == nil {
		t.Error("the stop reports success without an answer")
	}
	if !exists(definition) {
		t.Error("the definition is gone")
	}
	if _, err := l.Alive(t.Context(), name); err == nil {
		t.Error("alive gives an answer without one of launchd")
	}
}
