package tools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func TestReadList(t *testing.T) {
	t.Parallel()
	list, err := ReadList()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Versions["node"]) != 2 || len(list.Versions[claudeTool]) != 1 {
		t.Errorf("versions = %v", list.Versions)
	}
	if _, err := older(list.MinVersion, list.MinVersion); err != nil {
		t.Errorf("min_version: %v", err)
	}
	notes, err := UndoNotes("")
	if err != nil {
		t.Fatal(err)
	}
	for name := range list.Versions {
		if !strings.Contains(strings.Join(notes, "\n"), name) {
			t.Errorf("the notes do not name %s: %v", name, notes)
		}
	}
}

func TestParseList(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		value string
		want  []string
	}{
		"one version":    {value: `"1.2.3"`, want: []string{"1.2.3"}},
		"two versions":   {value: `["1.2.3", "4.5.6"]`, want: []string{"1.2.3", "4.5.6"}},
		"with an option": {value: `{ version = "1.2.3", postinstall = "x" }`, want: []string{"1.2.3"}},
		"latest":         {value: `"latest"`},
		"a short number": {value: `"24"`},
		"no version":     {value: `{ postinstall = "x" }`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			list, err := parseList([]byte("[tools]\ngh = " + tc.value + "\n"))
			if (err != nil) != (tc.want == nil) || !slices.Equal(list.Versions["gh"], tc.want) {
				t.Errorf("versions = %v, error = %v", list.Versions["gh"], err)
			}
		})
	}
}

func TestOlder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		have, need string
		want       bool
	}{
		{"2026.10.16", "2026.10.17", true},
		{"2026.10.17", "2026.10.17", false},
		{"2026.9.30", "2026.10.1", true},
		{"2027.1.0", "2026.10.17", false},
	} {
		if got, err := older(tc.have, tc.need); err != nil || got != tc.want {
			t.Errorf("older(%s, %s) = %t, %v", tc.have, tc.need, got, err)
		}
	}
}

func TestToolsVerifyFailsWithoutMise(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	list, err := ReadList()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ConfigFilename)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append([]byte(fileHead), list.Text...), 0o600); err != nil {
		t.Fatal(err)
	}
	u := New("linux", home, func(context.Context) (string, error) { return "", nil }, func() Git { return Git{} }, nil)
	p, err := u.Plan(t.Context(), contract.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := u.Verify(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != contract.OutcomeFailed {
		t.Fatalf("outcome = %q, want %q (checks: %+v)", res.Outcome, contract.OutcomeFailed, res.Checks)
	}
	if !slices.ContainsFunc(res.Checks, func(c contract.CheckResult) bool {
		return !c.OK && strings.Contains(c.Detail, "mise is not installed")
	}) {
		t.Fatalf("checks do not name missing mise: %+v", res.Checks)
	}
}
