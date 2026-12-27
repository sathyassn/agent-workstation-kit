package browsertunnel

import (
	"context"
	"errors"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// enoughMisses is how many looks in a row must find that ssh does not listen. Only
	// certain answers count. A look that failed is none.
	enoughMisses = 3
	// blindLooks is how many looks in a row must fail before the person hears of it.
	blindLooks = 2
)

// Processes tells processes apart, also when the system gave a number away again.
type Processes interface {
	Identity(ctx context.Context, pid int) (platform.ProcessIdentity, error)
	// Alive returns an error, and never false, when it cannot tell.
	Alive(ctx context.Context, id platform.ProcessIdentity) (bool, error)
}

// listening looks where the ssh of the job listens. The error says why a look failed, or
// what else is open.
func (c *Client) listening(ctx context.Context, files tunnelFiles, rec TunnelRecord) (Listening, error) {
	var pid PIDRecord
	if !readJSON(files.pid, &pid) || pid.SchemaVersion != tunnelSchemaVersion || pid.JobName != rec.JobName || !pid.SSH.Valid() {
		return ListeningUnknown, errors.New("the job of the tunnel has not named its ssh")
	}
	at, listErr := c.Probe.Listeners(ctx, pid.SSH.PID)
	// The process is asked for afterwards: if it is still the same one, the list is its
	// own, and not the one of a program that got its number.
	alive, err := c.Processes.Alive(ctx, pid.SSH)
	switch {
	case err != nil:
		return ListeningUnknown, err //nolint:wrapcheck // it names the process
	case !alive:
		return ListeningNot, nil
	case listErr != nil:
		return ListeningUnknown, listErr //nolint:wrapcheck // it names the tool
	}
	return rec.judge(at)
}

// watch is what Wait remembers from one look to the next.
type watch struct {
	misses                  int
	blindPort, blindCallers int
	callers                 callers
}

// look looks once at the sockets of this machine and returns why the tunnel closes now,
// or nothing.
func (c *Client) look(ctx context.Context, files tunnelFiles, rec TunnelRecord, w *watch) (reason, detail string) {
	state, err := c.listening(ctx, files, rec)
	switch state {
	case ListeningOwn:
		w.misses, w.blindPort = 0, 0
	case ListeningNot:
		w.blindPort = 0
		if w.misses++; w.misses == enoughMisses {
			return ReasonSSHExit, ""
		}
	case ListeningMore:
		return ReasonOpensMore, err.Error()
	case ListeningUnknown:
		c.tellBlind(ctx, EventPortUnknown, rec.Port, &w.blindPort, err)
	}
	if rec.Page {
		return "", ""
	}
	found, err := c.Probe.Connections(ctx, rec.Port)
	if err != nil {
		// ssh is gone or going, so its port is not in the list. The look above says so.
		if state != ListeningNot {
			c.tellBlind(ctx, EventConnectionsUnknown, rec.Port, &w.blindCallers, err)
		}
		return "", ""
	}
	w.blindCallers = 0
	if w.callers.over(found, c.now(), orDefault(c.Quiet, quietTime)) {
		c.emit(TunnelEvent{Name: EventConnectionEnded, Port: rec.Port})
		return ReasonConnectionEnded, ""
	}
	return "", ""
}

// tellBlind says once that a look failed, until one works again.
func (c *Client) tellBlind(ctx context.Context, event string, port int, blind *int, err error) {
	if ctx.Err() != nil {
		return
	}
	if *blind++; *blind == blindLooks {
		c.emit(TunnelEvent{Name: event, Port: port, Detail: err.Error()})
	}
}

// callers follows who connects to the port of a sign-in. That comes from this machine
// alone. It does not say what went through the connection, or whether a program on the
// workstation took it.
type callers struct {
	// before are the connections that were over when the browser was still closed, such
	// as those of an earlier tunnel on this port. Nil means that nobody looked.
	before map[string]bool
	seen   map[string]bool
	live   bool
	// since is when something changed the last time.
	since time.Time
}

func finished(found []Connection) map[string]bool {
	over := map[string]bool{}
	for _, conn := range found {
		if !conn.Live {
			over[conn.Peer] = true
		}
	}
	return over
}

// over reports whether somebody connected, no connection is left, and nothing has
// happened for the time quiet.
func (w *callers) over(found []Connection, now time.Time, quiet time.Duration) bool {
	if w.before == nil {
		w.before = finished(found)
	}
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	live := false
	for _, conn := range found {
		if conn.Live {
			live = true
			delete(w.before, conn.Peer) // the browser uses this number again
		}
		if !w.before[conn.Peer] && !w.seen[conn.Peer] {
			w.seen[conn.Peer] = true
			w.since = now
		}
	}
	if live || w.live {
		w.since = now
	}
	w.live = live
	return len(w.seen) > 0 && !live && now.Sub(w.since) >= quiet
}
