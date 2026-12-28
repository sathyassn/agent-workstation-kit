package ssh

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math/bits"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// maxKeyLine and the two sizes are the limits of sshd.
	maxKeyLine = 8 << 10
	minRSABits = 1024
	maxRSABits = 16 << 10

	kindRSA = "ssh-rsa"
	noKey   = "is not a key that the SSH server can read"

	// The kinds of security keys carry the name of the project that defined them. The
	// public scan takes the whole name for a mail address, so the ending stands alone.
	byOpenSSH      = "@openssh.com"
	kindDeviceEd   = "sk-ssh-ed25519" + byOpenSSH
	kindDeviceP256 = "sk-ecdsa-sha2-nistp256" + byOpenSSH

	// Both an option of a key and a setting of sshd have these names.
	permitListen, permitOpen = "permitlisten", "permitopen"

	// soon is how long a key with an end must still count. It also covers a server
	// that uses another time zone than wskit.
	soon = 24 * time.Hour
)

// curves are the kinds of keys with a curve in them.
func curves(kind string) (name string, curve ecdh.Curve) {
	switch {
	case strings.HasSuffix(kind, "nistp256"), kind == kindDeviceP256:
		return "nistp256", ecdh.P256()
	case strings.HasSuffix(kind, "nistp384"):
		return "nistp384", ecdh.P384()
	}
	return "nistp521", ecdh.P521()
}

// keyRules are the settings of sshd that make it refuse a key.
type keyRules struct {
	// algorithms is a list of patterns as in PubkeyAcceptedAlgorithms, or empty.
	algorithms string
	minBits    int
	// revoked says that sshd has a list of keys that it refuses. The kit cannot read it.
	revoked bool
}

// keyLine reads one line of authorized_keys. why says what keeps the key from being a
// sure way in, and is empty for a key that counts. A key with an end counts until then.
// In doubt a key does not count.
func keyLine(line string, now time.Time, rules keyRules) (until time.Time, why string) {
	if len(line) > maxKeyLine {
		return until, "is too long for the SSH server"
	}
	line = strings.TrimSpace(line)
	kind, data := cutWord(line)
	if !knownKind(kind) {
		options, rest, ok := splitOptions(line)
		if !ok {
			return until, noKey
		}
		kind, data = cutWord(rest)
		if !knownKind(kind) {
			return until, "is not a key that wskit knows"
		}
		if until, why = keyOptions(options, now); why != "" {
			return until, why
		}
	}
	data, _ = cutWord(data)
	size, ok := readKey(kind, data)
	switch {
	case !ok:
		return until, noKey
	case size != 0 && (size < max(minRSABits, rules.minBits) || size > maxRSABits):
		return until, "has a key of a size that the SSH server refuses"
	case !rules.accept(kind):
		return until, "has a kind of key that the settings of the SSH server refuse"
	case rules.revoked:
		return until, "can be in the list of keys that the SSH server refuses (revokedkeys), and wskit cannot read that list"
	}
	return until, ""
}

// cutWord splits off the first word.
func cutWord(text string) (word, rest string) {
	i := strings.IndexAny(text, " \t")
	if i < 0 {
		return text, ""
	}
	return text[:i], strings.TrimLeft(text[i:], " \t")
}

func knownKind(kind string) bool {
	return slices.Contains([]string{
		"ssh-ed25519", kindRSA, "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521",
		kindDeviceEd, kindDeviceP256,
	}, kind)
}

// splitOptions splits the options before a key at the commas. Spaces and commas in
// quotes belong to the option.
func splitOptions(line string) (options []string, rest string, ok bool) {
	open, begin := false, 0
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\\' && open && i+1 < len(line) && line[i+1] == '"':
			i++
		case c == '"':
			open = !open
		case open:
		case c == ',':
			options, begin = append(options, line[begin:i]), i+1
		case c == ' ' || c == '\t':
			return append(options, line[begin:i]), strings.TrimLeft(line[i:], " \t"), true
		}
	}
	return nil, "", false
}

