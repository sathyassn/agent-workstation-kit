package machineid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	macAnswer = "+-o J000AP  <class IOPlatformExpertDevice, id 0x100000000, registered>\n    {\n" +
		`      "IOPlatformSerialNumber" = "XXXX"` + "\n" + `      "IOPlatformUUID" = "00000000-1111-2222-3333-444444444444"` + "\n    }\n"
	linuxAnswer = "0123456789abcdef0123456789abcdef\n"
)

type answer string

func (a answer) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult{Stdout: string(a)}, nil
}

func machine(t *testing.T, text string) platform.HostReader {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, linuxFile), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return platform.HostReader{Root: root, Runner: answer(text), CheckTool: func(string) error { return nil }}
}

func TestReadTellsMachinesApart(t *testing.T) {
	t.Parallel()
	for goos, tc := range map[string]struct {
		text, id, old, other string
		bad                  []string
	}{
		platform.Linux: {linuxAnswer, "0123456789abcdef0123456789abcdef", "0123", "3210", []string{
			"", "uninitialized\n", strings.Repeat("0", 32), "0123456789ABCDEF0123456789ABCDEF", linuxAnswer + linuxAnswer,
		}},
		platform.Darwin: {macAnswer, "00000000-1111-2222-3333-444444444444", "00000000-", "00000001-", []string{
			"", macAnswer + macAnswer, strings.ReplaceAll(macAnswer, "UUID", "Name"), strings.ReplaceAll(macAnswer, "4444\"", "\""),
		}},
	} {
		got, err := Read(t.Context(), goos, machine(t, tc.text))
		if err != nil || len(got) != 64 {
			t.Fatalf("%s: Read = %q, %v", goos, got, err)
		}
		// Without the text before it, the checksum could be compared with that of
		// another program.
		sum := sha256.Sum256([]byte("agent-workstation-kit restore point 1\n" + tc.id))
		if want := contract.Digest(hex.EncodeToString(sum[:])); got != want {
			t.Errorf("%s: Read = %s, want the checksum with the text of the kit %s", goos, got, want)
		}
		if again, err := Read(t.Context(), goos, machine(t, tc.text)); err != nil || again != got {
			t.Errorf("%s: the second answer is %q, %v, and the first was %q", goos, again, err, got)
		}
		if other, err := Read(t.Context(), goos, machine(t, strings.Replace(tc.text, tc.old, tc.other, 1))); err != nil || other == got {
			t.Errorf("%s: another machine = %q, %v", goos, other, err)
		}
		for _, text := range tc.bad {
			if got, err := Read(t.Context(), goos, machine(t, text)); !errors.Is(err, ErrUnknown) || got != "" {
				t.Errorf("%s: Read of %q = %q, %v", goos, text, got, err)
			}
		}
	}
	if _, err := Read(t.Context(), "plan9", platform.HostReader{}); !errors.Is(err, ErrUnknown) {
		t.Errorf("another system: %v", err)
	}
	if _, err := Read(t.Context(), platform.Linux, platform.HostReader{Root: t.TempDir()}); !errors.Is(err, ErrUnknown) {
		t.Errorf("without the file: %v", err)
	}
}

// The machine that runs the tests answers too. Its identity is not printed.
func TestReadOnThisMac(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Darwin {
		t.Skip("a container can be without an identity")
	}
	got, err := Read(t.Context(), runtime.GOOS, platform.HostReader{})
	if err != nil || len(got) != 64 {
		t.Errorf("Read = %d characters, %v", len(got), err)
	}
}
