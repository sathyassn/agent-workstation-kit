package browsertunnel_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

type fakeSupervisor struct {
	mu        sync.Mutex
	alive     map[string]bool
	started   []browsertunnel.SupervisorSpec
	stopped   []string
	skipAck   bool
	wrongDead bool
	aliveErr  error
	writeLog  func(spec browsertunnel.SupervisorSpec)
}

func (s *fakeSupervisor) JobName(port int) string {
	return fmt.Sprintf("wskit-tunnel-%d", port)
}

func (s *fakeSupervisor) Start(_ context.Context, spec browsertunnel.SupervisorSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.alive == nil {
		s.alive = make(map[string]bool)
	}
	s.alive[spec.JobName] = true
	s.started = append(s.started, spec)
	if !s.skipAck {
		dead := spec.Deadline
		if s.wrongDead {
			dead = dead.Add(time.Minute)
		}
		writeRecord(spec.AckFile, browsertunnel.AckRecord{SchemaVersion: 1, JobName: spec.JobName, Deadline: dead})
	}
	ssh, _ := (&fakeProcesses{}).Identity(context.Background(), 42424)
	writeRecord(spec.PIDFile, browsertunnel.PIDRecord{SchemaVersion: 1, JobName: spec.JobName, SSH: ssh})
	if s.writeLog != nil {
		s.writeLog(spec)
	}
	return nil
}

func writeRecord(path string, v any) {
	raw, err := json.Marshal(v)
	if err == nil {
		err = os.WriteFile(path, raw, 0o600)
	}
	if err != nil {
		panic(err)
	}
}

func (s *fakeSupervisor) Stop(_ context.Context, jobName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.alive != nil {
		s.alive[jobName] = false
	}
	s.stopped = append(s.stopped, jobName)
	return nil
}

func (s *fakeSupervisor) Alive(_ context.Context, jobName string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aliveErr != nil {
		return false, s.aliveErr
	}
	return s.alive[jobName], nil
}

// fakeProbe is the table of the sockets of this machine.
type fakeProbe struct {
	mu        sync.Mutex
	listeners []string
	listErr   error
	callers   []browsertunnel.Connection
	callErr   error
}

func (p *fakeProbe) Listeners(context.Context, int) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.listeners), p.listErr
}

func (p *fakeProbe) Connections(context.Context, int) ([]browsertunnel.Connection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.callers), p.callErr
}

// change edits the table that c reads, also while c waits.
func (p *fakeProbe) change(edit func(p *fakeProbe)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	edit(p)
}

func probeOf(t *testing.T, c *browsertunnel.Client) *fakeProbe {
	t.Helper()
	p, ok := c.Probe.(*fakeProbe)
	if !ok {
		t.Fatalf("the probe is %T", c.Probe)
	}
	return p
}

// fakeProcesses knows every process. With gone, the number belongs to another one now.
type fakeProcesses struct {
	gone bool
	err  error
}

func (p *fakeProcesses) Identity(_ context.Context, pid int) (platform.ProcessIdentity, error) {
	return platform.ProcessIdentity{BootID: "boot", PID: pid, StartTime: "1"}, p.err
}

func (p *fakeProcesses) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return !p.gone && p.err == nil, p.err
}

// fakePortChecker is a machine with these loopback addresses.
type fakePortChecker struct {
	here []string
	busy bool
}

func (c *fakePortChecker) PortAvailable(int) ([]string, bool) { return c.here, !c.busy }

var forwardOption = regexp.MustCompile(`^\[?([^\]]+?)\]?:([0-9]+):\[?([^\]]+?)\]?:([0-9]+)$`)

// onlyThisForward are the settings of somebody who has none of their own.
func onlyThisForward(_ context.Context, args []string) (string, error) {
	text := "user agent\n"
	for i, arg := range args {
		if arg != "-L" {
			continue
		}
		m := forwardOption.FindStringSubmatch(args[i+1])
		if m == nil {
			return "", fmt.Errorf("ssh does not know the forward %q", args[i+1])
		}
		text += fmt.Sprintf("localforward [%s]:%s [%s]:%s\n", m[1], m[2], m[3], m[4])
	}
	return text, nil
}

// logReady writes what ssh logs when repairPort is open.
func logReady(host string) func(browsertunnel.SupervisorSpec) {
	return func(spec browsertunnel.SupervisorSpec) {
		line := fmt.Sprintf("debug1: Local connections to %s:%d forwarded to remote address %s:%d\n", host, repairPort, host, repairPort)
		if err := os.WriteFile(spec.LogFile, []byte(line), 0o600); err != nil {
			panic(err)
		}
	}
}

