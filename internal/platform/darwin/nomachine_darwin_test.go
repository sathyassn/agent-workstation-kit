package darwin

import (
	"errors"
	"testing"
)

// Everybody can give a program the name of the NoMachine server. The account proves it.
func TestNoMachineGoesByItsAccount(t *testing.T) {
	t.Parallel()
	there := func(string) (string, error) { return "510", nil }
	none := func(string) (string, error) { return "", errors.New("no such account") }
	for name, tc := range map[string]struct {
		name   string
		uid    int
		lookup func(string) (string, error)
		want   bool
	}{
		"the server":                    {"nxserver.bin", 510, there, true},
		"as administrator":              {"nxd", 0, none, true},
		"another program with the name": {"nxserver.bin", 501, there, false},
		"no account of the server":      {"nxserver.bin", 510, none, false},
		"another name":                  {"sshd", 0, there, false},
	} {
		if got := ofNoMachine(tc.name, tc.uid, tc.lookup); got != tc.want {
			t.Errorf("%s: %t, want %t", name, got, tc.want)
		}
	}
}
