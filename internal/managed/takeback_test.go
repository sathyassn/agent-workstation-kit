package managed

import (
	"context"
	"errors"
	"path"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Another process puts a file back that it knows no step of, but only over the
// content that it names.
func TestWriteFromAnotherProcess(t *testing.T) {
	t.Parallel()
	root := labRoot(t)
	put(t, root, labFile, "from the kit")
	s := labFiles(root)
	was := contract.State{Value: fileValue(t, s).encode()}
	put(t, root, labFile, "from a person")
	if err := s.WriteFrom(t.Context(), labFile, was, contract.State{}); !errors.Is(err, ErrPlanChanged) {
		t.Errorf("WriteFrom over the work of a person = %v, want ErrPlanChanged", err)
	}
	wantContent(t, "after a refusal", root, map[string]string{labFile: "from a person"})

	put(t, root, labFile, "from the kit")
	if err := s.WriteFrom(t.Context(), labFile, was, contract.State{}); err != nil {
		t.Fatal(err)
	}
	wantContent(t, "after the write", root, map[string]string{})
	if err := s.WriteFrom(t.Context(), labFile, contract.State{}, was); err != nil {
		t.Fatal(err)
	}
	wantContent(t, "after the next write", root, map[string]string{labFile: "from the kit"})
	if err := s.WriteFrom(t.Context(), labFile, contract.State{Value: "no mark"}, was); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Errorf("WriteFrom with a broken value = %v, want ErrInvalidStateValue", err)
	}
}

// A new file that the cut run left goes. One of another run and the work of a person
// stay.
func TestRemoveUnfinishedRemovesOnlyWhatTheRunLeft(t *testing.T) {
	t.Parallel()
	root := labRoot(t)
	s, other := labFiles(root), labFiles(root)
	files, ok := s.inner.(*fileStore)
	if !ok {
		t.Fatalf("%T holds no files", s.inner)
	}
	others, ok := other.inner.(*fileStore)
	if !ok || others.token == files.token {
		t.Fatalf("two runs have the same mark %q", files.token)
	}
	s.begin([]step{{store: s, key: labFile, to: value{set: true}}})
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	beside := func(f *fileStore) string { return path.Join(path.Dir(labFile), f.fresh(path.Base(labFile))) }
	put(t, root, labFile, "from a person")
	put(t, root, beside(files), "half of a fi")
	put(t, root, beside(others), "of another run")
	// Another process has another mark, and it cleans up with the one of the snapshot.
	for range 2 {
		if err := labFiles(root).RemoveUnfinished(snap); err != nil {
			t.Fatal(err)
		}
	}
	wantContent(t, "after the cleaning", root, map[string]string{labFile: "from a person", beside(others): "of another run"})
}

// All parts have a provider with the name files, and parts can share the one for
// services. A snapshot that reaches the wrong part changes nothing there.
func TestASnapshotOfAnotherPartIsRefused(t *testing.T) {
	t.Parallel()
	const otherFile, otherKey = "/etc/other/kit.conf", contract.StateKey("other.swap")
	root := labRoot(t)
	m := &memory{v: value{set: true, text: "60"}}
	part := func(id contract.UnitID, path string, key contract.StateKey) *Unit {
		u, err := New(Options{
			Unit: id, Dir: "/var/lib/kit/" + id.String(), Paths: []string{labFile, path}, Host: platform.HostReader{Root: root},
			Providers: []contract.StateProvider{m}, Keys: []contract.StateKey{key},
			Want: func(context.Context, contract.Inputs) (Want, error) { return Want{}, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	one, other := part(contract.UnitSSH, "/etc/lab/more.conf", labKey), part(contract.UnitFirewall, otherFile, otherKey)
	kit := kitFile().value()
	other.begin([]step{
		{store: other.filed, key: labFile, to: kit}, {store: other.filed, key: otherFile, to: kit},
		{store: other.settings[0], key: otherKey, from: m.v, to: value{set: true, text: "10"}},
	})
	files, err := other.filed.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	setting, err := other.settings[0].Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	m.v = value{set: true, text: "10"}
	left := map[string]string{}
	for _, name := range []string{labFile, otherFile} {
		unfinished := path.Join(path.Dir(name), other.files.fresh(path.Base(name)))
		left[unfinished] = "half of a fi"
		put(t, root, unfinished, left[unfinished])
	}
	for name, err := range map[string]error{
		"cleaning":              one.filed.RemoveUnfinished(files),
		"taking the files back": one.filed.Restore(t.Context(), files),
		"taking a setting back": one.settings[0].Restore(t.Context(), setting),
		"writing a file":        one.filed.WriteFrom(t.Context(), otherFile, contract.State{}, contract.State{Value: kit.encode()}),
		"writing a setting":     one.settings[0].WriteFrom(t.Context(), otherKey, contract.State{Value: m.v.encode()}, contract.State{}),
	} {
		if !errors.Is(err, ErrPart) {
			t.Errorf("%s = %v, want %v", name, err, ErrPart)
		}
	}
	wantContent(t, "after the refusals", root, left)
	if m.v.text != "10" {
		t.Errorf("setting = %s, want the one of the other part", m.v)
	}
	if err := errors.Join(other.filed.RemoveUnfinished(files), other.settings[0].Restore(t.Context(), setting)); err != nil || m.v.text != "60" {
		t.Errorf("the own part = %v with %s", err, m.v)
	}
	wantContent(t, "after the own part", root, map[string]string{})
}

func TestRemoveUnfinishedRefusesASnapshotItCannotRead(t *testing.T) {
	t.Parallel()
	s := labFiles(labRoot(t))
	for _, c := range []struct {
		from contract.Snapshot
		want error
	}{
		{contract.Snapshot{Provider: contract.ProviderSysctl, Data: []byte(`{}`)}, platform.ErrSnapshotProviderMismatch},
		{contract.Snapshot{Provider: contract.ProviderFiles, Data: []byte(`{"other":1}`)}, platform.ErrCorruptSnapshot},
	} {
		if err := s.RemoveUnfinished(c.from); !errors.Is(err, c.want) {
			t.Errorf("RemoveUnfinished(%s) = %v, want %v", c.from.Data, err, c.want)
		}
	}
}

func TestStoreForwardsOomdIntermediateStates(t *testing.T) {
	t.Parallel()
	prov := linux.NewOomdServiceProvider(nil, "")
	s := newStore(prov, func(k contract.StateKey) bool { return k == linux.OomdServiceStateKey })
	from := (value{set: true, text: linux.OomdStateEnabledRuntimeInactive}).encode()
	to := (value{set: true, text: linux.OomdStateEnabledActive}).encode()
	wantMid := (value{set: true, text: linux.OomdStateEnabledInactive}).encode()

	got := s.IntermediateStates(linux.OomdServiceStateKey, from, to)
	if !slices.Contains(got, wantMid) {
		t.Fatalf("store.IntermediateStates = %q, want encoded %q", got, wantMid)
	}
	if unowned := s.IntermediateStates("other.service", from, to); len(unowned) != 0 {
		t.Fatalf("unowned key returned intermediate states: %q", unowned)
	}
	s.begin([]step{{
		store: s,
		key:   linux.OomdServiceStateKey,
		from:  value{set: true, text: linux.OomdStateEnabledRuntimeInactive},
		to:    value{set: true, text: linux.OomdStateEnabledActive},
	}})
	if len(s.planned) != 1 || !slices.Contains(s.planned[0].Writes, (value{set: true, text: linux.OomdStateEnabledInactive}).digest()) {
		t.Fatalf("planned writes missing intermediate digest: %+v", s.planned)
	}
}