func TestRedirectURIAndParityFixtures(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "tunnel", "fixtures.json"))
	if err != nil {
		t.Fatalf("read parity fixtures: %v", err)
	}
	var doc struct {
		SchemaVersion int `json:"schema_version"`
		RedirectCases []struct {
			Name         string `json:"name"`
			URL          string `json:"url"`
			NeedsForward bool   `json:"needs_forward"`
			browsertunnel.Forward
		} `json:"redirect_cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal fixtures: %v", err)
	}
	if doc.SchemaVersion != 1 || len(doc.RedirectCases) == 0 {
		t.Fatalf("invalid fixtures doc: %+v", doc)
	}
	for _, tc := range doc.RedirectCases {
		got, err := browsertunnel.ParseRedirectURI(tc.URL)
		if err != nil {
			t.Fatalf("%s: ParseRedirectURI error: %v", tc.Name, err)
		}
		if got.NeedsForward != tc.NeedsForward || !reflect.DeepEqual(got.Forward, tc.Forward) {
			t.Fatalf("%s: got %+v, want needs=%v %+v", tc.Name, got, tc.NeedsForward, tc.Forward)
		}
	}
}

// Nothing that comes from outside reaches a shell or an option of a program.
func TestValuesFromOutsideAreRefused(t *testing.T) {
	t.Parallel()
	for _, alias := range []string{"", "Upper", "a;id", "a b", "-dash", "a\nb", "lab_*", strings.Repeat("x", 64)} {
		if err := browsertunnel.ValidateAlias(alias); !errors.Is(err, browsertunnel.ErrInvalidAlias) {
			t.Errorf("ValidateAlias(%q) = %v", alias, err)
		}
	}
	for _, handle := range []string{"too-short", strings.Repeat("a", 26), "../../../../etc/passwd0000", repairHandle + "\n"} {
		if err := browsertunnel.ValidateHandle(handle); !errors.Is(err, browsertunnel.ErrInvalidHandle) {
			t.Errorf("ValidateHandle(%q) = %v", handle, err)
		}
	}
	for _, port := range []int{0, 80, 1023, 65536} {
		if err := browsertunnel.ValidatePort(port); !errors.Is(err, browsertunnel.ErrInvalidPort) {
			t.Errorf("ValidatePort(%d) = %v", port, err)
		}
	}
	for name, f := range map[string]browsertunnel.Forward{
		"for everybody":              {Listen: []string{"0.0.0.0"}, Target: "127.0.0.1", Port: 8400},
		"for everybody with IPv6":    {Listen: []string{"127.0.0.1", "::"}, Target: "localhost", Port: 8400},
		"without an address":         {Target: "localhost", Port: 8400},
		"with an empty address":      {Listen: []string{""}, Target: "localhost", Port: 8400},
		"by a name":                  {Listen: []string{"localhost"}, Target: "localhost", Port: 8400},
		"twice":                      {Listen: []string{"::1", "::1"}, Target: "localhost", Port: 8400},
		"to another machine":         {Listen: []string{"127.0.0.1"}, Target: "lab.example.test", Port: 8400},
		"to nowhere":                 {Listen: []string{"127.0.0.1"}, Port: 8400},
		"on a port of the system":    {Listen: []string{"127.0.0.1"}, Target: "localhost", Port: 80},
		"with an option in the name": {Listen: []string{"127.0.0.1"}, Target: "localhost:1 -R 1", Port: 8400},
	} {
		if _, err := browsertunnel.BuildSSHArgs(f, "lab-ws", "/tmp/x.log"); !errors.Is(err, browsertunnel.ErrInvalidConfig) && !errors.Is(err, browsertunnel.ErrInvalidPort) {
			t.Errorf("a forward %s: %v", name, err)
		}
	}
	for _, program := range []string{"relative/hook", "/tmp/bad'quote", "/tmp/bad;cmd", "/tmp/has space", "/tmp/../x", "/tmp/a\nb"} {
		if err := browsertunnel.ValidateProgram(program); err == nil {
			t.Errorf("ValidateProgram(%q) = nil", program)
		}
	}
	for _, address := range []string{"", "file:///etc/passwd", "javascript:alert(1)", "-a", "https://", "https://a.test/\x1b[2J", "https://a.test/" + strings.Repeat("x", 17<<10)} {
		if _, err := browsertunnel.ParseRedirectURI(address); !errors.Is(err, browsertunnel.ErrInvalidConfig) {
			t.Errorf("ParseRedirectURI(%.30q) = %v", address, err)
		} else if address != "" && strings.Contains(err.Error(), address) {
			t.Errorf("the error repeats the address: %v", err)
		}
	}
}

// Only who asks is shown of an address, never what is in it.
func TestSignInHostShowsNoSecret(t *testing.T) {
	t.Parallel()
	for address, want := range map[string]string{
		"https://auth.example.test/a?state=hidden#hidden": "https://auth.example.test",
		"https://hidden:hidden@example.com:8443/hidden":   "https://example.com:8443",
		"https://\u0430uth.example.test/":                 `https://\u0430uth.example.test`,
	} {
		if got, err := browsertunnel.SignInHost(address); err != nil || got != want {
			t.Errorf("SignInHost = %q, %v, want %q", got, err, want)
		}
	}
}

