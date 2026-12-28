package platform

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestLinuxMemoryBytes(t *testing.T) {
	t.Parallel()
	got, err := linuxMemoryBytes("MemFree:  1 kB\nMemTotal:       16384 kB\n")
	if err != nil || got != 16384*1024 {
		t.Fatalf("memory = %d, %v; want 16 MiB", got, err)
	}
	for _, bad := range []string{"", "MemFree: 1 kB\n", "MemTotal: many kB\n", "MemTotal: 5\n"} {
		if got, err := linuxMemoryBytes(bad); err == nil {
			t.Errorf("memory of %q = %d, want an error", bad, got)
		}
	}
}

func TestReadMachineFacts(t *testing.T) {
	t.Parallel()
	facts, err := ReadMachineFacts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	family, version, _ := strings.Cut(facts.System, "-")
	if family == "" || version == "" || facts.Arch == "" || facts.Cores < 1 || facts.MemoryBytes < 1<<28 {
		t.Errorf("facts = %+v, want a release, an architecture, cores and memory", facts)
	}
	data, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if short, _, _ := strings.Cut(name, "."); len(short) > 3 && strings.Contains(string(data), short) {
		t.Error("the facts hold the machine's name")
	}
}
