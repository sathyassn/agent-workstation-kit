package health_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
)

var _ health.Part = (*managed.Unit)(nil)

type part struct {
	status contract.Status
	result contract.Result
	err    error
}

func (part) ID() contract.UnitID                                      { return contract.UnitSSH }
func (p part) Status(context.Context) (contract.Status, error)        { return p.status, p.err }
func (p part) VerifyCurrent(context.Context) (contract.Result, error) { return p.result, nil }

// stepPart is a part with a step of a person.
type stepPart struct {
	part
	step string
	err  error
}

func (p stepPart) PersonStep(context.Context) (string, error) { return p.step, p.err }

// waitingPart is a part that waits for a check after an undo of another one.
type waitingPart struct {
	part
	why string
	err error
}

func (p waitingPart) WaitsForCheck(context.Context) (string, error) { return p.why, p.err }

// readsLike is a part whose Status is a function.
type readsLike struct {
	part
	status func(context.Context) (contract.Status, error)
}

func (p readsLike) Status(ctx context.Context) (contract.Status, error) { return p.status(ctx) }

func TestAsk(t *testing.T) {
	t.Parallel()
	applied := contract.Status{Applied: true}
	differs := contract.Status{Applied: true, Drift: []string{"the folder is not in the list"}}
	for name, tc := range map[string]struct {
		part     health.Part
		want     health.State
		findings []string
	}{
		"open step":      {stepPart{part: part{status: differs}, step: "Add the folder."}, health.WaitsForPerson, []string{"Add the folder."}},
		"no open step":   {stepPart{part: part{status: differs}}, health.Changed, differs.Drift},
		"step not known": {stepPart{part: part{status: applied}, err: errors.New("disk")}, health.Unknown, []string{"disk"}},
		"after an undo":  {waitingPart{part: part{status: applied}, why: "Check it."}, health.WaitsForCheck, []string{"Check it."}},
		"changed, after an undo": {
			waitingPart{part: part{status: differs}, why: "Check it."}, health.Changed, []string{differs.Drift[0], "Check it."},
		},
		"no mark":        {waitingPart{part: part{status: applied}}, health.InPlace, nil},
		"mark not known": {waitingPart{part: part{status: applied}, err: errors.New("disk")}, health.Unknown, []string{"disk"}},
		"undone itself":  {waitingPart{why: "Check it."}, health.NotApplied, nil},
		"no permission":  {part{err: fmt.Errorf("status: %w", fs.ErrPermission)}, health.NeedsAdministrator, []string{"status: " + fs.ErrPermission.Error()}},
		"other account":  {part{err: health.ErrNeedsOtherAccount}, health.NeedsOtherAccount, []string{health.ErrNeedsOtherAccount.Error()}},
		"missing":        {health.Missing(contract.UnitSSH, "not on a Mac"), health.NotAvailable, []string{"not on a Mac"}},
		"not applied":    {part{}, health.NotApplied, nil},
		"in place":       {part{status: applied, result: contract.Result{Checks: []contract.CheckResult{{Name: "service", OK: true}}}}, health.InPlace, nil},
		"changed":        {part{status: contract.Status{Applied: true, Drift: []string{"/etc/x: was changed"}}}, health.Changed, []string{"/etc/x: was changed"}},
		"failing": {
			part{status: applied, result: contract.Result{Checks: []contract.CheckResult{{Name: "service", Detail: "is not running"}}}},
			health.Failing, []string{"service: is not running"},
		},
		"administrator": {part{err: fmt.Errorf("status: %w", managed.ErrNeedsAdministrator)}, health.NeedsAdministrator, []string{"status: " + managed.ErrNeedsAdministrator.Error()}},
		"unreadable":    {part{err: errors.New("disk")}, health.Unknown, []string{"disk"}},
	} {
		got := health.Ask(t.Context(), tc.part)
		if got.State != tc.want || got.Unit != contract.UnitSSH || !slices.Equal(got.Findings, tc.findings) {
			t.Errorf("%s: %+v, want %s %q", name, got, tc.want, tc.findings)
		}
		if got.Healthy() != (tc.want == health.InPlace) {
			t.Errorf("%s: healthy = %t", name, got.Healthy())
		}
		if !slices.Contains(health.AllStates(), got.State) {
			t.Errorf("%s: %s is not in the list of the states", name, got.State)
		}
	}
}

// One bad part must not take the answers of the others away.
func TestAskAllGoesOnWhenAPartCannotBeRead(t *testing.T) {
	t.Parallel()
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	good := part{status: contract.Status{Applied: true}}
	parts := []health.Part{
		good,
		readsLike{status: func(context.Context) (contract.Status, error) { panic("index out of range") }},
		readsLike{status: func(context.Context) (contract.Status, error) {
			<-never // ignores its context
			return contract.Status{}, nil
		}},
		readsLike{status: func(ctx context.Context) (contract.Status, error) {
			<-ctx.Done()
			return contract.Status{}, ctx.Err()
		}},
		good,
	}
	want := []health.State{health.InPlace, health.Unknown, health.Unknown, health.Unknown, health.InPlace}
	findings := []error{nil, health.ErrFault, health.ErrNoAnswer, health.ErrNoAnswer, nil}
	got := health.AskAll(t.Context(), parts, 50*time.Millisecond)
	for i, r := range got {
		if r.State != want[i] || r.Unit != contract.UnitSSH {
			t.Errorf("part %d = %+v, want %s", i, r, want[i])
		}
		if findings[i] != nil && (len(r.Findings) != 1 || !strings.HasPrefix(r.Findings[0], findings[i].Error())) {
			t.Errorf("part %d says %q, want %q", i, r.Findings, findings[i])
		}
	}

	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if got := health.AskAll(stopped, []health.Part{good}, 0); got[0].State != health.Unknown {
		t.Errorf("after the end of the command = %+v", got)
	}
}