func TestReadinessLineIsAnchoredAndLoopback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix, host string
		want               bool
	}{
		{"bracketed_ipv6", "", "[::1]", true},
		{"unbracketed_ipv6", "", "::1", true},
		{"ipv4_loopback", "", "127.0.0.1", true},
		{"localhost", "", "localhost", true},
		{"wildcard_ipv4", "", "0.0.0.0", false},
		{"wildcard_ipv6", "", "::", false},
		{"unanchored", "noise ", "::1", false},
	} {
		line := fmt.Sprintf("%sdebug1: Local connections to %s:%d forwarded to remote address %s:%d\n", tc.prefix, tc.host, 9443, tc.host, 9443)
		if got := browsertunnel.ParseForwardReadyLog([]byte(line), 9443); got != tc.want {
			t.Errorf("ParseForwardReadyLog(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAPortInUseOnEitherAddressIsRefused(t *testing.T) {
	t.Parallel()
	for network, at := range map[string]string{"tcp4": "127.0.0.1:0", "tcp6": "[::1]:0"} {
		t.Run(network, func(t *testing.T) {
			t.Parallel()
			ln, err := net.Listen(network, at)
			if err != nil && network == "tcp6" {
				t.Skipf("this machine has no IPv6: %v", err)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			addr, ok := ln.Addr().(*net.TCPAddr)
			if !ok {
				t.Fatalf("address %v", ln.Addr())
			}
			if here, free := (browsertunnel.DefaultPortChecker{}).PortAvailable(addr.Port); free || len(here) != 0 {
				t.Errorf("port %d is free on %q while %s is in use", addr.Port, here, ln.Addr())
			}
		})
	}
}

func TestHandleStoreHookSingleUseConcurrentAndExpiry(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "tunnel")
	store := browsertunnel.NewHandleStore(dir)
	now := time.Now()

	authURL := "https://auth.example.test/authorize?state=demo-state-val&redirect_uri=http%3A%2F%2F127.0.0.1%3A8400%2Fcb"
	out, err := store.Hook("lab-ws", authURL, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("Hook: %v", err)
	}
	// AC-5: Hook output NEVER prints the URL!
	if strings.Contains(out.HandoverLine, "demo-state-val") || strings.Contains(out.SignalLine, "demo-state-val") ||
		strings.Contains(out.HandoverLine, "https://") || strings.Contains(out.SignalLine, "https://") {
		t.Fatalf("Hook leaked URL in output: %+v", out)
	}
	if out.Port != 8400 || !strings.Contains(out.SignalLine, "WSKIT-TUNNEL v1 host=lab-ws handle="+out.Handle+" port=8400") {
		t.Fatalf("unexpected Hook output: %+v", out)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 run dir, got err=%v mode=%v", err, st.Mode().Perm())
	}

	// Concurrent single-use Fetch: strictly ONE goroutine wins!
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gotURL, fErr := store.Fetch(out.Handle, now.Add(time.Minute))
			if fErr == nil && gotURL == authURL {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent Fetch winner, got %d", wins.Load())
	}
	// 2nd Fetch of an already-used handle returns ErrHandleAlreadyUsed!
	if _, err := store.Fetch(out.Handle, now.Add(time.Minute)); !errors.Is(err, browsertunnel.ErrHandleAlreadyUsed) {
		t.Fatalf("second Fetch = %v, want ErrHandleAlreadyUsed", err)
	}

	// Expired handle + stale .tmp / .claimed artefacts are swept cleanly.
	staleTmp := filepath.Join(dir, ".orphan.tmp")
	staleClaimed := filepath.Join(dir, "ORPHAN.handle.claimed")
	for _, p := range []string{staleTmp, staleClaimed} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		old := now.Add(-10 * time.Minute)
		_ = os.Chtimes(p, old, old)
	}
	outExp, err := store.Hook("lab-ws", authURL, 10*time.Second, now)
	if err != nil {
		t.Fatalf("Hook(exp): %v", err)
	}
	if _, err := store.Fetch(outExp.Handle, now.Add(20*time.Second)); !errors.Is(err, browsertunnel.ErrHandleNotFound) && !errors.Is(err, browsertunnel.ErrHandleExpired) {
		t.Fatalf("Fetch(expired) = %v, want not found / expired", err)
	}
	if exists(staleTmp) || exists(staleClaimed) {
		t.Fatal("stale files were not swept")
	}
}

// AC-1: without a loopback address in the sign-in no tunnel opens.
func TestNoForwardForAnotherHost(t *testing.T) {
	t.Parallel()
	sup := &strictSupervisor{}
	c, _ := repairClient(t, sup)
	c.FetchURL = func(context.Context, string, string) (string, error) {
		return "https://auth.example.test/authorize?redirect_uri=https%3A%2F%2Fapp.example.test%3A8443%2Fcb", nil
	}
	opened := ""
	c.OpenBrowser = func(_ context.Context, u string) error { opened = u; return nil }
	res, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute)
	if err != nil || res.ForwardOpened || !res.URLOpened || opened == "" || len(sup.started) != 0 {
		t.Fatalf("result %+v, %v, opened %t, jobs %d", res, err, opened != "", len(sup.started))
	}
}

