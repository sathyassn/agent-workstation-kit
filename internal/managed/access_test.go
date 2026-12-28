package managed_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
)

func TestTakesAccess(t *testing.T) {
	t.Parallel()
	const key contract.ConfigKey = "network.remote_access"
	for text, want := range map[string]bool{
		"on": true, "true": true, "off": false, "false": false, managed.Access(true): true, managed.Access(false): false,
	} {
		if got, err := managed.TakesAccess(map[contract.ConfigKey]string{key: text}, key); err != nil || got != want {
			t.Errorf("%q: %t, %v, want %t", text, got, err, want)
		}
	}
	for _, text := range []string{"", "no", "yes", "0", "1", "On", " on", "TRUE"} {
		got, err := managed.TakesAccess(map[contract.ConfigKey]string{key: text}, key)
		if got || !errors.Is(err, managed.ErrAccess) || !strings.Contains(err.Error(), string(key)) {
			t.Errorf("%q: %t, %v, want ErrAccess", text, got, err)
		}
	}
	if got, err := managed.TakesAccess(nil, key); got || !errors.Is(err, managed.ErrAccess) {
		t.Errorf("without options: %t, %v", got, err)
	}
}
