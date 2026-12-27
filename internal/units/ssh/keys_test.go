package ssh

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

const (
	edKind  = "ssh-ed25519"
	device  = " other-device"
	keysDir = ".ssh/authorized_keys"
)

// publicKey writes a key as SSH does. Nobody has the private half of a made-up one.
func publicKey(kind string, fields ...[]byte) string {
	var blob []byte
	for _, field := range append([][]byte{[]byte(kind)}, fields...) {
		blob = binary.BigEndian.AppendUint32(blob, uint32(len(field))) //nolint:gosec // a short field of this test
		blob = append(blob, field...)
	}
	return kind + " " + base64.StdEncoding.EncodeToString(blob)
}

func edKey() string { return publicKey(edKind, bytes.Repeat([]byte{7}, 32)) }

func rsaKey(size int) string {
	modulus := bytes.Repeat([]byte{0xc1}, size/8)
	return publicKey(kindRSA, []byte{1, 0, 1}, append([]byte{0}, modulus...))
}

func point(t *testing.T, curve ecdh.Curve, size int) []byte {
	t.Helper()
	key, err := curve.NewPrivateKey(append(make([]byte, size-1), 1))
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey().Bytes()
}

func TestWhichLineIsAKey(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ed, p256 := edKey(), point(t, ecdh.P256(), 32)
	_, blob, _ := strings.Cut(ed, " ")
	for name, tc := range map[string]struct {
		line  string
		rules keyRules
		why   string // empty is a key that counts
	}{
		"ed25519":              {line: ed + device},
		"without a comment":    {line: ed},
		"a tab":                {line: strings.Replace(ed, " ", "\t", 1) + "\r"},
		"RSA":                  {line: rsaKey(3072)},
		"a curve":              {line: publicKey("ecdsa-sha2-nistp256", []byte("nistp256"), p256)},
		"a larger curve":       {line: publicKey("ecdsa-sha2-nistp521", []byte("nistp521"), point(t, ecdh.P521(), 66))},
		"a security key":       {line: publicKey(kindDeviceEd, make([]byte, 32), []byte("ssh:"))},
		"a security key, P256": {line: publicKey(kindDeviceP256, []byte("nistp256"), p256, []byte("ssh:"))},

		"no key at all":          {line: edKind + " AAAA other-device", why: "not a key that the SSH server can read"},
		"cut off":                {line: ed[:len(ed)-8], why: "not a key that the SSH server can read"},
		"not base64":             {line: edKind + " " + strings.Replace(blob, "A", "!", 1), why: "not a key that the SSH server can read"},
		"another kind inside":    {line: "ssh-rsa " + blob, why: "not a key that the SSH server can read"},
		"something after it":     {line: publicKey(edKind, make([]byte, 32), []byte("x")), why: "not a key that the SSH server can read"},
		"a point off the curve":  {line: publicKey("ecdsa-sha2-nistp256", []byte("nistp256"), append([]byte{4}, make([]byte, 64)...)), why: "not a key that the SSH server can read"},
		"another curve inside":   {line: publicKey("ecdsa-sha2-nistp256", []byte("nistp384"), p256), why: "not a key that the SSH server can read"},
		"only the kind":          {line: edKind, why: "not a key that the SSH server can read"},
		"only one word":          {line: "x", why: "not a key that the SSH server can read"},
		"a word before it":       {line: "- " + ed, why: "an option that wskit does not know"},
		"an earlier kind":        {line: publicKey("ssh-dss", []byte{1}), why: "not a key that wskit knows"},
		"a short RSA key":        {line: rsaKey(768), why: "of a size"},
		"RSA with an empty e":    {line: publicKey(kindRSA, nil, []byte{1, 0}), why: "not a key that the SSH server can read"},
		"a larger smallest size": {line: rsaKey(2048), rules: keyRules{minBits: 3072}, why: "of a size"},
		"a line without an end":  {line: ed + " " + strings.Repeat("x", maxKeyLine), why: "too long"},

		"options that take nothing away": {line: `no-port-forwarding,No-X11-Forwarding ` + ed},
		"restrict, with a terminal":      {line: `restrict,pty ` + ed},
		"restrict":                       {line: `restrict ` + ed, why: "without a terminal"},
		"no terminal":                    {line: `pty,no-pty ` + ed, why: "without a terminal"},
		"an authority":                   {line: `cert-authority ` + ed, why: "certificate authority"},
		"one command":                    {line: `command="echo \"a, b\" c" ` + ed, why: "the option command"},
		"from one address":               {line: `from="192.0.2.9" ` + ed, why: "the option from"},
		"an unknown option":              {line: `no-such-thing ` + ed, why: "an option that wskit does not know"},
		"an option with a value":         {line: `no-pty="yes",pty ` + ed, why: "not a key that the SSH server can read"},
		"a comma too many":               {line: `restrict,pty, ` + ed, why: "an option that wskit does not know"},
		"an open quote":                  {line: `command="x ` + ed, why: "not a key that the SSH server can read"},
		"options and no key":             {line: `restrict,pty hello`, why: "not a key that wskit knows"},

		"an end that is far":        {line: `expiry-time="20270101" ` + ed},
		"an end with a time":        {line: `expiry-time="202701011200Z" ` + ed},
		"an end with seconds":       {line: `expiry-time="20270101120000Z" ` + ed},
		"over":                      {line: `expiry-time="20260531" ` + ed, why: "no longer valid"},
		"over in some hours":        {line: `expiry-time="202606011800Z" ` + ed, why: "not for another day"},
		"the earlier of two counts": {line: `expiry-time="20270101",expiry-time="20260101" ` + ed, why: "no longer valid"},
		"an end nobody can read":    {line: `expiry-time="tomorrow" ` + ed, why: "expiry-time that wskit cannot read"},
		"an end without quotes":     {line: `expiry-time=20270101 ` + ed, why: "expiry-time that wskit cannot read"},
		"an end without a value":    {line: `expiry-time ` + ed, why: "expiry-time that wskit cannot read"},

		"only other kinds are taken": {line: ed, rules: keyRules{algorithms: "rsa-sha2-*,ecdsa-*"}, why: "settings of the SSH server refuse"},
		"this kind is taken":         {line: ed, rules: keyRules{algorithms: "ecdsa-*,ssh-ed25519"}},
		"RSA with a new signature":   {line: rsaKey(2048), rules: keyRules{algorithms: "rsa-sha2-512"}},
		"this kind is taken away":    {line: rsaKey(2048), rules: keyRules{algorithms: "-rsa-*,ssh-rsa"}, why: "settings of the SSH server refuse"},
		"one more kind is taken":     {line: ed, rules: keyRules{algorithms: "+ssh-dss"}},
		"a list of refused keys":     {line: ed, rules: keyRules{revoked: true}, why: "revokedkeys"},
	} {
		until, why := keyLine(tc.line, now, tc.rules)
		if (tc.why == "") != (why == "") || !strings.Contains(why, tc.why) || strings.Contains(why, "192.0.2") {
			t.Errorf("%s: %q, want %q", name, why, tc.why)
		}
		if tc.why == "" && until.IsZero() == strings.HasPrefix(tc.line, "expiry") {
			t.Errorf("%s: it counts until %s", name, until)
		}
	}
}

