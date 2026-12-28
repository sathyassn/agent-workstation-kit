package heavyjob

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := openStore(dir, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func join(t *testing.T, s *Store, name string, readsPressure bool) *ticket {
	t.Helper()
	tk, err := s.join(t.Context(), name, readsPressure)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tk.file.Close() })
	return tk
}

func mustStart(t *testing.T, s *Store, tk *ticket, limit int) {
	t.Helper()
	if blocked, running, err := s.tryStart(t.Context(), tk, limit, LevelNormal); err != nil || blocked != blockedNot {
		t.Fatalf("%s: blocked %q by %v (%v), want a start", tk.entry.Name, blocked, running, err)
	}
}

func wantBlocked(t *testing.T, s *Store, tk *ticket, limit int, level Level, want blocker) {
	t.Helper()
	if blocked, _, err := s.tryStart(t.Context(), tk, limit, level); err != nil || blocked != want {
		t.Fatalf("%s: blocked %q (%v), want %q", tk.entry.Name, blocked, err, want)
	}
}

func wantClaim(t *testing.T, s *Store, tk *ticket, settle time.Duration, want bool) {
	t.Helper()
	if got, err := s.claimStop(t.Context(), tk, settle); err != nil || got != want {
		t.Fatalf("%s: must stop = %v (%v), want %v", tk.entry.Name, got, err, want)
	}
}

