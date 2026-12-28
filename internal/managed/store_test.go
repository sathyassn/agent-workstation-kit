package managed

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	labFile = "/etc/lab/kit.conf"
	labKey  = contract.StateKey("lab.swap")
)

// labFiles is a store of files below a folder of the test. A second one for the
// same folder stands for another process.
func labFiles(root string) *store {
	return newStore(newFileStore(platform.HostReader{Root: root}, []string{labFile}), func(key contract.StateKey) bool { return key == labFile })
}

func labSetting(m *memory) *store {
	return newStore(m, func(key contract.StateKey) bool { return key == labKey })
}

func labRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func put(t *testing.T, root, path, text string) {
	t.Helper()
	name := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// content are the files below root.
func content(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
		out[strings.TrimPrefix(path, root)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func wantContent(t *testing.T, when, root string, want map[string]string) {
	t.Helper()
	if got := content(t, root); !maps.Equal(got, want) {
		t.Errorf("%s: files = %q, want %q", when, got, want)
	}
}

func fileValue(t *testing.T, s *store) value {
	t.Helper()
	v, err := s.now(t.Context(), contract.StateKey(labFile))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func kitFile() live {
	return live{exists: true, data: []byte("kit\n"), mode: privateMode, owner: processOwner()}
}

// started is a run that wrote its file after it took its snapshot.
func started(t *testing.T, root string) contract.Snapshot {
	t.Helper()
	s := labFiles(root)
	st := step{store: s, key: contract.StateKey(labFile), from: fileValue(t, s), to: kitFile().value()}
	s.begin([]step{st})
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.put(t.Context(), st.key, st.to, st.from.digest()); err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestTakingARunBackKeepsWhatAPersonChanged(t *testing.T) {
	t.Parallel()
	for name, before := range map[string]string{"a file of the system": "system\n", "a new file": ""} {
		root := labRoot(t)
		back := map[string]string{}
		if before != "" {
			put(t, root, labFile, before)
			back[labFile] = before
		}
		snap := started(t, root)
		put(t, root, labFile, "mine\n")

		later := labFiles(root)
		if err := later.Restore(t.Context(), snap); !errors.Is(err, ErrEditedMeanwhile) || !strings.Contains(err.Error(), labFile) {
			t.Errorf("%s: restore = %v, want %v", name, err, ErrEditedMeanwhile)
		}
		wantContent(t, name+" after the refusal", root, map[string]string{labFile: "mine\n"})

		// The message says to take the file away. Then the same call goes on.
		if err := os.Remove(filepath.Join(root, labFile)); err != nil {
			t.Fatal(err)
		}
		if err := later.Restore(t.Context(), snap); err != nil {
			t.Errorf("%s: the second restore: %v", name, err)
		}
		wantContent(t, name+" at the end", root, back)
		again, err := later.Snapshot(t.Context())
		if err != nil || string(again.Data) != string(snap.Data) {
			t.Errorf("%s: the engine sees %s, want %s, %v", name, again.Data, snap.Data, err)
		}
	}
}

// memory is a provider with one value.
type memory struct {
	v value
	// faster is what a person sets right after a write. It can be nil.
	faster *value
	// late is how long a write takes until Read shows it. Before that it is old.
	late   time.Duration
	old    value
	showAt time.Time
}

func (m *memory) set(v value) error {
	m.old, m.showAt = m.v, time.Now().Add(m.late)
	m.v = v
	if m.faster != nil {
		m.v = *m.faster
	}
	return nil
}

func (*memory) Name() contract.StateProviderName { return contract.ProviderSysctl }

func (m *memory) Read(context.Context, contract.StateKey) (contract.State, error) {
	v := m.v
	if time.Now().Before(m.showAt) {
		v = m.old
	}
	if !v.set {
		return contract.State{}, platform.ErrStateNotSet
	}
	return contract.State{Value: v.text}, nil
}

func (m *memory) Write(_ context.Context, _ contract.StateKey, want contract.State) error {
	return m.set(value{set: true, text: want.Value})
}

func (m *memory) Unset(context.Context, contract.StateKey) error { return m.set(value{}) }

func (*memory) Snapshot(context.Context) (contract.Snapshot, error) { panic("not used") }
func (*memory) Restore(context.Context, contract.Snapshot) error    { panic("not used") }

func TestTakingARunBackKeepsASettingThatAPersonChanged(t *testing.T) {
	t.Parallel()
	for name, before := range map[string]value{"a value": {set: true, text: "60"}, "an empty value": {set: true}, "no value": {}} {
		m := &memory{v: before}
		s := labSetting(m)
		st := step{store: s, key: labKey, from: before, to: value{set: true, text: "10"}}
		s.begin([]step{st})
		snap, err := s.Snapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		m.v = value{set: true, text: "33"}
		if err := labSetting(m).Restore(t.Context(), snap); !errors.Is(err, ErrEditedMeanwhile) || m.v.text != "33" {
			t.Errorf("%s: restore = %v with %s, want %v", name, err, m.v, ErrEditedMeanwhile)
		}
		m.v = st.to
		if err := labSetting(m).Restore(t.Context(), snap); err != nil || m.v != before {
			t.Errorf("%s: restore = %v with %s, want %s", name, err, m.v, before)
		}
	}
}

// Between the preview and the write, somebody can be faster.
func TestAWriteLooksDirectlyBefore(t *testing.T) {
	t.Parallel()
	root := labRoot(t)
	put(t, root, labFile, "system\n")
	s := labFiles(root)
	was := fileValue(t, s).digest()
	put(t, root, labFile, "mine\n")
	for name, next := range map[string]value{"replace": kitFile().value(), "remove": {}} {
		if err := s.put(t.Context(), contract.StateKey(labFile), next, was); !errors.Is(err, ErrPlanChanged) {
			t.Errorf("%s = %v, want %v", name, err, ErrPlanChanged)
		}
		wantContent(t, name, root, map[string]string{labFile: "mine\n"})
	}
	m := &memory{v: value{set: true, text: "33"}}
	if err := labSetting(m).put(t.Context(), labKey, value{}, value{set: true, text: "60"}.digest()); !errors.Is(err, ErrPlanChanged) || m.v.text != "33" {
		t.Errorf("setting = %v with %s, want %v", err, m.v, ErrPlanChanged)
	}
}

// A provider has no lock, so somebody can set a value right after the write. The run
// and the safety timer say so, and the value stays.
func TestAWriteLooksAgainAfterwards(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		before, kit := value{set: true, text: "60"}, value{set: true, text: "10"}
		for name, faster := range map[string]value{"another value": {set: true, text: "33"}, "an empty value": {set: true}, "no value": {}} {
			m := &memory{v: before, faster: &faster}
			s := labSetting(m)
			if err := s.put(t.Context(), labKey, kit, before.digest()); !errors.Is(err, ErrEditedMeanwhile) || !strings.Contains(err.Error(), "it is "+faster.String()) {
				t.Errorf("%s: write = %v, want %v", name, err, ErrEditedMeanwhile)
			}
			m.v = kit
			err := s.WriteFrom(t.Context(), labKey, contract.State{Value: kit.encode()}, contract.State{Value: before.encode()})
			if !errors.Is(err, ErrEditedMeanwhile) || m.v != faster {
				t.Errorf("%s: the timer = %v with %s, want %v", name, err, m.v, ErrEditedMeanwhile)
			}
		}
	})
}

// Some systems show a new value only a moment after the write. Nobody changed
// anything then, so the run waits for it and never says that somebody did.
func TestAWriteWaitsUntilTheValueShows(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		before, kit := value{set: true, text: "60"}, value{set: true, text: "10"}
		for _, tc := range []struct {
			late, takes time.Duration
			want        error
		}{
			{0, 0, nil}, {100 * time.Millisecond, lookEvery, nil}, {lookFor - lookEvery, lookFor - lookEvery, nil}, {time.Minute, lookFor, ErrNotInPlace},
		} {
			for name, next := range map[string]value{"a value": kit, "no value": {}} {
				m := &memory{v: before, late: tc.late}
				start := time.Now()
				err := labSetting(m).put(t.Context(), labKey, next, before.digest())
				if !errors.Is(err, tc.want) || errors.Is(err, ErrEditedMeanwhile) || time.Since(start) != tc.takes {
					t.Errorf("%s after %s = %v in %s, want %v in %s", name, tc.late, err, time.Since(start), tc.want, tc.takes)
				}
			}
		}
		// Somebody who stops the run does not wait.
		ctx, cancel := context.WithTimeout(t.Context(), lookEvery/2)
		defer cancel()
		m := &memory{v: before, late: time.Minute}
		if err := labSetting(m).put(ctx, labKey, kit, before.digest()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a run that was stopped = %v, want %v", err, context.DeadlineExceeded)
		}
	})
}

func TestNoLinkInAParentFolderIsFollowed(t *testing.T) {
	t.Parallel()
	root := labRoot(t)
	put(t, root, "/elsewhere/kit.conf", "secret\n")
	s := labFiles(root)
	absent := fileValue(t, s).digest()
	if err := os.MkdirAll(filepath.Join(root, "/etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "/elsewhere"), filepath.Join(root, "/etc/lab")); err != nil {
		t.Fatal(err)
	}
	now, err := s.inner.(*fileStore).look(labFile)
	if err != nil || now.problem == "" || now.data != nil {
		t.Errorf("read through the link: %+v, %v", now, err)
	}
	there := live{exists: true, data: []byte("secret\n"), mode: privateMode, owner: processOwner()}.value().digest()
	for name, tc := range map[string]struct {
		next value
		was  contract.Digest
	}{
		"replace": {kitFile().value(), there}, "create": {kitFile().value(), absent}, "remove": {value{}, there},
	} {
		if err := s.put(t.Context(), contract.StateKey(labFile), tc.next, tc.was); !errors.Is(err, platform.ErrPathLink) {
			t.Errorf("%s through the link = %v, want %v", name, err, platform.ErrPathLink)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "/elsewhere/kit.conf")) //nolint:gosec // below the test's own folder
	if err != nil || string(data) != "secret\n" {
		t.Errorf("the file behind the link is %q, %v", data, err)
	}
}

func TestTheLinksOfAMacAreKnown(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"/etc/hosts": "/private/etc/hosts", "/var/db/x": "/private/var/db/x", "/tmp/x": "/private/tmp/x",
		"/private/etc/hosts": "/private/etc/hosts", "/Library/x": "/Library/x", "/etcetera/x": "/etcetera/x",
	} {
		if got := macPath(path); got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
}

func TestAfterACutOnlyTheOwnUnfinishedFilesGo(t *testing.T) {
	t.Parallel()
	root := labRoot(t)
	put(t, root, labFile, "system\n")
	s := labFiles(root)
	s.begin([]step{{store: s, key: contract.StateKey(labFile), to: kitFile().value()}})
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The cut comes between the new file and its name.
	files, ok := s.inner.(*fileStore)
	if !ok {
		t.Fatal("no files")
	}
	dir, base, err := files.place(labFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	if err := writeNew(dir, files.fresh(base), kitFile()); err != nil {
		t.Fatal(err)
	}
	other := labFiles(root)
	otherFiles, ok := other.inner.(*fileStore)
	if !ok || otherFiles.fresh(base) == files.fresh(base) {
		t.Fatalf("two runs use the same name %s", files.fresh(base))
	}
	stays := map[string]string{labFile: "system\n", "/etc/lab/.kit.conf.wskit-new": "not of this run\n", "/etc/lab/" + otherFiles.fresh(base): "of another run\n"}
	for path, text := range stays {
		put(t, root, path, text)
	}
	if err := labFiles(root).Restore(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	wantContent(t, "after the restore", root, stays)

	// A name that is taken is not used and not removed.
	was := fileValue(t, other).digest()
	if err := other.put(t.Context(), contract.StateKey(labFile), kitFile().value(), was); !errors.Is(err, fs.ErrExist) {
		t.Errorf("write over a file that is in the way = %v, want %v", err, fs.ErrExist)
	}
	wantContent(t, "after the refusal", root, stays)
}

func TestASnapshotOfAnotherProviderIsRefused(t *testing.T) {
	t.Parallel()
	s := labSetting(&memory{})
	if err := s.Restore(t.Context(), contract.Snapshot{Provider: contract.ProviderUFW}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Errorf("restore = %v", err)
	}
	if err := s.Restore(t.Context(), contract.Snapshot{Provider: contract.ProviderSysctl, Data: []byte("{")}); !errors.Is(err, platform.ErrCorruptSnapshot) {
		t.Errorf("restore = %v", err)
	}
	if err := s.Write(t.Context(), labKey, contract.State{Value: "x"}); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Errorf("a value without its mark = %v", err)
	}
	if err := s.Write(t.Context(), labKey, contract.State{Value: "=x"}); !errors.Is(err, ErrPart) {
		t.Errorf("a write without a step = %v", err)
	}
}
