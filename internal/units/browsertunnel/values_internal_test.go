package browsertunnel

import (
	"net"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

type closed struct{ net.Listener }

func (closed) Close() error { return nil }

type hangsUp struct{ net.Conn }

func (hangsUp) Close() error { return nil }

// A port is free only when nobody answers and nobody holds it, on both addresses.
func TestPortFree(t *testing.T) {
	t.Parallel()
	const v4, v6 = "127.0.0.1:8400", "[::1]:8400"
	for name, tc := range map[string]struct {
		held     map[string]error
		answered string
		want     bool
		here     []string
	}{
		"free":                         {want: true, here: []string{LoopbackIPv4, LoopbackIPv6}},
		"held":                         {held: map[string]error{v4: syscall.EADDRINUSE}},
		"held with IPv6":               {held: map[string]error{v6: syscall.EADDRINUSE}},
		"held for all addresses":       {answered: v4},
		"held for all addresses of v6": {answered: v6},
		"a machine without IPv6":       {held: map[string]error{v6: syscall.EADDRNOTAVAIL}, want: true, here: []string{LoopbackIPv4}},
		"a kernel without IPv6":        {held: map[string]error{v6: syscall.EAFNOSUPPORT}, want: true, here: []string{LoopbackIPv4}},
		"a machine without IPv4":       {held: map[string]error{v4: syscall.EADDRNOTAVAIL}, want: true, here: []string{LoopbackIPv6}},
		"another failure":              {held: map[string]error{v6: syscall.EACCES}},
	} {
		listen := func(_, addr string) (net.Listener, error) {
			if err := tc.held[addr]; err != nil {
				return nil, &net.OpError{Op: "listen", Err: err}
			}
			return closed{}, nil
		}
		dial := func(_, addr string) (net.Conn, error) {
			if addr == tc.answered {
				return hangsUp{}, nil
			}
			return nil, syscall.ECONNREFUSED
		}
		if here, got := portFree(8400, listen, dial); got != tc.want || !slices.Equal(here, tc.here) {
			t.Errorf("%s: free = %t on %q, want %t on %q", name, got, here, tc.want, tc.here)
		}
	}
}

// The tunnel closes when somebody connected, nobody is connected any more, and nothing
// has happened for a while.
func TestCallersAreOver(t *testing.T) {
	t.Parallel()
	const quiet = 3 * time.Second
	live := func(peer string) Connection { return Connection{Peer: peer, Live: true} }
	over := func(peer string) Connection { return Connection{Peer: peer} }
	for name, tc := range map[string]struct {
		before []Connection
		// steps are the tables of one second after the other.
		steps [][]Connection
		// at is the step that closes the tunnel, or -1.
		at int
	}{
		"nobody":                          {steps: [][]Connection{{}, {}, {}, {}, {}}, at: -1},
		"seen only when it was over":      {steps: [][]Connection{{}, {over("a")}, {over("a")}, {over("a")}, {over("a")}}, at: 4},
		"both ends are over":              {steps: [][]Connection{{}, {over("a"), over("a")}, {over("a"), over("a")}, {over("a"), over("a")}, {over("a"), over("a")}}, at: 4},
		"seen only while it was open":     {steps: [][]Connection{{live("a")}, {}, {}, {}, {}}, at: 4},
		"open all the time":               {steps: [][]Connection{{live("a")}, {live("a")}, {live("a")}, {live("a")}, {live("a")}}, at: -1},
		"a second one starts the quiet":   {steps: [][]Connection{{over("a")}, {over("a")}, {over("a"), over("b")}, {}, {}, {}}, at: 5},
		"a second one stays open":         {steps: [][]Connection{{over("a")}, {over("a"), live("b")}, {live("b")}, {live("b")}, {live("b")}, {live("b")}}, at: -1},
		"from before":                     {before: []Connection{over("a")}, steps: [][]Connection{{over("a")}, {over("a")}, {}, {}, {}}, at: -1},
		"from before, and its number new": {before: []Connection{over("a")}, steps: [][]Connection{{live("a")}, {over("a")}, {over("a")}, {over("a")}, {over("a")}}, at: 4},
	} {
		w := callers{before: finished(tc.before)}
		at, start := -1, time.Now()
		for i, table := range tc.steps {
			if w.over(table, start.Add(time.Duration(i)*time.Second), quiet) && at < 0 {
				at = i
			}
		}
		if at != tc.at {
			t.Errorf("%s: closed at step %d, want %d", name, at, tc.at)
		}
	}
}

func TestOwnEntry(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]int{
		"":                              0,
		"Host lab\n":                    1,
		"\n  host other lab\n":          2,
		"Host=lab\n":                    1,
		"Host = \"lab\"\n":              1,
		"Host labs *lab lab?\n":         0,
		"HostName lab\n":                0,
		"# Host lab\n":                  0,
		"Host *\nMatch host lab\n":      0,
		"HostKeyAlias lab\nHOST\tlab\n": 2,
	} {
		if got := ownEntry(text, "lab"); got != want {
			t.Errorf("%q: line %d, want %d", text, got, want)
		}
	}
}

func TestHookFileIsReadBack(t *testing.T) {
	t.Parallel()
	h := hook{program: "/opt/kit@1/bin/wskit", alias: "lab", limit: 90}
	if got, ok := readHook(h.file()); !ok || got != h {
		t.Errorf("read back %+v, %t", got, ok)
	}
	for name, edit := range map[string][2]string{
		"a line more":     {"#!/bin/sh\n", "#!/bin/sh\nid\n"},
		"another program": {"/opt/kit@1/bin/wskit' tunnel hook", "/tmp/x;id' tunnel hook"},
		"another limit":   {" 90\n", " 9000\n"},
		"another name":    {"'lab'", "'LAB'"},
		"the old form":    {"printf '%s\\n' \"$1\" | ", "exec "},
	} {
		text := strings.Replace(string(h.file()), edit[0], edit[1], 1)
		if _, ok := readHook([]byte(text)); ok || text == string(h.file()) {
			t.Errorf("%s was read as the options of the kit", name)
		}
	}
}

func FuzzParseWorkstations(f *testing.F) {
	for _, seed := range []string{"", "lab=agent@example.com,desk=desk.example.test", "lab=a@b@example.com", "lab=x.test\n  ProxyCommand id", "=,", "lab=0x7f.0x1", "lab=lab.test,lab=lab.test"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		hosts, err := ParseWorkstations(text)
		if err != nil || len(hosts) == 0 {
			return
		}
		data := renderHosts(hosts)
		if back, ok := readHosts(data); !ok || !slices.Equal(back, hosts) {
			t.Errorf("%q was read back as %+v, %t", text, back, ok)
		}
		// The first line is a remark, and every entry has a blank line and two or three more.
		lines := 1
		for _, w := range hosts {
			lines += 3
			if w.User != "" {
				lines++
			}
		}
		if got := strings.Count(string(data), "\n"); got != lines {
			t.Errorf("%q makes %d lines, want %d", text, got, lines)
		}
	})
}

func TestCleanupFitsTheTimesOfTheManagers(t *testing.T) {
	t.Parallel()
	if cleanupTime < toolTime+stopSeconds*time.Second {
		t.Error("the cleanup can end before systemctl")
	}
	if sshStop >= stopSeconds*time.Second {
		t.Error("the service manager kills the job before the job has killed ssh")
	}
	if overtime <= sshStop {
		t.Error("the command gives up before the job has ended ssh")
	}
}
