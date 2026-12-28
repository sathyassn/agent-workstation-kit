package planner

import (
	"errors"
	"maps"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func TestPartOptionsBesideThePlan(t *testing.T) {
	t.Parallel()
	known := []contract.ConfigKey{"ssh.port", "ssh.allow_users", "firewall.mdns", "accounts.topology"}
	data := []byte("tier = 'minimal'\n[accounts]\nagent = 'worker'\ntopology = 'separate'\n[ssh]\nport = 2222\nallow_users = ['anna', 'ben']\n")
	c, err := ReadConfigWith(data, known)
	if err != nil || c.Tier != Minimal || c.Accounts.Agent != "worker" {
		t.Fatalf("ReadConfigWith = %+v, %v", c, err)
	}
	want := map[contract.ConfigKey]string{"ssh.port": "2222", "ssh.allow_users": "anna,ben", "accounts.topology": "separate"}
	if !maps.Equal(c.Options, want) {
		t.Errorf("options = %v, want %v", c.Options, want)
	}
	if _, err := ReadConfig(data); !errors.Is(err, ErrInput) {
		t.Errorf("ReadConfig takes options of a part: %v", err)
	}
	for _, bad := range []string{
		"[ssh]\nprot = 1\n", "[shh]\nport = 1\n", "prot = 1\n", "[ssh]\nallow_users = ['a,b']\n", "[ssh]\nallow_users = [1]\n",
		"\"ssh.allow_users\" = ['anna']\n", "[\"ssh.allow_users\"]\nx = 1\n", "\"ssh.port\" = 2222\n",
	} {
		if _, err := ReadConfigWith([]byte(bad), known); !errors.Is(err, ErrInput) {
			t.Errorf("%q: %v, want %v", bad, err, ErrInput)
		}
	}
}