// AC-2, AC-4, AC-8: whatever is missing, the browser stays closed and nothing is
// left open.
func TestTheBrowserStaysClosed(t *testing.T) {
	t.Parallel()
	ready := logReady("127.0.0.1")
	for name, tc := range map[string]struct {
		sup    *strictSupervisor
		change func(c *browsertunnel.Client)
		want   error
		jobs   int
	}{
		"ssh does not hold the port": {
			&strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: ready}}, func(c *browsertunnel.Client) { c.Probe = &fakeProbe{} }, browsertunnel.ErrForwardNotReady, 1,
		},
		"ssh listens in a second place": {
			&strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: ready}}, func(c *browsertunnel.Client) {
				c.Probe, c.ReadyTimeout = &fakeProbe{listeners: []string{"127.0.0.1:8410", "*:9000"}}, time.Minute
			}, browsertunnel.ErrOpensMore, 1,
		},
		"nobody can tell where ssh listens": {
			&strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: ready}}, func(c *browsertunnel.Client) {
				c.Probe = &fakeProbe{listeners: []string{"127.0.0.1:8410"}, listErr: errRepair}
			}, errRepair, 1,
		},
		"the number of ssh belongs to another program": {
			&strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: ready}}, func(c *browsertunnel.Client) {
				c.Processes = &fakeProcesses{gone: true}
			}, browsertunnel.ErrForwardNotReady, 1,
		},
		"this machine lacks the address": {
			&strictSupervisor{}, func(c *browsertunnel.Client) { c.PortChecker = &fakePortChecker{here: []string{"::1"}} }, browsertunnel.ErrInvalidConfig, 0,
		},
		"ssh does not say that it is ready": {&strictSupervisor{}, nil, browsertunnel.ErrForwardNotReady, 1},
		"the job does not answer":           {&strictSupervisor{fakeSupervisor: fakeSupervisor{skipAck: true, writeLog: ready}}, nil, browsertunnel.ErrSupervisorAck, 1},
		"the job names another time limit":  {&strictSupervisor{fakeSupervisor: fakeSupervisor{wrongDead: true, writeLog: ready}}, nil, browsertunnel.ErrSupervisorAck, 1},
		"the port is in use": {
			&strictSupervisor{}, func(c *browsertunnel.Client) { c.PortChecker = &fakePortChecker{busy: true} }, browsertunnel.ErrPortInUse, 0,
		},
		"a forward of the person": {
			&strictSupervisor{}, func(c *browsertunnel.Client) {
				c.Settings = func(ctx context.Context, args []string) (string, error) {
					text, err := onlyThisForward(ctx, args)
					return text + "dynamicforward 1080\n", err
				}
			}, browsertunnel.ErrOtherForwards, 0,
		},
		"the settings of ssh are not known": {
			&strictSupervisor{}, func(c *browsertunnel.Client) {
				c.Settings = func(context.Context, []string) (string, error) { return "", errRepair }
			}, errRepair, 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, dir := repairClient(t, tc.sup)
			called := false
			c.OpenBrowser = func(context.Context, string) error { called = true; return nil }
			if tc.change != nil {
				tc.change(c)
			}
			if _, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute); !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
			if called || tc.sup.runs() || len(tc.sup.started) != tc.jobs || exists(filepath.Join(dir, "tunnel-8410.json")) {
				t.Errorf("browser %t, job runs %t, jobs %d, want %d", called, tc.sup.runs(), len(tc.sup.started), tc.jobs)
			}
		})
	}
}

// A browser that does not open leaves no tunnel either.
func TestAFailedBrowserClosesTheTunnel(t *testing.T) {
	t.Parallel()
	sup := &strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: logReady("127.0.0.1")}}
	c, dir := repairClient(t, sup)
	c.AckTimeout, c.ReadyTimeout = time.Minute, time.Minute
	c.OpenBrowser = func(context.Context, string) error { return errRepair }
	if _, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute); !errors.Is(err, errRepair) {
		t.Fatalf("error = %v", err)
	}
	if len(sup.started) != 1 || sup.runs() || exists(filepath.Join(dir, "tunnel-8410.json")) {
		t.Error("the tunnel is still there")
	}
}

// A run that was cut off left a record. The next one asks for its job first, and
// changes nothing while nobody can answer.
func TestRecoverStaleJob(t *testing.T) {
	t.Parallel()
	name := "wskit-tunnel-8410"
	record, _ := json.Marshal(browsertunnel.TunnelRecord{SchemaVersion: 1, Forward: browsertunnel.Forward{Port: repairPort}, JobName: name})
	for title, tc := range map[string]struct {
		record  []byte
		sup     *fakeSupervisor
		ok      bool
		stopped []string
	}{
		"nobody answers":       {record, &fakeSupervisor{aliveErr: errRepair}, false, nil},
		"the job runs":         {record, &fakeSupervisor{alive: map[string]bool{name: true}}, true, []string{name}},
		"the job has ended":    {record, &fakeSupervisor{}, true, nil},
		"the record is broken": {[]byte("{corrupt"), &fakeSupervisor{alive: map[string]bool{name: true}}, true, []string{name}},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "tunnel-8410.json")
			if err := os.WriteFile(path, tc.record, 0o600); err != nil {
				t.Fatal(err)
			}
			c := &browsertunnel.Client{RunDir: dir, Supervisor: tc.sup}
			if err := c.RecoverStaleJob(t.Context(), repairPort); (err == nil) != tc.ok {
				t.Fatalf("error = %v", err)
			}
			if exists(path) == tc.ok || !slices.Equal(tc.sup.stopped, tc.stopped) {
				t.Errorf("record there: %t, stopped %q", exists(path), tc.sup.stopped)
			}
		})
	}
}

