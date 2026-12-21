package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// The interruption stress run of AC-4 and AC-6. The vpn revert runs as an
// engine transaction in a child process that is SIGKILLed at its Nth
// boundary, for N = 1, 2, ... until a run completes. After each kill the
// next start (engine Resume, or Apply when the kill came before the intent
// record) must end at the previous receipt. The route table is a file, so
// it survives the kill; the dead-man timer is a fake (EPC-015 ships the
// real one).
//
// The engine refuses a journal below a folder that is not owned by root or
// the user, which a sandbox that maps root to another uid breaks, so the
// run is opt-in. Run it outside any sandbox:
//
//	WSKIT_VPN_STRESS=1 GOMAXPROCS=2 go test -count=1 -run 'TestStress' -v ./internal/units/vpn/

const (
	envStressOn    = "WSKIT_VPN_STRESS"
	envStressDir   = "WSKIT_VPN_STRESS_DIR"
	envStressMode  = "WSKIT_VPN_STRESS_MODE"
	envStressKill  = "WSKIT_VPN_STRESS_KILL_AT"
	envStressPoint = "WSKIT_VPN_STRESS_KILL_POINT"
	stressRevert   = "revert"
	stressResume   = "resume"
	stressKilled   = "killed"
	stressDone     = "completed"
	stressBoot     = "boot-vpn-stress"
	stressMax      = 500
)

// fileTable is a RouteTable kept in one file, so a killed process leaves
// exactly the routes it had made.
type fileTable struct{ path string }

func (f fileTable) load() (map[netip.Prefix]bool, error) {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[netip.Prefix]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []netip.Prefix
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, err
	}
	out := map[netip.Prefix]bool{}
	for _, p := range list {
		out[p] = true
	}
	return out, nil
}

func (f fileTable) store(m map[netip.Prefix]bool) error {
	list := make([]netip.Prefix, 0, len(m))
	for p := range m {
		list = append(list, p)
	}
	b, err := json.Marshal(sortPrefixes(list))
	if err != nil {
		return err
	}
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}

func (f fileTable) Managed(context.Context) ([]netip.Prefix, error) {
	m, err := f.load()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Prefix, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	return sortPrefixes(out), nil
}

func (f fileTable) change(p netip.Prefix, add bool) error {
	m, err := f.load()
	if err != nil {
		return err
	}
	if add {
		m[p] = true
	} else {
		delete(m, p)
	}
	return f.store(m)
}

func (f fileTable) Add(_ context.Context, p netip.Prefix) error    { return f.change(p, true) }
func (f fileTable) Delete(_ context.Context, p netip.Prefix) error { return f.change(p, false) }
func (f fileTable) Protected(context.Context) (Protected, error)   { return Protected{}, nil }

// ownerTx writes files as the test user: the engine cannot chown to root
// in an unprivileged test.
type ownerTx struct{ contract.Tx }

func (t ownerTx) WriteFile(ctx context.Context, path string, data []byte, perm os.FileMode, _ contract.Owner) error {
	return t.Tx.WriteFile(ctx, path, data, perm, contract.Owner{UID: os.Getuid(), GID: os.Getgid()}) //nolint:wrapcheck // test double
}

// ownedUnit is the vpn unit applied through ownerTx.
type ownedUnit struct{ *Unit }

func (o ownedUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	return o.Unit.Apply(ctx, ownerTx{tx}, p)
}

// revertUnit runs the vpn unit's Revert of one receipt as an engine
// transaction, and verifies the routes and record it must reach.
type revertUnit struct {
	*Unit
	receipt contract.Receipt
	want    []netip.Prefix
}

func revertPlan(r contract.Receipt) contract.Plan {
	p := contract.Plan{
		ID: contract.PlanID("vpn-revert-" + string(r.RunID)), Unit: contract.UnitVPN, Changes: []contract.Change{},
		NonDefaults: []contract.ConfigKey{}, BlockedBy: []string{}, CannotUndo: []string{},
	}
	p.Digest, _ = planDigest(p)
	return p
}

