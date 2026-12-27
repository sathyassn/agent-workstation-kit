package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// While Prepare looks at the machine, nobody else changes it. What it finds is in the
// point, and an error leaves no point.
func TestRecordPointAfterALookUnderTheLock(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	eng, _ := w.engine(t)
	other, _ := w.engine(t)
	seedAccountBaseline(t, w.journal)
	u := &testUnit{root: w.root}
	if err := eng.Apply(t.Context(), u, testPlan()); err != nil {
		t.Fatal(err)
	}
	busy := errors.New("something is not in place")
	spec := engine.PointSpec{Stage: contract.StageAuditAgent, Stable: true, Prepare: func(context.Context, *engine.PointSpec) error { return busy }}
	if _, err := eng.RecordPoint(t.Context(), spec); !errors.Is(err, busy) {
		t.Errorf("RecordPoint = %v, want the error of Prepare", err)
	}
	if points, err := eng.RestorePoints(t.Context()); err != nil || len(points) != 0 {
		t.Fatalf("after the error the points are %+v, %v", points, err)
	}

	view := sampleLinuxStateView()
	spec.Prepare = func(ctx context.Context, spec *engine.PointSpec) error {
		short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if p, err := other.RecordPoint(short, engine.PointSpec{Stage: contract.StageAudit}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("another command wrote %q while the machine was looked at (%v)", p.ID, err)
		}
		if _, err := other.RestorePoints(ctx); err != nil {
			t.Errorf("a command that only reads was kept out: %v", err)
		}
		spec.State = &view
		spec.AccountRefs = []engine.CrossAccountRef{{Account: "helper", Scope: contract.ScopeUser, Receipts: []contract.RunID{"a1b2c3d4"}}}
		return nil
	}
	got, err := eng.RecordPoint(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	want, err := engine.StateDigest(view)
	if err != nil {
		t.Fatal(err)
	}
	if got.StateDigest != want || len(got.AccountRefs) != 1 || len(got.Units) != 1 {
		t.Errorf("the point is %+v", got)
	}
}

// The units are compared while nobody else can change them.
func TestWayBackAsksUnderTheLock(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	eng, _ := w.engine(t)
	other, _ := w.engine(t)
	if _, err := eng.RecordPoint(t.Context(), engine.PointSpec{Stage: contract.StageAuditAgent, Stable: true}); err != nil {
		t.Fatal(err)
	}
	asked := false
	way, err := eng.WayBack(t.Context(), engine.PointStable, func(ctx context.Context) error {
		asked = true
		short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if p, err := other.RecordPoint(short, engine.PointSpec{Stage: contract.StageAudit}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("another command wrote %q during the question (%v)", p.ID, err)
		}
		return nil
	})
	if err != nil || !asked || !way.Point.Stable {
		t.Errorf("WayBack = %+v, %v, asked = %t", way, err, asked)
	}
	busy := errors.New("a change is open")
	if way, err := eng.WayBack(t.Context(), engine.PointStable, func(context.Context) error { return busy }); !errors.Is(err, busy) || way.Point.ID != "" {
		t.Errorf("WayBack = %+v, %v, want the error of the question", way, err)
	}
}

// Without the list for every account there is no point either.
func TestAPointWithoutThePublicListIsTakenBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	eng, _ := w.engine(t)
	spec := engine.PointSpec{Stage: contract.StageAuditAgent, Stable: true}
	first, err := eng.RecordPoint(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	// A folder with something in it stands where the list goes.
	list := filepath.Join(w.pubDir, "restore-points.json")
	if err := os.Remove(list); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(list, "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	if p, err := eng.RecordPoint(t.Context(), spec); err == nil {
		t.Errorf("RecordPoint = %+v without the public list", p)
	}
	if err := eng.PublishPoints(t.Context()); err == nil {
		t.Error("PublishPoints says nothing about the folder in its way")
	}
	points, err := eng.RestorePoints(t.Context())
	if err != nil || len(points) != 1 || points[0].ID != first.ID {
		t.Errorf("after the error the points are %+v, %v, want only %s", points, err, first.ID)
	}

	// The way is free again, and the journal says what the list has to say.
	if err := os.RemoveAll(list); err != nil {
		t.Fatal(err)
	}
	if err := eng.PublishPoints(t.Context()); err != nil {
		t.Fatal(err)
	}
	if exp, found, err := engine.ReadRestorePointsExport(w.pubDir); err != nil || !found || exp.Stable != first.ID {
		t.Errorf("the list is %+v, %t, %v", exp, found, err)
	}
}

func TestReadRestorePointsExport(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, found, err := engine.ReadRestorePointsExport(dir); found || err != nil {
		t.Errorf("without a list: %t, %v", found, err)
	}
	for name, text := range map[string]string{
		"no JSON":        "points",
		"another schema": `{"schema":"wskit.restore-points/9","points":[]}`,
		"a broken point": `{"schema":"wskit.restore-points/1","points":[{"schema":"wskit.restore-point/1","id":"../x"}]}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, "restore-points.json"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if exp, found, err := engine.ReadRestorePointsExport(dir); found || !errors.Is(err, engine.ErrCorruptRecord) {
			t.Errorf("%s: %+v, %t, %v", name, exp, found, err)
		}
	}
}