func makeSilent(t *testing.T, tk *ticket) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(tk.path, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestStartFollowsPressureAndLimit(t *testing.T) {
	t.Parallel()
	s := testStore(t, stateDir(t))
	first := join(t, s, "first", true)
	wantBlocked(t, s, first, 2, LevelWarn, blockedPressure)
	wantBlocked(t, s, first, 2, LevelCritical, blockedPressure)
	mustStart(t, s, first, 2)
	second := join(t, s, "second", true)
	mustStart(t, s, second, 2)
	third := join(t, s, "third", true)
	wantBlocked(t, s, third, 2, LevelNormal, blockedFull)
	if err := s.leave(t.Context(), first, false); err != nil {
		t.Fatal(err)
	}
	mustStart(t, s, third, 2)
}

// Many runners ask at the same moment: exactly as many start as the limit
// allows.
func TestSimultaneousRunnersNeverExceedTheLimit(t *testing.T) {
	t.Parallel()
	const runners, limit = 12, 2
	dir := stateDir(t)
	tickets := make([]*ticket, runners)
	stores := make([]*Store, runners)
	for i := range runners {
		stores[i] = testStore(t, dir)
		tickets[i] = join(t, stores[i], "job", true)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	started := 0
	begin := make(chan struct{})
	for i := range runners {
		wg.Go(func() {
			<-begin
			for {
				blocked, _, err := stores[i].tryStart(context.Background(), tickets[i], limit, LevelNormal)
				if err != nil {
					t.Errorf("tryStart: %v", err)
					return
				}
				if blocked == blockedNot {
					mu.Lock()
					started++
					mu.Unlock()
				}
				if blocked != blockedQueue {
					return
				}
			}
		})
	}
	close(begin)
	wg.Wait()
	if started != limit {
		t.Fatalf("%d jobs started at once, want %d", started, limit)
	}
}

func TestSimultaneousFirstRunnersCreateTheFolderOnce(t *testing.T) {
	t.Parallel()
	dir := stateDir(t)
	var wg sync.WaitGroup
	arrivals := make(chan uint64, 8)
	for range cap(arrivals) {
		wg.Go(func() {
			s, err := openStore(dir, time.Minute)
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			tk, err := s.join(context.Background(), "job", true)
			if err != nil {
				t.Errorf("join: %v", err)
				return
			}
			t.Cleanup(func() { _ = tk.file.Close() })
			arrivals <- tk.entry.Arrival
		})
	}
	wg.Wait()
	close(arrivals)
	seen := map[uint64]bool{}
	for a := range arrivals {
		if seen[a] {
			t.Errorf("two runners got the place %d", a)
		}
		seen[a] = true
	}
}

// A runner that was killed while its job ran does not count, and its file
// goes away.
func TestCrashedRunnerDoesNotCount(t *testing.T) {
	t.Parallel()
	dir := stateDir(t)
	kill := startHelper(t, helperRuns, dir)
	s := testStore(t, dir)
	tk := join(t, s, "next", true)
	wantBlocked(t, s, tk, 1, LevelNormal, blockedFull)
	kill()
	mustStart(t, s, tk, 1)
	// The store resolves its folder, and on macOS /tmp and /var are links.
	if files := jobFiles(t, s.dir); len(files) != 1 || files[0] != tk.path {
		t.Fatalf("files after the crash = %v, want only %s", files, tk.path)
	}
}

// Only a file that a runner made is removed. Everything else in the folder
// belongs to somebody else.
func TestOtherFilesInTheFolderStay(t *testing.T) {
	t.Parallel()
	dir := stateDir(t)
	s := testStore(t, dir)
	number := strings.Repeat("0", arrivalDigits-1) + "7"
	others := []string{"job-mine.json", "job-7.json", "job-" + number + "-x.json", "job-" + number + ".json.bak", "job--.json"}
	for _, name := range others {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "job-"+number+".json")
	if err := os.Symlink(filepath.Join(dir, others[0]), link); err != nil {
		t.Fatal(err)
	}
	dead := filepath.Join(dir, "job-"+number+"-41.json")
	if err := os.WriteFile(dead, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustStart(t, s, join(t, s, "next", true), 1)
	for _, name := range append(others, filepath.Base(link)) {
		if !exists(filepath.Join(dir, name)) {
			t.Errorf("%s was removed", name)
		}
	}
	if exists(dead) {
		t.Error("the file of a dead runner is still there")
	}
}

func TestMemoryStopNamesTheStoppedJob(t *testing.T) {
	t.Parallel()
	dir := stateDir(t)
	if why, err := MemoryStop(dir, []int{41}, time.Time{}); why != "" || err != nil {
		t.Fatalf("without a log: %q, %v", why, err)
	}
	s := testStore(t, dir)
	at := time.Now()
	if err := s.appendLog(stopRecord{Time: at, Event: "stopping", Name: "make", RunnerPID: 41}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		runners []int
		since   time.Time
		stopped bool
	}{
		{[]int{40, 41}, at.Add(-time.Minute), true},
		{[]int{42}, at.Add(-time.Minute), false},
		{[]int{41}, at.Add(time.Minute), false},
	} {
		why, err := MemoryStop(dir, tc.runners, tc.since)
		if err != nil || strings.Contains(why, "stopped make, because memory was critically short") != tc.stopped {
			t.Errorf("runners %v since %s: %q, %v; want stopped %t", tc.runners, tc.since, why, err, tc.stopped)
		}
	}
}

// A runner that was killed while it held the gate does not lock the others
// out.
func TestCrashAtTheGateBlocksNobody(t *testing.T) {
	t.Parallel()
	dir := stateDir(t)
	kill := startHelper(t, helperGate, dir)
	s := testStore(t, dir)
	short, cancel := context.WithTimeout(t.Context(), 5*testPoll)
	defer cancel()
	if _, err := s.join(short, "early", true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("join while the gate is held: %v, want a timeout", err)
	}
	kill()
	mustStart(t, s, join(t, s, "next", true), 1)
}

func TestLongestWaitingJobGoesFirst(t *testing.T) {
	t.Parallel()
	s := testStore(t, stateDir(t))
	first, second := join(t, s, "first", true), join(t, s, "second", true)
	wantBlocked(t, s, second, 1, LevelNormal, blockedQueue)

	// A suspended runner is alive but silent. It must not hold up the queue.
	makeSilent(t, first)
	mustStart(t, s, second, 1)
}

func TestOnlyTheNewestJobIsStopped(t *testing.T) {
	t.Parallel()
	s := testStore(t, stateDir(t))
	older, newer := join(t, s, "older", true), join(t, s, "newer", true)
	mustStart(t, s, older, 3)
	mustStart(t, s, newer, 3)
	waiting := join(t, s, "waiting", true)

	wantClaim(t, s, waiting, 0, false)
	wantClaim(t, s, older, 0, false)
	wantClaim(t, s, newer, 0, true)
	// While the newest is being stopped, nobody else stops a job.
	wantClaim(t, s, older, 0, false)

	// The freed memory gets time to show before the next job is stopped.
	if err := s.leave(t.Context(), newer, true); err != nil {
		t.Fatal(err)
	}
	wantClaim(t, s, older, time.Hour, false)
	wantClaim(t, s, older, 0, true)
}

// The runners that can act decide among themselves: one that cannot read the
// pressure, or that is suspended, must not keep the others from acting.
func TestRunnersThatCannotActArePassedOver(t *testing.T) {
	t.Parallel()
	s := testStore(t, stateDir(t))
	able, blind, silent := join(t, s, "able", true), join(t, s, "blind", false), join(t, s, "silent", true)
	for _, tk := range []*ticket{able, blind, silent} {
		mustStart(t, s, tk, 3)
	}
	wantClaim(t, s, able, 0, false)
	makeSilent(t, silent)
	wantClaim(t, s, able, 0, true)
}

// A living runner whose file cannot be understood, such as one of a later
// version, counts as a running job and is never taken for the newest.
func TestUnknownEntryOfALivingRunnerCounts(t *testing.T) {
	t.Parallel()
	s := testStore(t, stateDir(t))
	strange := join(t, s, "strange", true)
	if err := os.WriteFile(strange.path, []byte(`{"schema_version": 99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	next := join(t, s, "next", true)
	wantBlocked(t, s, next, 1, LevelNormal, blockedFull)
	mustStart(t, s, next, 2)
	wantClaim(t, s, next, 0, true)
}

func TestUnsafeStateFolderIsRefused(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // the unsafe mode under test
		t.Fatal(err)
	}
	if _, err := openStore(dir, time.Minute); !errors.Is(err, ErrStore) {
		t.Errorf("a folder that others can write: %v, want ErrStore", err)
	}
	if _, err := openStore("relative", time.Minute); !errors.Is(err, ErrStore) {
		t.Errorf("a relative folder: %v, want ErrStore", err)
	}
}

func TestSnapshotListsLiveJobsAndCreatesNothing(t *testing.T) {
	t.Parallel()
	dir := stateDir(t)
	snap, err := ReadSnapshot(t.Context(), dir)
	if err != nil || len(snap.Running)+len(snap.Waiting) != 0 {
		t.Fatalf("snapshot without a folder = %+v (%v), want empty", snap, err)
	}
	if exists(dir) {
		t.Fatal("looking at the jobs created the state folder")
	}
	s := testStore(t, dir)
	mustStart(t, s, join(t, s, "a", true), 1)
	join(t, s, "b", true)
	join(t, s, "c", true)
	if snap, err = ReadSnapshot(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range append(snap.Running, snap.Waiting...) {
		names = append(names, e.Name+" "+string(e.State))
	}
	if got := strings.Join(names, ", "); got != "a running, b waiting, c waiting" {
		t.Fatalf("snapshot = %s", got)
	}
}
