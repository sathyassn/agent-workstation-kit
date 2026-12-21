package vpn

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func sampleStatus(now time.Time) PublishedStatus {
	return PublishedStatus{
		Schema: StatusSchema, State: StateDegraded, Updated: now, Provider: ProviderIKEv2,
		RoutesWanted: 3, RoutesPresent: 2,
		Destinations: []DestinationStatus{
			{Name: "api", Kind: KindDNS, Routes: 2, Present: 2},
			{Name: "db", Kind: KindSRV, Routes: 1, Present: 0},
		},
	}
}

// TestStatusSchemaRoundTrip covers AC-3: the writer's output is exactly
// what the reader accepts.
func TestStatusSchemaRoundTrip(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	b, err := EncodeStatus(sampleStatus(now))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := DecodeStatus(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.State != StateDegraded || got.RoutesPresent != 2 || !got.Updated.Equal(now) {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if _, err := DecodeStatus(mustEncode(t, UnknownStatus())); err != nil {
		t.Fatalf("unknown status must round trip: %v", err)
	}
}

func mustEncode(t *testing.T, s PublishedStatus) []byte {
	t.Helper()
	b, err := EncodeStatus(s)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return b
}

func TestStatusWriterRefusesBadStatus(t *testing.T) {
	now := time.Now()
	edits := map[string]func(*PublishedStatus){
		"schema":           func(s *PublishedStatus) { s.Schema = "other/1" },
		"state":            func(s *PublishedStatus) { s.State = "sideways" },
		"no time":          func(s *PublishedStatus) { s.Updated = time.Time{} },
		"provider":         func(s *PublishedStatus) { s.Provider = "pptp" },
		"negative":         func(s *PublishedStatus) { s.RoutesPresent = -1 },
		"present > wanted": func(s *PublishedStatus) { s.RoutesPresent = 4 },
		"over cap":         func(s *PublishedStatus) { s.RoutesWanted = MaxRoutesLimit + 1 },
		"nil list":         func(s *PublishedStatus) { s.Destinations = nil },
		"bad name":         func(s *PublishedStatus) { s.Destinations[0].Name = "Bad Name" },
		"bad kind":         func(s *PublishedStatus) { s.Destinations[0].Kind = "command" },
		"unsorted":         func(s *PublishedStatus) { s.Destinations[0], s.Destinations[1] = s.Destinations[1], s.Destinations[0] },
		"dest counts":      func(s *PublishedStatus) { s.Destinations[1].Present = 2 },
		"totals":           func(s *PublishedStatus) { s.RoutesWanted = 3; s.Destinations[0].Routes = 1 },
	}
	for name, edit := range edits {
		s := sampleStatus(now)
		edit(&s)
		if _, err := EncodeStatus(s); !errors.Is(err, ErrStatusSchema) {
			t.Fatalf("%s: writer accepted: %v", name, err)
		}
	}
}

func TestStatusReaderRefusesBadInput(t *testing.T) {
	good := string(mustEncode(t, sampleStatus(time.Now())))
	bad := map[string]string{
		"extra field":  strings.Replace(good, `"schema"`, `"extra":1,"schema"`, 1),
		"float count":  strings.Replace(good, `"routes_wanted":3`, `"routes_wanted":3.5`, 1),
		"huge number":  strings.Replace(good, `"routes_wanted":3`, `"routes_wanted":1e999`, 1),
		"string count": strings.Replace(good, `"routes_wanted":3`, `"routes_wanted":"3"`, 1),
		"trailing":     good + "{}",
		"truncated":    good[:len(good)/2],
		"null":         "null",
		"empty":        "",
		"oversize":     strings.Repeat(" ", maxStatusBytes+1),
	}
	for name, in := range bad {
		if _, err := DecodeStatus([]byte(in)); !errors.Is(err, ErrStatusSchema) {
			t.Fatalf("%s: reader accepted: %v", name, err)
		}
	}
}

func writeStatus(t *testing.T, dir string, b []byte, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, "vpn-status.json")
	if err := os.WriteFile(path, b, perm); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	return path
}

func TestReadStatusFile(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	dir := t.TempDir()
	path := writeStatus(t, dir, mustEncode(t, sampleStatus(now)), 0o644)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	uid := fi.Sys().(*syscall.Stat_t).Uid
	opts := ReadOptions{Now: func() time.Time { return now.Add(time.Minute) }, OwnerUID: uid}

	got, err := ReadStatusFile(path, opts)
	if err != nil || got.State != StateDegraded {
		t.Fatalf("good file: %+v %v", got, err)
	}

	stale := opts
	stale.Now = func() time.Time { return now.Add(DefaultStatusMaxAge + time.Second) }
	if got, err := ReadStatusFile(path, stale); err != nil || got.State != StateUnknown {
		t.Fatalf("stale file must read unknown: %+v %v", got, err)
	}

	if got, err := ReadStatusFile(filepath.Join(dir, "missing.json"), opts); err != nil || got.State != StateUnknown {
		t.Fatalf("missing file must read unknown: %+v %v", got, err)
	}

	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if got, err := ReadStatusFile(link, opts); !errors.Is(err, ErrStatusUnsafe) || got.State != StateUnknown {
		t.Fatalf("symlink must be refused: %+v %v", got, err)
	}

	wrongOwner := opts
	wrongOwner.OwnerUID = uid + 1
	if _, err := ReadStatusFile(path, wrongOwner); !errors.Is(err, ErrStatusUnsafe) {
		t.Fatalf("wrong owner must be refused: %v", err)
	}

	writable := writeStatus(t, t.TempDir(), mustEncode(t, sampleStatus(now)), 0o666)
	if _, err := ReadStatusFile(writable, opts); !errors.Is(err, ErrStatusUnsafe) {
		t.Fatalf("world-writable file must be refused: %v", err)
	}

	if _, err := ReadStatusFile(dir, opts); !errors.Is(err, ErrStatusUnsafe) {
		t.Fatalf("directory must be refused: %v", err)
	}

	malformed := writeStatus(t, t.TempDir(), []byte(`{"schema":"x"}`), 0o644)
	if got, err := ReadStatusFile(malformed, opts); !errors.Is(err, ErrStatusSchema) || got.State != StateUnknown {
		t.Fatalf("malformed file must read unknown with an error: %+v %v", got, err)
	}
}