// openTunnel is a tunnel over IPv6 that waits for a connection.
func openTunnel(t *testing.T) (*browsertunnel.Client, *strictSupervisor, func(lines string), *[]browsertunnel.TunnelEvent) {
	t.Helper()
	sup := &strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: logReady("[::1]")}}
	c, dir := repairClient(t, sup)
	c.Probe = &fakeProbe{listeners: []string{"[::1]:8410"}}
	c.Quiet, c.Check, c.AckTimeout, c.ReadyTimeout = 20*time.Millisecond, 5*time.Millisecond, time.Minute, time.Minute
	c.FetchURL = func(context.Context, string, string) (string, error) {
		return "https://auth.example.test/authorize?redirect_uri=http%3A%2F%2F%5B%3A%3A1%5D%3A8410%2Fcb", nil
	}
	events := &[]browsertunnel.TunnelEvent{}
	c.OnEvent = func(ev browsertunnel.TunnelEvent) { *events = append(*events, ev) }
	res, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute)
	if err != nil || !res.ForwardOpened || !slices.Equal(res.Listen, []string{"::1"}) || res.Port != repairPort {
		t.Fatalf("Auth = %+v, %v", res, err)
	}
	return c, sup, func(lines string) {
		f, err := os.OpenFile(filepath.Join(dir, "tunnel-8410.log"), os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // a file of this test
		if err == nil {
			_, err = f.WriteString(lines)
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			t.Fatal(err)
		}
	}, events
}

func TestASecondSignInOnTheSamePortIsRefused(t *testing.T) {
	t.Parallel()
	c, sup, _, _ := openTunnel(t)
	if _, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute); !errors.Is(err, browsertunnel.ErrPortInUse) {
		t.Fatalf("second Auth = %v, want ErrPortInUse", err)
	}
	if !sup.runs() || len(sup.started) != 1 {
		t.Fatal("the second sign-in touched the first tunnel")
	}
	if err := c.Close(t.Context(), repairPort); err != nil || sup.runs() {
		t.Fatalf("Close: %v, job runs %t", err, sup.runs())
	}
}

// Whatever ends the wait, the job is stopped and its files are gone.
func TestWaitClosesTheTunnel(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		do     func(c *browsertunnel.Client, sup *strictSupervisor, cancel func())
		reason string
	}{
		"after a connection that is over": {func(c *browsertunnel.Client, _ *strictSupervisor, _ func()) {
			probeOf(t, c).change(func(p *fakeProbe) { p.callers = []browsertunnel.Connection{{Peer: "[::1]:50000"}} })
		}, browsertunnel.ReasonConnectionEnded},
		"after Ctrl-C": {func(_ *browsertunnel.Client, _ *strictSupervisor, cancel func()) { cancel() }, browsertunnel.ReasonCancelled},
		"when ssh has ended": {func(_ *browsertunnel.Client, sup *strictSupervisor, _ func()) {
			end := strings.Replace(sup.started[0].RecordFile, ".json", ".end.json", 1)
			writeRecord(end, browsertunnel.EndRecord{SchemaVersion: 1, JobName: "wskit-tunnel-8410", Reason: browsertunnel.ReasonSSHExit})
		}, browsertunnel.ReasonSSHExit},
		"when nothing listens and the job left no word": {func(c *browsertunnel.Client, _ *strictSupervisor, _ func()) {
			probeOf(t, c).change(func(p *fakeProbe) { p.listeners = nil })
		}, browsertunnel.ReasonSSHExit},
		"when ssh is gone and its files cannot be read": {func(c *browsertunnel.Client, _ *strictSupervisor, _ func()) {
			probeOf(t, c).change(func(p *fakeProbe) { p.listErr, p.callErr = errRepair, errRepair })
			c.Processes = &fakeProcesses{gone: true}
		}, browsertunnel.ReasonSSHExit},
		"when another program has the number of ssh": {func(c *browsertunnel.Client, _ *strictSupervisor, _ func()) {
			c.Processes = &fakeProcesses{gone: true} // the list of the other program looks right
		}, browsertunnel.ReasonSSHExit},
		"when ssh listens in a second place": {func(c *browsertunnel.Client, _ *strictSupervisor, _ func()) {
			probeOf(t, c).change(func(p *fakeProbe) { p.listeners = append(p.listeners, "*:9000") })
		}, browsertunnel.ReasonOpensMore},
		"when another window closed it": {func(_ *browsertunnel.Client, sup *strictSupervisor, _ func()) {
			_ = os.Remove(sup.started[0].RecordFile)
		}, browsertunnel.ReasonClose},
		"when the job missed its time limit": {func(c *browsertunnel.Client, _ *strictSupervisor, _ func()) {
			c.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
		}, browsertunnel.ReasonDeadline},
		"at the time limit although every check fails": {func(c *browsertunnel.Client, _ *strictSupervisor, _ func()) {
			probeOf(t, c).change(func(p *fakeProbe) { p.listErr, p.callErr = errRepair, errRepair })
			began := time.Now()
			c.Now = func() time.Time { return time.Now().Add(1000 * time.Since(began)) }
		}, browsertunnel.ReasonDeadline},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, sup, _, events := openTunnel(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tc.do(c, sup, cancel)
			reason, _, err := c.Wait(ctx, repairPort)
			if err != nil || reason != tc.reason || sup.runs() {
				t.Fatalf("Wait = %q, %v, job runs %t", reason, err, sup.runs())
			}
			left, err := filepath.Glob(filepath.Join(c.RunDir, "tunnel-*"))
			if err != nil || len(left) > 0 {
				t.Errorf("left: %q, %v", left, err)
			}
			if last := (*events)[len(*events)-1]; last.Name != browsertunnel.EventClosed || last.Reason != tc.reason {
				t.Errorf("last event %+v", last)
			}
		})
	}
}

