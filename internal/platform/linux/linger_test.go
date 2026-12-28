package linux_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestProgramsWithoutASignIn(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools, err := platformtest.NewAccountTools(root, false)
	if err != nil {
		t.Fatal(err)
	}
	p, key, on := linux.LingerProvider{Host: tools.Host()}, linux.LingerKey("admin"), contract.State{Value: linux.LingerOn}

	if _, err := p.Read(t.Context(), key); !errors.Is(err, platform.ErrStateNotSet) {
		t.Errorf("before: %v", err)
	}
	// The second time nothing is left to do.
	for range 2 {
		if err := p.Write(t.Context(), key, on); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := p.Read(t.Context(), key); err != nil || st != on {
		t.Errorf("turned on: %+v, %v", st, err)
	}
	if _, first, err := p.CanGo(t.Context(), key, nil); err != nil || first != "" {
		t.Errorf("without sessions: %q, %v", first, err)
	}
	tools.SetInUse("admin")
	if _, first, err := p.CanGo(t.Context(), key, nil); err != nil || !strings.Contains(first, "stops the sessions of admin") {
		t.Errorf("with sessions: %q, %v", first, err)
	}
	if _, first, err := p.CanGo(t.Context(), linux.LingerKey("root"), nil); err != nil || first != "" {
		t.Errorf("sessions of another account: %q, %v", first, err)
	}
	for range 2 {
		if err := p.Unset(t.Context(), key); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(tools.Changes(), "\n"); got != "/usr/bin/loginctl enable-linger admin\n/usr/bin/loginctl disable-linger admin" {
		t.Errorf("commands = %q", got)
	}

	if err := p.Write(t.Context(), key, contract.State{Value: "off"}); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Errorf("another value: %v", err)
	}
	if err := p.Write(t.Context(), linux.LingerKey("nobody-here"), on); !errors.Is(err, platform.ErrProviderCommandFailed) {
		t.Errorf("an unknown account: %v", err)
	}
	for _, bad := range []contract.StateKey{"linger:", "linger:../passwd", "linger:--help", "accounts.user:admin"} {
		if _, err := p.Read(t.Context(), bad); !errors.Is(err, platform.ErrStateKeyNotFound) || linux.IsLingerKey(bad) {
			t.Errorf("%q is a key: %v", bad, err)
		}
	}
}