// keyOptions looks for options that stop a person from working with the key.
func keyOptions(options []string, now time.Time) (until time.Time, why string) {
	terminal := true
	for _, option := range options {
		name, value, valued := strings.Cut(option, "=")
		name = strings.ToLower(name)
		switch name {
		case "agent-forwarding", "no-agent-forwarding", "port-forwarding", "no-port-forwarding", "user-rc", "no-user-rc",
			"x11-forwarding", "no-x11-forwarding", "no-touch-required", "verify-required":
		case "restrict", "no-pty":
			terminal = false
		case "pty":
			terminal = true
		case "cert-authority":
			return until, "is for a certificate authority, and that is not a key of a person"
		case "expiry-time":
			end, ok := keyEnd(value)
			if !ok {
				return until, "has an expiry-time that wskit cannot read"
			}
			if until.IsZero() || end.Before(until) {
				until = end
			}
			valued = false
		case "command", "environment", "from", permitListen, permitOpen, "principals", "tunnel":
			return until, "has the option " + name + ", so wskit cannot tell whether you can work with it"
		default:
			return until, "has an option that wskit does not know"
		}
		if valued {
			return until, noKey
		}
	}
	switch {
	case !until.IsZero() && until.Before(now.Add(soon)):
		return until, "has a key that is no longer valid, or not for another day (expiry-time)"
	case !terminal:
		return until, "has a key without a terminal (restrict or no-pty)"
	}
	return until, ""
}

// keyEnd reads YYYYMMDD, YYYYMMDDHHMM or YYYYMMDDHHMMSS in quotes, with a Z for UTC.
func keyEnd(value string) (time.Time, bool) {
	text, quoted := strings.CutPrefix(value, `"`)
	text, closed := strings.CutSuffix(text, `"`)
	zone := time.Local //nolint:gosmopolitan // sshd reads it in the time zone of the machine
	if utc, ok := strings.CutSuffix(text, "Z"); ok {
		text, zone = utc, time.UTC
	}
	for _, layout := range []string{"20060102", "200601021504", "20060102150405"} {
		if len(text) != len(layout) {
			continue
		}
		end, err := time.ParseInLocation(layout, text, zone)
		return end, err == nil && quoted && closed
	}
	return time.Time{}, false
}

// readKey reports whether data is a key of this kind. bitsOfRSA is 0 for the others.
func readKey(kind, data string) (bitsOfRSA int, ok bool) {
	blob, err := base64.StdEncoding.Strict().DecodeString(data)
	if err != nil {
		return 0, false
	}
	field := func() []byte {
		if len(blob) < 4 {
			blob = nil
			return nil
		}
		size := int64(binary.BigEndian.Uint32(blob))
		if size > int64(len(blob)-4) {
			blob = nil
			return nil
		}
		out := blob[4 : 4+size]
		blob = blob[4+size:]
		return out
	}
	if string(field()) != kind {
		return 0, false
	}
	switch {
	case kind == kindRSA:
		exponent, modulus := field(), field()
		ok = positive(exponent) && positive(modulus)
		modulus = trimZeros(modulus)
		if ok {
			bitsOfRSA = (len(modulus)-1)*8 + bits.Len8(modulus[0])
		}
	case strings.Contains(kind, "ed25519"):
		ok = len(field()) == 32
	default:
		name, curve := curves(kind)
		ok = string(field()) == name
		_, err := curve.NewPublicKey(field())
		ok = ok && err == nil
	}
	if strings.HasPrefix(kind, "sk-") {
		ok = len(field()) > 0 && ok
	}
	return bitsOfRSA, ok && len(blob) == 0
}

// positive reports whether number is more than 0, as SSH writes numbers.
func positive(number []byte) bool {
	return len(number) > 0 && number[0] < 0x80 && len(trimZeros(number)) > 0
}

func trimZeros(number []byte) []byte {
	i := slices.IndexFunc(number, func(b byte) bool { return b != 0 })
	if i < 0 {
		return nil
	}
	return number[i:]
}