// A page makes many connections, so a finished one does not close its tunnel. The time
// limit, the end of ssh and the person do.
func TestOpenHoldsATunnelForAPage(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		do     func(c *browsertunnel.Client, sup *strictSupervisor)
		reason string
	}{
		"until the person ends it": {func(*browsertunnel.Client, *strictSupervisor) {}, browsertunnel.ReasonCancelled},
		"until the time limit": {func(c *browsertunnel.Client, _ *strictSupervisor) {
			c.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
		}, browsertunnel.ReasonDeadline},
		"until ssh is gone": {func(c *browsertunnel.Client, _ *strictSupervisor) { c.Probe = &fakeProbe{} }, browsertunnel.ReasonSSHExit},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ready := logReady("127.0.0.1")
			sup := &strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: ready}}
			c, dir := repairClient(t, sup)
			c.Quiet, c.Check, c.AckTimeout, c.ReadyTimeout = time.Millisecond, 5*time.Millisecond, time.Minute, time.Minute
			c.FetchURL = nil // nothing is fetched
			var rec browsertunnel.TunnelRecord
			sup.onStart = func(spec browsertunnel.SupervisorSpec) { rec = readTunnel(t, spec) }
			opened := ""
			c.OpenBrowser = func(_ context.Context, address string) error { opened = address; return nil }
			if err := c.Open(t.Context(), "lab-ws", repairPort, time.Minute); err != nil || opened != "http://127.0.0.1:8410/" || !sup.runs() {
				t.Fatalf("Open = %v, the browser got %q, job runs %t", err, opened, sup.runs())
			}
			// The program there can listen on either address, the browser here needs one.
			if want := (browsertunnel.Forward{Listen: []string{"127.0.0.1"}, Target: "localhost", Port: repairPort}); !reflect.DeepEqual(rec.Forward, want) {
				t.Errorf("the forward is %+v, want %+v", rec.Forward, want)
			}
			probeOf(t, c).change(func(p *fakeProbe) { p.callers = []browsertunnel.Connection{{Peer: "127.0.0.1:50000"}} })
			tc.do(c, sup)
			// Only the person ends a tunnel that nothing else closes. Every other end
			// comes by itself, and a minute only stops a hang.
			limit := time.Minute
			if tc.reason == browsertunnel.ReasonCancelled {
				limit = 300 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			if reason, _, err := c.Wait(ctx, repairPort); err != nil || reason != tc.reason || sup.runs() || exists(filepath.Join(dir, "tunnel-8410.json")) {
				t.Errorf("Wait = %q, %v, job runs %t", reason, err, sup.runs())
			}
		})
	}
}

func TestOpenRefusesWrongValues(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		alias string
		port  int
		limit time.Duration
		want  error
	}{
		"an option as a name":  {"-oProxyCommand=id", repairPort, time.Minute, browsertunnel.ErrInvalidAlias},
		"a port of the system": {"lab-ws", 80, time.Minute, browsertunnel.ErrInvalidPort},
		"no port":              {"lab-ws", 65536, time.Minute, browsertunnel.ErrInvalidPort},
		"too short":            {"lab-ws", repairPort, time.Second, browsertunnel.ErrInvalidConfig},
		"too long":             {"lab-ws", repairPort, 2 * time.Hour, browsertunnel.ErrInvalidConfig},
	} {
		sup := &strictSupervisor{}
		c, dir := repairClient(t, sup)
		if err := c.Open(t.Context(), tc.alias, tc.port, tc.limit); !errors.Is(err, tc.want) || len(sup.started) != 0 || exists(dir) {
			t.Errorf("%s: %v, %d jobs", name, err, len(sup.started))
		}
	}
	sup := &strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: logReady("127.0.0.1")}}
	c, _ := repairClient(t, sup)
	c.OpenBrowser = func(context.Context, string) error { return errRepair }
	if err := c.Open(t.Context(), "lab-ws", repairPort, time.Minute); !errors.Is(err, errRepair) || sup.runs() {
		t.Errorf("a browser that does not open: %v, job runs %t", err, sup.runs())
	}
}