func (r revertUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return revertPlan(r.receipt), nil
}

func (r revertUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return r.Revert(ctx, ownerTx{tx}, r.receipt)
}

func (r revertUnit) Verify(ctx context.Context, _ contract.Plan) (contract.Result, error) {
	res := contract.Result{Unit: contract.UnitVPN, Outcome: contract.OutcomeFailed}
	ok, err := r.reached(ctx)
	if ok {
		res.Outcome = contract.OutcomeVerified
	}
	return res, err
}

// reached reports whether the live routes, the record and the status file
// are what the previous receipt left.
func (r revertUnit) reached(ctx context.Context) (bool, error) {
	live, err := r.opts.Table.(RouteTable).Managed(ctx)
	if err != nil {
		return false, err
	}
	doc, ok, err := readResolved(ctx, r.opts.Files, r.paths.Resolved)
	if err != nil {
		return false, err
	}
	_, statusErr := r.opts.Files.ReadFile(ctx, r.paths.Status)
	if len(r.want) == 0 {
		return len(live) == 0 && !ok && errors.Is(statusErr, os.ErrNotExist), nil
	}
	return slices.Equal(live, r.want) && ok && slices.Equal(doc.prefixes(), r.want) && statusErr == nil, nil
}

// stressWorld is one test machine in dir: a root, a journal, a host lock
// and the route table file.
type stressWorld struct {
	dir   string
	table *platformtest.ProcessTable
	cont  *platformtest.Containment
}

func stressWorldAt(dir string) *stressWorld {
	table := platformtest.NewProcessTable(stressBoot)
	return &stressWorld{dir: dir, table: table, cont: platformtest.NewContainment(table)}
}

func (w *stressWorld) root() string    { return filepath.Join(w.dir, "root") }
func (w *stressWorld) journal() string { return filepath.Join(w.dir, "journal") }