// accept reports whether the server takes a signature of this kind of key.
func (r keyRules) accept(kind string) bool {
	if r.algorithms == "" || strings.HasPrefix(r.algorithms, "+") || strings.HasPrefix(r.algorithms, "^") {
		return true // the usual ones stay
	}
	signatures := []string{kind}
	if kind == kindRSA {
		signatures = []string{"rsa-sha2-256", "rsa-sha2-512"}
	}
	removed, less := strings.CutPrefix(r.algorithms, "-")
	if less {
		return !slices.ContainsFunc(signatures, func(name string) bool { return inList(name, removed) })
	}
	return slices.ContainsFunc(signatures, func(name string) bool { return inList(name, r.algorithms) })
}

// keyRules are those that count for every connection.
func (r reading) keyRules() keyRules {
	var out keyRules
	out.algorithms = r.first("pubkeyacceptedalgorithms")
	// A number that sshd cannot read stops the check of the settings.
	out.minBits, _ = strconv.Atoi(r.first("requiredrsasize"))
	list := r.first("revokedkeys")
	out.revoked = list != "" && !strings.EqualFold(list, valNone)
	return out
}

// first is the value of a setting that the kit does not write, or empty.
func (r reading) first(keyword string) string {
	i := slices.IndexFunc(r.lines, func(d directive) bool { return canonicalKeyword(d.keyword) == keyword && d.when == nil })
	if i < 0 {
		return ""
	}
	return strings.Join(r.lines[i].args, " ")
}

// keyFiles are the places of the keys, as in the settings of sshd.
func (r reading) keyFiles() []string {
	i := slices.IndexFunc(r.lines, func(d directive) bool { return d.keyword == kwAuthorizedKeys && d.when == nil })
	if i < 0 {
		return []string{".ssh/authorized_keys", ".ssh/authorized_keys2"}
	}
	return r.lines[i].args
}

// keysElsewhere says that sshd also asks a program for keys.
func (r reading) keysElsewhere() bool {
	command := r.first("authorizedkeyscommand")
	return command != "" && !strings.EqualFold(command, valNone)
}

// keyFile is the file that sshd reads for an account. ok is false when wskit cannot
// work it out.
func keyFile(pattern string, account contract.AccountEntry) (file string, ok bool) {
	if strings.EqualFold(pattern, valNone) || strings.ContainsAny(pattern, `*?[\`) {
		return "", false
	}
	pattern = strings.NewReplacer("%%", "%", "%h", account.Home, "%u", account.Name, "%U", strconv.Itoa(account.UID), "%", "\x00").Replace(pattern)
	if strings.Contains(pattern, "\x00") {
		return "", false
	}
	if !strings.HasPrefix(pattern, "/") {
		pattern = path.Join(account.Home, pattern)
	}
	return path.Clean(pattern), true
}

// refused says why sshd does not use the key file of an account. sshd refuses a file or
// a folder that another account can change, and it reads the file with the rights of the
// account. there is false for a missing file.
func refused(host platform.HostReader, file string, account contract.AccountEntry) (why string, there bool, err error) {
	for name := file; ; name = path.Dir(name) {
		info, err := os.Lstat(host.Path(name))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("look at %s: %w", name, err)
		}
		if why == "" {
			why = refusedAt(name, info, name == file, account)
		}
		if name == path.Clean(account.Home) || name == "/" {
			return why, true, nil
		}
	}
}

func refusedAt(name string, info fs.FileInfo, isFile bool, account contract.AccountEntry) string {
	kind, mine, others := fs.ModeDir, fs.FileMode(0o100), fs.FileMode(0o001)
	if isFile {
		kind, mine, others = 0, 0o400, 0o004
	}
	owner := -1
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		owner = int(st.Uid)
	}
	need := others
	if owner == account.UID {
		need = mine
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return name + " is a link, and wskit does not follow it"
	case info.Mode().Type() != kind:
		return name + " is not of the right kind"
	case owner != 0 && owner != account.UID:
		return name + " belongs to another account, so the SSH server does not use it"
	case info.Mode()&0o022 != 0:
		return "other accounts can change " + name + ", so the SSH server does not use it. Take that away: chmod go-w " + name
	case account.UID != 0 && info.Mode()&need == 0:
		return account.Name + " has no right to read " + name + ", so the SSH server cannot use it"
	}
	return ""
}