func TestWaitDoesNotCloseTooEarly(t *testing.T) {
	t.Parallel()
	// These are the lines that ssh writes when a callback has gone through, and the
	// workstation can write them too.
	const callback = "debug1: Connection to port 8410 forwarding to ::1 port 8410 requested.\n" +
		"debug1: channel 3: free: direct-tcpip: listening port 8410 for ::1 port 8410, connect from ::1 port 50000 to ::1 port 8410, nchannels 4\n"
	for name, tc := range map[string]struct {
		edit func(p *fakeProbe)
		log  string
		tell []string
	}{
		"nobody has connected":                 {},
		"the workstation writes of a callback": {log: callback},
		"a connection is open":                 {edit: func(p *fakeProbe) { p.callers = []browsertunnel.Connection{{Peer: "[::1]:50000", Live: true}} }},
		"one is over and one is open": {edit: func(p *fakeProbe) {
			p.callers = []browsertunnel.Connection{{Peer: "[::1]:50000"}, {Peer: "[::1]:50001", Live: true}}
		}},
		"the check of ssh fails": {edit: func(p *fakeProbe) { p.listErr = errRepair }, tell: []string{browsertunnel.EventPortUnknown}},
		"the check of the connections fails": {edit: func(p *fakeProbe) {
			p.callers, p.callErr = []browsertunnel.Connection{{Peer: "[::1]:50000"}}, errRepair
		}, tell: []string{browsertunnel.EventConnectionsUnknown}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, sup, log, events := openTunnel(t)
			log(tc.log)
			if tc.edit != nil {
				probeOf(t, c).change(tc.edit)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if reason, _, err := c.Wait(ctx, repairPort); err != nil || reason != browsertunnel.ReasonCancelled || sup.runs() {
				t.Errorf("Wait = %q, %v, job runs %t", reason, err, sup.runs())
			}
			// The person hears of a failed check once, with its reason.
			var told []string
			for _, ev := range *events {
				if ev.Detail != "" {
					told = append(told, ev.Name)
					if ev.Detail != errRepair.Error() {
						t.Errorf("the reason is %q", ev.Detail)
					}
				}
			}
			if !slices.Equal(told, tc.tell) {
				t.Errorf("the person hears %q, want %q", told, tc.tell)
			}
		})
	}
}

// A look that fails between two others neither counts nor starts the count again.
func TestOnlyCertainMissesCount(t *testing.T) {
	t.Parallel()
	c, sup, _, _ := openTunnel(t)
	p := probeOf(t, c)
	c.Probe = probeSteps{p, func(look int) {
		p.change(func(p *fakeProbe) {
			p.listeners, p.listErr = nil, nil
			if look%2 == 1 {
				p.listErr = errRepair
			}
		})
	}, new(int)}
	if reason, _, err := c.Wait(t.Context(), repairPort); err != nil || reason != browsertunnel.ReasonSSHExit || sup.runs() {
		t.Fatalf("Wait = %q, %v", reason, err)
	}
	if steps, ok := c.Probe.(probeSteps); !ok || *steps.looks != 6 {
		t.Errorf("it closed after %d looks, want 6 with three certain ones", *steps.looks)
	}
}

// probeSteps changes the table before every look at the listeners.
type probeSteps struct {
	*fakeProbe
	before func(look int)
	looks  *int
}

func (p probeSteps) Listeners(ctx context.Context, pid int) ([]string, error) {
	*p.looks++
	p.before(*p.looks)
	return p.fakeProbe.Listeners(ctx, pid)
}

// What an earlier tunnel on this port left in the table is not a connection of this
// sign-in, also when the table could not be read in the beginning.
func TestAnEarlierConnectionDoesNotCount(t *testing.T) {
	t.Parallel()
	for name, unread := range map[string]bool{"seen before the browser opened": false, "seen at the first look": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, dir := repairClient(t, &strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: logReady("127.0.0.1")}})
			c.Quiet, c.Check, c.AckTimeout, c.ReadyTimeout = time.Millisecond, 5*time.Millisecond, time.Minute, time.Minute
			p := probeOf(t, c)
			old := browsertunnel.Connection{Peer: "127.0.0.1:50000"}
			p.callers = []browsertunnel.Connection{old}
			if unread {
				p.callErr = errRepair
			}
			if _, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute); err != nil {
				t.Fatal(err)
			}
			p.change(func(p *fakeProbe) { p.callErr = nil })
			done := make(chan string, 1)
			go func() {
				reason, _, _ := c.Wait(t.Context(), repairPort)
				done <- reason
			}()
			select {
			case reason := <-done:
				t.Fatalf("the tunnel closed: %s", reason)
			case <-time.After(150 * time.Millisecond):
			}
			p.change(func(p *fakeProbe) { p.callers = append(p.callers, browsertunnel.Connection{Peer: "127.0.0.1:50001"}) })
			if reason := <-done; reason != browsertunnel.ReasonConnectionEnded || exists(filepath.Join(dir, "tunnel-8410.json")) {
				t.Errorf("after the connection of this sign-in: %q", reason)
			}
		})
	}
}