func TestWhereTheKeysAre(t *testing.T) {
	t.Parallel()
	lab := contract.AccountEntry{Name: labName, UID: 1001, Home: "/home/" + labName}
	for pattern, want := range map[string]string{
		keysDir: lab.Home + "/" + keysDir, "%h/keys": lab.Home + "/keys", "/etc/keys/%u.pub": "/etc/keys/lab.pub", "/etc/%U/%%x": "/etc/1001/%x",
		"none": "", "/etc/keys/%k": "", "/etc/keys/*": "",
	} {
		if got, ok := keyFile(pattern, lab); got != want || ok != (want != "") {
			t.Errorf("%s: %q, %t, want %q", pattern, got, ok, want)
		}
	}
}

// A key that the SSH server cannot use is no way in. The preview says so before the
// password ends.
func TestAKeyThatDoesNotWork(t *testing.T) {
	t.Parallel()
	good := edKey() + device + "\n"
	home := "/home/" + adminName
	mode := func(name string, mode os.FileMode) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			if err := os.Chmod(filepath.Join(root, home, name), mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		text    string
		main    string // more lines of sshd_config
		change  func(t *testing.T, root string)
		foreign bool // the files belong to another account
		says    string
	}{
		"a good key":                {text: good},
		"a good key below others":   {text: "# mine\n\n" + edKind + " AAAA\n" + good},
		"one broken line":           {text: edKind + " AAAA other-device\n", says: keysDir + " is not a key that the SSH server can read"},
		"a key that is over":        {text: `expiry-time="20200101" ` + good, says: "no longer valid"},
		"a certificate authority":   {text: "cert-authority " + good, says: "certificate authority"},
		"others can change it":      {text: good, change: mode(keysDir, 0o620), says: "chmod go-w " + home + "/" + keysDir},
		"others can change .ssh":    {text: good, change: mode(".ssh", 0o722), says: "chmod go-w " + home + "/.ssh"},
		"others can change home":    {text: good, change: mode("", 0o770), says: "chmod go-w " + home},
		"nobody can read it":        {text: good, change: mode(keysDir, 0o200), says: "has no right to read"},
		"it belongs to another":     {text: good, foreign: true, says: "belongs to another account"},
		"a kind that is refused":    {text: good, main: "PubkeyAcceptedKeyTypes rsa-*\n", says: "settings of the SSH server refuse"},
		"keys in an unknown place":  {text: good, main: "AuthorizedKeysFile /keys/%k\n", says: "cannot work out"},
		"keys in a place for all":   {text: good, main: "AuthorizedKeysFile /etc/keys/%u\n", says: "Put a public key into /etc/keys/admin"},
		"only keys from a program":  {main: "AuthorizedKeysFile none\nAuthorizedKeysCommand /bin/keys\n", says: "cannot work out"},
		"a link instead of the key": {text: good, change: linkInstead(home), says: "is a link"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			write(t, filepath.Join(root, linuxMain), "Include /etc/ssh/sshd_config.d/*.conf\n"+tc.main, 0o600)
			write(t, filepath.Join(root, "/home/lab", keysDir), good, 0o600)
			write(t, filepath.Join(root, "/etc/keys/lab"), good, 0o600)
			write(t, filepath.Join(root, home, keysDir), tc.text, 0o600)
			if tc.change != nil {
				tc.change(t, root)
				t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, home, ".ssh"), 0o700) }) //nolint:gosec // the test removes the folder
			}
			known := names{accounts: []string{adminName, labName}, groups: map[string][]string{"sudo": {adminName}}, foreign: tc.foreign}
			w := peopleAt(t, root, known, "admin,lab")
			text := strings.Join(w.Blocked, "|")
			if (tc.says == "") != (text == "") || !strings.Contains(text, tc.says) {
				t.Errorf("blocked = %q, want %q", w.Blocked, tc.says)
			}
		})
	}
}

