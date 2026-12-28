package darwin_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// fixedRunner gives every call the same answer.
type fixedRunner platform.ExecResult

func (r fixedRunner) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult(r), nil
}

func TestSearchPrivacyExcluded(t *testing.T) {
	t.Parallel()
	const home = "/Users/lab"
	entries := []string{home + "/a & b", home + "/größe"}
	s := &darwin.SearchPrivacy{Runner: platformtest.NewSearchRunner(platformtest.SearchState{
		Lists: map[string][]string{darwin.DataVolume: entries},
	})}
	if got, err := s.Excluded(t.Context(), darwin.DataVolume); err != nil || !slices.Equal(got, entries) {
		t.Errorf("Excluded = (%q, %v), want %q", got, err, entries)
	}
	if got, err := s.Excluded(t.Context(), "/Volumes/Work"); err != nil || len(got) != 0 {
		t.Errorf("Excluded without a list = (%q, %v), want none", got, err)
	}
}

func TestSearchPrivacyExcludedErrors(t *testing.T) {
	t.Parallel()
	const head = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Exclusions</key>`
	for name, tc := range map[string]struct {
		res  platform.ExecResult
		want error
	}{
		"no administrator":     {platform.ExecResult{Stdout: "Must be root to run this command\n"}, darwin.ErrSearchListNeedsAdministrator},
		"mdutil fails":         {platform.ExecResult{ExitCode: 1, Stderr: "could not find path"}, darwin.ErrSearchListUnreadable},
		"nothing":              {platform.ExecResult{}, darwin.ErrSearchListUnreadable},
		"another format":       {platform.ExecResult{Stdout: "bplist00"}, darwin.ErrSearchListUnreadable},
		"cut off":              {platform.ExecResult{Stdout: head + "<array><string>/Users"}, darwin.ErrSearchListUnreadable},
		"list is no list":      {platform.ExecResult{Stdout: head + "<string>/a</string></dict></plist>"}, darwin.ErrSearchListUnreadable},
		"entry is not a path":  {platform.ExecResult{Stdout: head + "<array><integer>1</integer></array></dict></plist>"}, darwin.ErrSearchListUnreadable},
		"entry without a text": {platform.ExecResult{Stdout: head + "<array><string></string></array></dict></plist>"}, darwin.ErrSearchListUnreadable},
		"another key":          {platform.ExecResult{Stdout: strings.Replace(head, "Exclusions", "LeftOut", 1) + "<array/></dict></plist>"}, darwin.ErrSearchListUnreadable},
		"no end":               {platform.ExecResult{Stdout: head + "<array><string>/a</string></array></dict>"}, darwin.ErrSearchListUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &darwin.SearchPrivacy{Runner: fixedRunner(tc.res)}
			if got, err := s.Excluded(t.Context(), darwin.DataVolume); !errors.Is(err, tc.want) {
				t.Errorf("Excluded = (%q, %v), want %v", got, err, tc.want)
			}
		})
	}
}

// The settings of the search hold numbers that the kit does not use. None of them may
// keep it from reading the list. 18301422837409251457 is from macOS 26.5.2.
func TestSearchPrivacyReadsPastAnyNumber(t *testing.T) {
	t.Parallel()
	const text = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Number</key><integer>%s</integer><key>Exclusions</key><array><string>/a</string></array></dict></plist>`
	for number, readable := range map[string]bool{
		"18301422837409251457": true, "-1": true, " 7\n": true, "+7": true, "0x1F": true, "0XfE577FFA8C5A0C01": true,
		"340282366920938463463374607431768211455": true, "-170141183460469231731687303715884105728": true,
		"": false, "x": false, "1.5": false, "1_000": false, "0x": false, "0x-1": false, "12 13": false,
	} {
		s := &darwin.SearchPrivacy{Runner: fixedRunner{Stdout: fmt.Sprintf(text, number)}}
		got, err := s.Excluded(t.Context(), darwin.DataVolume)
		if readable && (err != nil || !slices.Equal(got, []string{"/a"})) {
			t.Errorf("with the number %q: (%q, %v)", number, got, err)
		}
		if !readable && !errors.Is(err, darwin.ErrSearchListUnreadable) {
			t.Errorf("with the number %q: %v, want %v", number, err, darwin.ErrSearchListUnreadable)
		}
	}
}

func TestSearchPrivacyOff(t *testing.T) {
	t.Parallel()
	const named = "/Volumes/Indexing disabled"
	for text, want := range map[string]bool{
		named + ":\n\tIndexing enabled. \n":               false,
		named + ":\n\tIndexing disabled.\n":               true,
		named + ":\n\tIndexing and searching disabled.\n": true,
		named + ": Indexing disabled.\n":                  true,
		"Spotlight server is disabled.\n":                 true,
		named + ":\n\tError: unknown indexing state.\n":   false,
	} {
		s := &darwin.SearchPrivacy{Runner: fixedRunner{Stdout: text}}
		if got, err := s.Off(t.Context(), named); err != nil || got != want {
			t.Errorf("Off for %q = (%t, %v), want %t", text, got, err, want)
		}
	}
}

func TestSearchPrivacyFound(t *testing.T) {
	t.Parallel()
	s := &darwin.SearchPrivacy{Runner: fixedRunner{Stdout: "42\n"}}
	if got, err := s.Found(t.Context(), "/Volumes/Work/code"); err != nil || got != 42 {
		t.Errorf("Found = (%d, %v), want 42", got, err)
	}
	for _, res := range []platform.ExecResult{{Stdout: ""}, {Stdout: "-1"}, {Stdout: "3", ExitCode: 1}} {
		s := &darwin.SearchPrivacy{Runner: fixedRunner(res)}
		if _, err := s.Found(t.Context(), "/"); !errors.Is(err, platform.ErrProviderCommandFailed) {
			t.Errorf("Found for %+v = %v, want ErrProviderCommandFailed", res, err)
		}
	}
}