// For localhost the browser takes either address, and so does the program on the
// workstation.
func TestASignInForLocalhostUsesBothAddresses(t *testing.T) {
	t.Parallel()
	const v4, v6 = "127.0.0.1", "::1"
	at := map[string]string{v4: "127.0.0.1:8410", v6: "[::1]:8410"}
	for name, tc := range map[string]struct {
		here   []string
		listen []string
		seen   []string
		want   error
	}{
		"both":                      {here: []string{v4, v6}, listen: []string{v4, v6}, seen: []string{at[v4], at[v6]}},
		"a machine without IPv6":    {here: []string{v4}, listen: []string{v4}, seen: []string{at[v4]}},
		"a machine without IPv4":    {here: []string{v6}, listen: []string{v6}, seen: []string{at[v6]}},
		"a machine without either":  {want: browsertunnel.ErrInvalidConfig},
		"ssh holds one of the two":  {here: []string{v4, v6}, listen: []string{v4, v6}, seen: []string{at[v4]}, want: browsertunnel.ErrForwardNotReady},
		"ssh holds the other one":   {here: []string{v4, v6}, listen: []string{v4, v6}, seen: []string{at[v6]}, want: browsertunnel.ErrForwardNotReady},
		"ssh holds more than these": {here: []string{v4}, listen: []string{v4}, seen: []string{at[v4], at[v6]}, want: browsertunnel.ErrOpensMore},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var rec browsertunnel.TunnelRecord
			sup := &strictSupervisor{fakeSupervisor: fakeSupervisor{writeLog: logReady("127.0.0.1")}}
			sup.onStart = func(spec browsertunnel.SupervisorSpec) { rec = readTunnel(t, spec) }
			c, _ := repairClient(t, sup)
			if tc.want == nil {
				c.AckTimeout, c.ReadyTimeout = time.Minute, time.Minute
			}
			c.PortChecker, c.Probe = &fakePortChecker{here: tc.here}, &fakeProbe{listeners: tc.seen}
			c.FetchURL = func(context.Context, string, string) (string, error) {
				return "https://auth.example.test/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A8410%2Fcb", nil
			}
			res, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute)
			if !errors.Is(err, tc.want) || (tc.want == nil && !slices.Equal(res.Listen, tc.listen)) {
				t.Fatalf("Auth = %+v, %v, want %v", res, err, tc.want)
			}
			if sup.runs() != (tc.want == nil) {
				t.Errorf("the job runs: %t", sup.runs())
			}
			if len(tc.listen) == 0 {
				return
			}
			if want := (browsertunnel.Forward{Listen: tc.listen, Target: "localhost", Port: repairPort}); !reflect.DeepEqual(rec.Forward, want) {
				t.Errorf("the job opens %+v, want %+v", rec.Forward, want)
			}
		})
	}
}

// readTunnel reads the record that the job gets.
func readTunnel(t *testing.T, spec browsertunnel.SupervisorSpec) browsertunnel.TunnelRecord {
	t.Helper()
	var rec browsertunnel.TunnelRecord
	raw, err := os.ReadFile(spec.RecordFile)
	if err == nil {
		err = json.Unmarshal(raw, &rec)
	}
	if err != nil {
		t.Errorf("the record of the tunnel: %v", err)
	}
	return rec
}

// The list says whether ssh holds the port, and not only that there is a record.
func TestTunnelsAreListed(t *testing.T) {
	t.Parallel()
	c, _, _, _ := openTunnel(t)
	if err := os.WriteFile(filepath.Join(c.RunDir, "tunnel-9000.json"), []byte("{damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := c.Tunnels(t.Context())
	if err != nil || len(list) != 2 {
		t.Fatalf("%+v, %v", list, err)
	}
	if list[0].Port != repairPort || list[0].Alias != "lab-ws" || list[0].Listening != browsertunnel.ListeningOwn || list[0].Problem != nil {
		t.Errorf("the open one: %+v", list[0])
	}
	if list[1].Port != 9000 || list[1].Listening != browsertunnel.ListeningUnknown || list[1].Problem == nil {
		t.Errorf("the damaged one: %+v", list[1])
	}
	for name, tc := range map[string]struct {
		edit    func(p *fakeProbe)
		want    browsertunnel.Listening
		problem error
	}{
		"nothing listens":      {func(p *fakeProbe) { p.listeners = nil }, browsertunnel.ListeningNot, nil},
		"the check fails":      {func(p *fakeProbe) { p.listErr = errRepair }, browsertunnel.ListeningUnknown, errRepair},
		"more is open as well": {func(p *fakeProbe) { p.listeners, p.listErr = []string{"[::1]:8410", "*:80"}, nil }, browsertunnel.ListeningMore, browsertunnel.ErrOpensMore},
	} {
		c.Probe = &fakeProbe{listeners: []string{"[::1]:8410"}}
		probeOf(t, c).change(tc.edit)
		if list, err = c.Tunnels(t.Context()); err != nil || list[0].Listening != tc.want || !errors.Is(list[0].Problem, tc.problem) {
			t.Errorf("%s: %+v, %v", name, list, err)
		}
	}
}