func linkInstead(home string) func(*testing.T, string) {
	return func(t *testing.T, root string) {
		t.Helper()
		file := filepath.Join(root, home, keysDir)
		if err := os.Rename(file, file+"-real"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(file+"-real", file); err != nil {
			t.Fatal(err)
		}
	}
}

// peopleAt asks what the change means for the people on a made-up Ubuntu where the
// server is on.
func peopleAt(t *testing.T, root string, known names, allow string) managed.Want {
	t.Helper()
	host := platform.HostReader{Root: root}
	p := &part{folder: "/etc/ssh", o: Options{Host: host, OS: platform.Linux, Accounts: known}}
	c, err := parseConfig(platform.Linux, separate(map[contract.ConfigKey]string{KeyAllowUsers: allow, accounts.ConfigKeyAgent: agentName}))
	if err != nil {
		t.Fatal(err)
	}
	now, err := readSettings(host, linuxMain, linuxOwn)
	if err != nil {
		t.Fatal(err)
	}
	var w managed.Want
	if err := p.people(t.Context(), c, now, true, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

// A key with an end counts, and the preview names the day.
func TestAKeyWithAnEnd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, filepath.Join(root, linuxMain), "Include /etc/ssh/sshd_config.d/*.conf\n", 0o600)
	write(t, filepath.Join(root, "/home/lab", keysDir), `expiry-time="20990102" `+edKey()+"\n", 0o600)
	w := peopleAt(t, root, names{accounts: []string{labName}}, labName)
	if text := strings.Join(w.Notes, "|"); len(w.Blocked) > 0 || !strings.Contains(text, "The key of lab ends on 2099-01-02") {
		t.Errorf("blocked = %q, notes = %q", w.Blocked, w.Notes)
	}
}
