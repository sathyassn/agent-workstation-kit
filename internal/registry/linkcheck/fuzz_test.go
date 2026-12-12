package linkcheck

import (
	"context"
	"testing"
)

// FuzzRedirectTarget sends any Location header and checks that the checker
// either refuses it or follows it only to an https URL with no credentials
// and a host the address rules allow, and that the verdict is one of the
// five.
func FuzzRedirectTarget(f *testing.F) {
	for _, seed := range []string{
		"/next", "https://docs.example.com/x", "http://docs.example.com/x",
		"https://localhost./x", "https://[::1]/x", "https://0.0.0.0/x",
		"//docs.example.com/x", "https:x", "https://%6Cocalhost/", " https://docs.example.com",
		"https://" + ip4(10, 0, 0, 1) + "/x", "https://[::ffff:" + ip4(169, 254, 1, 1) + "]/",
		"https://" + bracket(embed(pfxNAT64, at96, [4]byte{169, 254, 169, 254})) + "/",
		"https://" + bracket(embed(pfx6to4, at6to4, [4]byte{10, 0, 0, 1})) + "/",
		"file:///etc/passwd",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, location string) {
		fake := newFake(map[string][]reply{"HEAD " + base + "/r": {{status: 302, location: location}}})
		results, err := testChecker(fake).Check(context.Background(), []Link{{ID: "r", URL: base + "/r"}})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		switch results[0].Status {
		case StatusOK, StatusMoved, StatusBroken, StatusRefused, StatusInvalid:
		default:
			t.Fatalf("status %q is not one of the five", results[0].Status)
		}
		for _, req := range fake.requests()[1:] {
			u := req.URL
			if u.Scheme != schemeHTTPS || u.User != nil || u.Hostname() == "" || hostRule(u.Hostname()) != RuleNone {
				t.Fatalf("followed Location %q to %s", location, u)
			}
		}
	})
}
