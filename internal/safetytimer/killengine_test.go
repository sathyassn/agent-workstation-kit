//go:build faultinject

package safetytimer

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"strconv"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// maxPoints ends a sweep that never comes to an end by itself.
const maxPoints = 400

// killAtPoint runs a child that dies at the nth point inside the engine. It is
// false when the child came to its end before that point.
func (k *killed) killAtPoint(t *testing.T, do string, n int) bool {
	t.Helper()
	k.env = []string{engine.EnvFaultKillAt + "=" + strconv.Itoa(n)}
	defer func() { k.env = nil }()
	out, err := k.begin(t, do, "")()
	if err != nil && !wasKilled(err) {
		t.Fatalf("%s, point %d: %v\n%s", do, n, err, out)
	}
	return err != nil
}

// wantAllBack checks the promise of a take-back after any kill: everything is as
// before the change.
func (k *killed) wantAllBack(t *testing.T, n int) {
	t.Helper()
	s, err := k.start(t, nil).Status(t.Context())
	if err != nil || s.Phase != PhaseIdle || s.Last == nil {
		t.Fatalf("point %d: state = %+v, %v", n, s, err)
	}
	if files := k.m.files(t); !maps.Equal(files, before()) || len(s.Last.Left) > 0 || s.Last.Outcome == OutcomePartlyTakenBack {
		t.Fatalf("point %d: files = %q, result = %+v", n, files, s.Last)
	}
}

// TestKilledInsideEveryWriteOfTheConfirmation stops the confirmation at each
// point inside its writes of the state file.
func TestKilledInsideEveryWriteOfTheConfirmation(t *testing.T) {
	sweep(t, 2, func(t *testing.T, n int) bool {
		k := makeKilled(t)
		k.run(t, doChange, "")
		if !k.killAtPoint(t, doConfirm, n) {
			return false
		}
		k.wantOneAnswer(t, n%2 == 0)
		return true
	})
}

// neverStarted reports whether the program died before it started the timer.
func (k *killed) neverStarted(t *testing.T) bool {
	t.Helper()
	_, err := os.Lstat(k.path("timer/" + stateName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err != nil
}

// The engine makes its backup before it starts the timer. A kill in the backup
// leaves no result, because nothing was changed: every file is as before, there is
// no job, and the next change works. From the start of the timer on, there is a
// result.
func TestKilledInsideTheEngineDuringTheChange(t *testing.T) {
	const least = 10
	guarded := 0
	sweep(t, least, func(t *testing.T, n int) bool {
		k := makeKilled(t)
		if !k.killAtPoint(t, doChange, n) {
			return false
		}
		if k.neverStarted(t) {
			if guarded > 0 {
				t.Fatalf("point %d: the state is lost", n)
			}
			when := fmt.Sprintf("point %d, before the timer", n)
			k.m.want(t, before(), when)
			if job, err := k.get("job"); err != nil || job != "" {
				t.Fatalf("%s: there is a job: %q, %v", when, job, err)
			}
			k.run(t, doChange, "")
			k.m.want(t, changed(), when+", after the next change")
			return true
		}
		guarded++
		if k.checkNow(t) == nil { // killed after the change was finished
			k.put(t, "now", "2h")
			k.checkNow(t)
		}
		k.wantAllBack(t, n)
		return true
	})
	if guarded < least {
		t.Fatalf("only %d points after the start of the timer", guarded)
	}
}

func TestKilledInsideTheEngineDuringTheTakeBack(t *testing.T) {
	sweep(t, 10, func(t *testing.T, n int) bool {
		k := makeKilled(t)
		k.run(t, doChange, "")
		k.put(t, "now", "2h")
		if !k.killAtPoint(t, doCheck, n) {
			return false
		}
		k.checkNow(t)
		k.wantAllBack(t, n)
		return true
	})
}

// sweep calls try for point 1, 2, 3 and so on, until it returns false. There must
// be at least least points.
func sweep(t *testing.T, least int, try func(t *testing.T, n int) bool) {
	t.Helper()
	t.Parallel()
	for n := 1; n <= maxPoints; n++ {
		if !try(t, n) {
			if n <= least {
				t.Fatalf("only %d points: the program was not stopped inside", n-1)
			}
			return
		}
	}
	t.Fatalf("no end after %d points", maxPoints)
}
