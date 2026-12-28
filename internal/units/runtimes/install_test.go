package runtimes_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// Every folder that mise fills during an install counts as progress. mise 2026.12.7
// keeps a running download in invocation-downloads, in its cache.
func TestReceivedBytesSeesEveryFolderOfMise(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	host := runtimes.NewOSHost("linux", home)
	want := host.ReceivedBytes()
	if want != 0 {
		t.Fatalf("an empty home has %d bytes", want)
	}
	for _, name := range []string{
		".cache/mise/invocation-downloads/1/node.tar.gz",
		"Library/Caches/mise/invocation-downloads/1/node.tar.gz",
		".local/share/mise/downloads/node/node.tar.gz",
		".local/share/mise/installs/node/24/bin/node",
	} {
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("1234567"), 0o600); err != nil {
			t.Fatal(err)
		}
		want += 7
		if got := host.ReceivedBytes(); got != want {
			t.Errorf("after %s: %d bytes, want %d", name, got, want)
		}
	}
}