func (w *stressWorld) unit(t testing.TB, src Source) *Unit {
	t.Helper()
	table := fileTable{path: filepath.Join(w.dir, "table.json")}
	files := RootedReader{Root: w.root()}
	prov, err := NewRouteProvider(OSLinux, table, files)
	if err != nil {
		t.Fatal(err)
	}
	u, err := New(Options{
		OS: OSLinux, Routes: prov, Table: table, DeadMan: &fakeDeadMan{log: &opLog{}}, Files: files,
		Sources: map[Kind]Source{KindDNS: src, KindSRV: src},
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (w *stressWorld) engine(t testing.TB, u *Unit, fault engine.FaultFunc) *engine.Engine {
	t.Helper()
	for _, p := range []string{u.paths.Resolved, u.paths.Status} {
		if err := os.MkdirAll(filepath.Join(w.root(), filepath.Dir(p)), 0o700); err != nil { //nolint:gosec // test temp root with fixed unit paths
			t.Fatal(err)
		}
	}
	self := w.table.Spawn()
	e, err := engine.New(engine.Options{
		JournalDir: w.journal(), HostLock: filepath.Join(w.dir, "host.lock"), Root: w.root(),
		Scope: contract.ScopeUser, Containment: w.cont, Inspector: w.table.Inspector(self),
		Providers: map[contract.StateProviderName]contract.StateProvider{ProviderRoutes: u.opts.Routes},
		Grace:     50 * time.Millisecond, KillWait: 50 * time.Millisecond, LockPoll: time.Millisecond,
		LookupEnv: func(string) (string, bool) { return "", false },
		Fault:     fault,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (w *stressWorld) record(t testing.TB) *engine.Record {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.journal(), "record.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var r engine.Record
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return &r
}

func (w *stressWorld) receipt(t testing.TB, id contract.RunID) *contract.Receipt {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.journal(), "receipts", string(id)+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var r contract.Receipt
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return &r
}

// stressCase is what the revert undoes: the configs applied in order, and
// the routes the revert of the last one must reach.
type stressCase struct {
	name    string
	applies int // 1: revert to no routes; 2: revert to the first apply
}

func stressConfig(withDB bool) map[contract.ConfigKey]string {
	cfg := map[contract.ConfigKey]string{
		KeyEnabled: "true", KeyProvider: string(ProviderIKEv2), KeyInterface: "xfrm7", KeyDestinations: "api",
		"network.vpn.destination.api.kind": string(KindDNS), "network.vpn.destination.api.targets": "api.example.org",
		"network.vpn.destination.api.check_port": "443",
	}
	if withDB {
		cfg[KeyDestinations] = "db, api"
		cfg["network.vpn.destination.db.kind"] = string(KindSRV)
		cfg["network.vpn.destination.db.targets"] = "_db._tcp.example.org"
		cfg["network.vpn.destination.db.check_port"] = "5432"
	}
	return cfg
}

func stressInputs(cfg map[contract.ConfigKey]string) contract.Inputs {
	return contract.Inputs{
		Config: cfg, Platform: contract.PlatformFacts{OS: OSLinux, Arch: "amd64", OSVersion: "test"},
		FormFactor: contract.FormFactorPortable, Topology: contract.TopologySeparate,
	}
}

// setup applies the case's configs through the engine in dir and saves the
// receipt to revert and the routes it must reach for the child.
func (c stressCase) setup(t *testing.T, dir string) {
	t.Helper()
	w := stressWorldAt(dir)
	src := &fakeSource{addrs: map[string][]netip.Addr{"api": {pub4(1), pub6(1)}, "db": {pub4(2), pub4(3)}}}
	var want []netip.Prefix
	for i := range c.applies {
		if i == 1 {
			src.addrs["api"] = []netip.Addr{pub4(4)}
		}
		u := w.unit(t, src)
		p, err := u.Plan(context.Background(), stressInputs(stressConfig(i == 0)))
		if err != nil {
			t.Fatal(err)
		}
		if err := w.engine(t, u, nil).Apply(context.Background(), ownedUnit{u}, p); err != nil {
			t.Fatalf("setup apply %d: %v", i+1, err)
		}
		if i == c.applies-2 {
			want, _ = u.opts.Table.(RouteTable).Managed(context.Background())
		}
	}
	rec := w.record(t)
	r := w.receipt(t, rec.RunID)
	if r == nil || r.Outcome != contract.OutcomeVerified {
		t.Fatalf("setup receipt: %+v", r)
	}
	writeJSON(t, filepath.Join(dir, "receipt.json"), r)
	writeJSON(t, filepath.Join(dir, "want.json"), want)
}

// privateTempDir returns a new temp folder that, like its parent, only the
// owner may write: the engine refuses a journal below a folder others could
// change, and a umask of 002 leaves t.TempDir group-writable.
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o700); err != nil { //nolint:gosec // a folder needs its search bit; 0700 is owner-only
			t.Fatal(err)
		}
	}
	return dir
}

func writeJSON(t testing.TB, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t testing.TB, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // the test's temp dir
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func (w *stressWorld) revertUnit(t testing.TB) revertUnit {
	t.Helper()
	var r contract.Receipt
	var want []netip.Prefix
	readJSON(t, filepath.Join(w.dir, "receipt.json"), &r)
	readJSON(t, filepath.Join(w.dir, "want.json"), &want)
	return revertUnit{Unit: w.unit(t, &fakeSource{}), receipt: r, want: want}
}

func (w *stressWorld) resolver(ru revertUnit) engine.Resolver {
	return func(context.Context, contract.UnitID) (contract.Unit, contract.Plan, error) {
		return ru, revertPlan(ru.receipt), nil
	}
}

// TestHelperVPNStressChild is not a test: it is the child process of the
// stress run. It runs one revert or resume and SIGKILLs itself at the Nth
// boundary or the first time it reaches a named one.
func TestHelperVPNStressChild(t *testing.T) {
	dir := os.Getenv(envStressDir)
	if dir == "" {
		t.Skip("child process of the vpn stress run")
	}
	n, _ := strconv.Atoi(os.Getenv(envStressKill))
	point := engine.Point(os.Getenv(envStressPoint))
	count := 0
	fault := func(p engine.Point) {
		count++
		if count == n || (point != "" && p == point) {
			_ = os.WriteFile(filepath.Join(dir, stressKilled), []byte(p), 0o600) //nolint:gosec // the parent test's temp dir
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	w := stressWorldAt(dir)
	ru := w.revertUnit(t)
	e := w.engine(t, ru.Unit, fault)
	var err error
	if os.Getenv(envStressMode) == stressResume {
		_, err = e.Resume(context.Background(), w.resolver(ru), engine.ResumeOptions{})
	} else {
		err = e.Apply(context.Background(), ru, revertPlan(ru.receipt))
	}
	if err != nil {
		t.Fatalf("child %s: %v", os.Getenv(envStressMode), err)
	}
	if err := os.WriteFile(filepath.Join(dir, stressDone), nil, 0o600); err != nil { //nolint:gosec // the parent test's temp dir
		t.Fatal(err)
	}
}

func runStressChild(t *testing.T, dir, mode string, env ...string) (engine.Point, bool) {
	t.Helper()
	_ = os.Remove(filepath.Join(dir, stressKilled))
	// #nosec G204,G702 -- re-runs this test binary.
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperVPNStressChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), append([]string{envStressDir + "=" + dir, envStressMode + "=" + mode}, env...)...)
	out, err := cmd.CombinedOutput()
	if _, statErr := os.Stat(filepath.Join(dir, stressDone)); statErr == nil {
		return "", true
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("child %s: %v\n%s", mode, err, out)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL { //nolint:misspell // Go API name
		t.Fatalf("child %s ended without SIGKILL: %v\n%s", mode, err, out)
	}
	p, err := os.ReadFile(filepath.Join(dir, stressKilled)) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	return engine.Point(p), false
}

// nextStart is what the next start does after a kill: resume, and apply
// the revert when there was nothing to resume and it had not finished.
func nextStart(t *testing.T, w *stressWorld) engine.ResumeAction {
	t.Helper()
	ru := w.revertUnit(t)
	e := w.engine(t, ru.Unit, nil)
	res, err := e.Resume(context.Background(), w.resolver(ru), engine.ResumeOptions{})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if res.Action == engine.ResumeNothing && !w.finished(t, ru) {
		if err := e.Apply(context.Background(), ru, revertPlan(ru.receipt)); err != nil {
			t.Fatalf("apply after a kill before the intent: %v", err)
		}
	}
	return res.Action
}

// finished reports whether the last engine run is the revert and closed
// with a verified receipt.
func (w *stressWorld) finished(t *testing.T, ru revertUnit) bool {
	t.Helper()
	rec := w.record(t)
	if rec == nil || rec.Status != engine.StatusIdle || rec.PlanID != revertPlan(ru.receipt).ID {
		return false
	}
	r := w.receipt(t, rec.RunID)
	return r != nil && r.Outcome == contract.OutcomeVerified
}

// assertReached checks the end state of every kill: the routes, record and
// status of the previous receipt, the engine record idle with a verified
// receipt for the revert, and the vpn unit's own Status clean.
func assertReached(t *testing.T, w *stressWorld, what string) string {
	t.Helper()
	ru := w.revertUnit(t)
	ok, err := ru.reached(context.Background())
	if err != nil || !ok {
		t.Fatalf("%s: previous receipt not reached (%v)", what, err)
	}
	if !w.finished(t, ru) {
		t.Fatalf("%s: engine record not idle with a verified revert receipt", what)
	}
	st, err := ru.Status(context.Background())
	if err != nil || st.Applied != (len(ru.want) > 0) || len(st.Drift) != 0 {
		t.Fatalf("%s: Status = %+v, %v", what, st, err)
	}
	if len(ru.want) == 0 {
		return "no routes, no files"
	}
	return fmt.Sprintf("%d of %d routes, record and status of the first apply", len(ru.want), len(ru.want))
}

func sortedKeys[K ~string, V any](m map[K]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, string(k))
	}
	sort.Strings(out)
	return out
}

func skipUnlessStress(t *testing.T) {
	t.Helper()
	if os.Getenv(envStressOn) != "1" || testing.Short() {
		t.Skip("stress run: set " + envStressOn + "=1 and run outside any sandbox")
	}
}

// TestStressKillRevertAtEveryBoundary kills the revert at each boundary in
// turn and checks that the next start ends at the previous receipt.
func TestStressKillRevertAtEveryBoundary(t *testing.T) {
	skipUnlessStress(t)
	for _, c := range []stressCase{{name: "revert to the first apply", applies: 2}, {name: "revert to no routes", applies: 1}} {
		t.Run(c.name, func(t *testing.T) {
			seen := map[engine.Point]int{}
			actions := map[engine.ResumeAction]int{}
			for n := 1; ; n++ {
				if n > stressMax {
					t.Fatal("revert never completed")
				}
				dir := privateTempDir(t)
				c.setup(t, dir)
				w := stressWorldAt(dir)
				point, completed := runStressChild(t, dir, stressRevert, envStressKill+"="+strconv.Itoa(n))
				if completed {
					t.Logf("run %2d: no kill; revert ran to the end: %s", n, assertReached(t, w, "uninterrupted revert"))
					t.Logf("%s: %d kills; points %v; next-start actions %v", c.name, n-1, sortedKeys(seen), actions)
					break
				}
				seen[point]++
				action := nextStart(t, w)
				actions[action]++
				what := "kill " + strconv.Itoa(n) + " at " + string(point)
				t.Logf("kill %2d at %-18s next start %-9s -> %s", n, point, action, assertReached(t, w, what))
			}
			for _, p := range []engine.Point{
				engine.PointAtomicTemp, engine.PointAtomicRenamed, engine.PointBackupEntry, engine.PointIntent,
				engine.PointStateBackup, engine.PointStateWrite, engine.PointMutation, engine.PointApplied,
				engine.PointVerified, engine.PointReceipt, engine.PointIdle,
			} {
				if seen[p] == 0 {
					t.Errorf("no kill at %s", p)
				}
			}
		})
	}
}

// TestStressKillRecoveryAtEveryBoundary kills the revert after its route
// write, then kills the recovering start at each of its boundaries in turn:
// recovery of a revert is itself safe to interrupt.
func TestStressKillRecoveryAtEveryBoundary(t *testing.T) {
	skipUnlessStress(t)
	c := stressCase{name: "revert to the first apply", applies: 2}
	seen := map[engine.Point]int{}
	for m := 1; ; m++ {
		if m > stressMax {
			t.Fatal("resume never completed")
		}
		dir := privateTempDir(t)
		c.setup(t, dir)
		w := stressWorldAt(dir)
		if _, completed := runStressChild(t, dir, stressRevert, envStressPoint+"="+string(engine.PointStateWrite)); completed {
			t.Fatal("revert was not killed after its route write")
		}
		point, completed := runStressChild(t, dir, stressResume, envStressKill+"="+strconv.Itoa(m))
		if completed {
			t.Logf("resume %2d: no kill; recovery ran to the end: %s", m, assertReached(t, w, "uninterrupted resume"))
			t.Logf("recovery: %d kills; points %v", m-1, sortedKeys(seen))
			break
		}
		seen[point]++
		action := nextStart(t, w)
		what := "resume kill " + strconv.Itoa(m) + " at " + string(point)
		t.Logf("resume kill %2d at %-18s next start %-9s -> %s", m, point, action, assertReached(t, w, what))
	}
	for _, p := range []engine.Point{
		engine.PointClaimed, engine.PointRestoreStart, engine.PointStateRestore, engine.PointRestoreEntry, engine.PointRestored,
	} {
		if seen[p] == 0 {
			t.Errorf("no kill at %s during recovery", p)
		}
	}
}
