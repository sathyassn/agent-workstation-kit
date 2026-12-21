package orcaseat

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// Marker is the text every orca-seat-cli build carries. A file at the
// destination that holds it is a copy this unit manages, such as an older
// release; any other file there is foreign and never replaced or removed.
const Marker = "managed-by: orca-seat-cli-install (agent-workstation-kit cmd/orca-seat-cli)"

// Name is the installed command name.
const Name = "orca-seat-cli"

// Install modes, fixed so the caller's umask does not change them.
const (
	FileMode fs.FileMode = 0o755
	DirMode  fs.FileMode = 0o755
)

// Errors the install unit reports. Each is wrapped with the path and reason.
var (
	// ErrUnsafeFolder: the destination folder, or the nearest existing
	// ancestor of a missing one, is a link, not a folder, or writable by
	// other accounts.
	ErrUnsafeFolder = errors.New("unsafe folder")
	// ErrNoMarker: the source build does not carry Marker.
	ErrNoMarker = errors.New("source lacks the managed marker")
	// ErrFolderNotWritable: this process lacks write and search permission
	// on the folder apply writes into, or on the nearest existing ancestor
	// of a missing one.
	ErrFolderNotWritable = errors.New("folder not writable")
)

// Status is the first field of an install record.
type Status string

// Record statuses.
const (
	StatusPass Status = "PASS"
	StatusFail Status = "FAIL"
	StatusInfo Status = "INFO"
)

// Record is the one output line of an install command.
type Record struct {
	Status  Status
	Message string
}

// Line renders the record as STATUS<TAB>message on one line, with control
// characters in the message escaped, so a path cannot split or forge a
// record.
func (r Record) Line() string { return string(r.Status) + "\t" + OneLine(r.Message) }

// OK reports whether the record is a success: PASS or INFO.
func (r Record) OK() bool { return r.Status != StatusFail }

// State is what sits at the destination.
type State int

// Destination states.
const (
	StateMissing State = iota // nothing installed
	StateCurrent              // identical to the source, right mode
	StateStale                // ours (marker), needs a refresh
	StateForeign              // not ours: never replaced or removed
	StateUnsafe               // a link, another file type or another owner
)

// Destination returns the install path under the account's home folder.
func Destination(home string) string { return filepath.Join(home, ".local", "bin", Name) }

// Unit installs, verifies and reverts one copy of the wrapper.
type Unit struct {
	Dest       string // absolute install path
	Source     []byte // the wrapper build to install
	SourceName string // where Source came from, for messages
	UID        int    // the account that owns the copy
}

// CheckSource returns ErrNoMarker when the source build lacks Marker.
func (u Unit) CheckSource() error {
	if !bytes.Contains(u.Source, []byte(Marker)) {
		return fmt.Errorf("%s: %w", u.SourceName, ErrNoMarker)
	}
	return nil
}

// Prerequisites runs the read-only folder safety checks every command
// shares, and returns an error wrapping ErrUnsafeFolder when the folder
// cannot be trusted.
func (u Unit) Prerequisites() error {
	_, err := u.prerequisites()
	return err
}

// WritePrerequisites adds to Prerequisites the check that this process may
// create files in the folder apply writes into, or in the nearest existing
// ancestor when that folder is missing. Plan and Apply both run it before a
// write, so a preview never promises a write the folder modes forbid. Run
// time failures (a full disk, a change after the preview) stay possible.
func (u Unit) WritePrerequisites() error {
	dir, err := u.prerequisites()
	if err != nil {
		return err
	}
	if !canWrite(dir) {
		return fmt.Errorf("%w: this account cannot create files in %s (it needs write and search permission)",
			ErrFolderNotWritable, dir)
	}
	return nil
}

// prerequisites runs the safety checks and returns the folder a write would
// change: the destination folder, or its nearest existing ancestor.
func (u Unit) prerequisites() (string, error) {
	parent := filepath.Dir(u.Dest)
	info, err := os.Lstat(parent)
	if errors.Is(err, fs.ErrNotExist) {
		// apply creates the missing folders; the nearest existing one must
		// be a folder only this account (or root) can write.
		ancestor := filepath.Dir(parent)
		for {
			info, err = os.Stat(ancestor)
			if err == nil {
				break
			}
			if !errors.Is(err, fs.ErrNotExist) || ancestor == filepath.Dir(ancestor) {
				return "", fmt.Errorf("inspect %s: %w", ancestor, err)
			}
			ancestor = filepath.Dir(ancestor)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%w: %s is not a folder", ErrUnsafeFolder, ancestor)
		}
		if !safeOwner(info, u.UID) {
			return "", fmt.Errorf("%w: %s is writable by other accounts or not owned by this one", ErrUnsafeFolder, ancestor)
		}
		return ancestor, nil
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return "", fmt.Errorf("%w: a parent of %s is not a folder", ErrUnsafeFolder, parent)
	}
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", parent, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %s is a link; the copy must sit in a real folder", ErrUnsafeFolder, parent)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %s is not a folder", ErrUnsafeFolder, parent)
	}
	if !safeOwner(info, u.UID) {
		return "", fmt.Errorf("%w: %s is writable by other accounts or not owned by this one", ErrUnsafeFolder, parent)
	}
	return parent, nil
}

// State inspects the destination after Prerequisites. It never changes
// anything.
func (u Unit) State() (State, string, error) {
	if err := u.Prerequisites(); err != nil {
		return StateUnsafe, "", err
	}
	info, err := os.Lstat(u.Dest)
	if errors.Is(err, fs.ErrNotExist) {
		return StateMissing, u.Dest + " is not installed", nil
	}
	if err != nil {
		return StateUnsafe, "", fmt.Errorf("inspect %s: %w", u.Dest, err)
	}
	if !info.Mode().IsRegular() {
		return StateUnsafe, u.Dest + " is not a regular file (a link or other type cannot be trusted)", nil
	}
	if owner, ok := ownerOf(info); !ok || owner != u.UID {
		return StateUnsafe, u.Dest + " is not owned by this account", nil
	}
	data, err := os.ReadFile(u.Dest)
	if err != nil {
		return StateUnsafe, "", fmt.Errorf("read %s: %w", u.Dest, err)
	}
	if bytes.Equal(data, u.Source) {
		if mode := info.Mode().Perm(); mode != FileMode {
			return StateStale, fmt.Sprintf("%s has mode %o, want %o", u.Dest, mode, FileMode), nil
		}
		return StateCurrent, fmt.Sprintf("%s matches %s (sha256 %s), mode %o",
			u.Dest, u.SourceName, shortDigest(u.Source), FileMode), nil
	}
	if bytes.Contains(data, []byte(Marker)) {
		return StateStale, fmt.Sprintf("%s is an older or changed %s copy; it differs from %s",
			u.Dest, Name, u.SourceName), nil
	}
	return StateForeign, fmt.Sprintf("%s is not an %s copy this unit manages (no managed marker)", u.Dest, Name), nil
}

// Plan says what Apply would change. It never changes anything.
func (u Unit) Plan() (Record, error) {
	state, message, err := u.State()
	if err != nil {
		return Record{}, err
	}
	switch state {
	case StateCurrent:
		return Record{StatusInfo, message + "; apply would change nothing"}, nil
	case StateMissing, StateStale:
		if err := u.WritePrerequisites(); err != nil {
			return Record{}, err
		}
		return Record{StatusInfo, fmt.Sprintf("%s; apply would write %s from %s (mode %o)",
			message, u.Dest, u.SourceName, FileMode)}, nil
	default:
		return Record{StatusFail, message + "; apply would refuse (move or remove it by hand first)"}, nil
	}
}

// Apply installs or refreshes the copy. It refuses a foreign or unsafe file.
func (u Unit) Apply() (Record, error) {
	state, message, err := u.State()
	if err != nil {
		return Record{}, err
	}
	switch state {
	case StateCurrent:
		return Record{StatusInfo, "unchanged: " + message}, nil
	case StateMissing, StateStale:
	default:
		return Record{StatusFail, "refused: " + message + "; move or remove it by hand first"}, nil
	}
	if err := u.WritePrerequisites(); err != nil {
		return Record{}, err
	}
	if err := u.write(); err != nil {
		return Record{}, err
	}
	state, message, err = u.State()
	if err != nil {
		return Record{}, err
	}
	if state != StateCurrent {
		return Record{StatusFail, "after write: " + message}, nil
	}
	return Record{StatusPass, "installed: " + message}, nil
}

// Verify passes only when the copy is current.
func (u Unit) Verify(fixCommand string) (Record, error) {
	state, message, err := u.State()
	if err != nil {
		return Record{}, err
	}
	switch state {
	case StateCurrent:
		return Record{StatusPass, message}, nil
	case StateMissing, StateStale:
		return Record{StatusFail, fmt.Sprintf("%s (fix: %s apply)", message, fixCommand)}, nil
	default:
		return Record{StatusFail, fmt.Sprintf("%s (fix: move or remove it by hand, then %s apply)", message, fixCommand)}, nil
	}
}

// Revert removes the copy when this unit manages it.
func (u Unit) Revert() (Record, error) {
	state, message, err := u.State()
	if err != nil {
		return Record{}, err
	}
	switch state {
	case StateMissing:
		return Record{StatusInfo, "unchanged: " + message}, nil
	case StateCurrent, StateStale:
	default:
		return Record{StatusFail, "refused: " + message + "; not removing a file this unit does not manage"}, nil
	}
	if err := os.Remove(u.Dest); err != nil {
		return Record{}, fmt.Errorf("remove %s: %w", u.Dest, err)
	}
	return Record{StatusPass, "removed " + u.Dest}, nil
}

// write creates missing folders with DirMode, rechecks the folder, then
// replaces the destination atomically.
func (u Unit) write() error {
	parent := filepath.Dir(u.Dest)
	var missing []string
	for dir := parent; ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) || dir == filepath.Dir(dir) {
			return fmt.Errorf("inspect %s: %w", dir, err)
		}
		missing = append(missing, dir)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], DirMode); err != nil {
			return fmt.Errorf("create %s: %w", missing[i], err)
		}
		if err := os.Chmod(missing[i], DirMode); err != nil {
			return fmt.Errorf("set mode of %s: %w", missing[i], err)
		}
	}
	if err := u.WritePrerequisites(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(parent, "."+Name+".")
	if err != nil {
		return fmt.Errorf("create temporary file in %s: %w", parent, err)
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(u.Source); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(FileMode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set mode of %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, u.Dest); err != nil {
		return fmt.Errorf("replace %s: %w", u.Dest, err)
	}
	keep = true
	return nil
}

func shortDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:12]
}

// OneLine escapes line breaks, tabs, backslashes, other control characters
// and invalid UTF-8 in text, so the text fits one record line. Escapes have
// a fixed width: \xNN for a byte or a code point below 0x100, \uNNNN for
// the rest of the Basic Multilingual Plane and \UNNNNNNNN above it.
func OneLine(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			writeHexByte(&b, text[i])
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\\':
			b.WriteString(`\\`)
		case r < 0x100 && !unicode.IsPrint(r) && r != ' ':
			writeHexByte(&b, byte(r)) //nolint:gosec // r < 0x100 is checked by the case
		case !unicode.IsPrint(r) && r != ' ':
			writeHexRune(&b, r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// writeHexByte writes c as \xNN.
func writeHexByte(b *strings.Builder, c byte) {
	const digits = "0123456789abcdef"
	b.WriteString(`\x`)
	b.WriteByte(digits[c>>4])
	b.WriteByte(digits[c&0x0f])
}

// writeHexRune writes r as \uNNNN up to U+FFFF and as \UNNNNNNNN above.
func writeHexRune(b *strings.Builder, r rune) {
	prefix, width := `\u`, 4
	if r > 0xffff {
		prefix, width = `\U`, 8
	}
	digits := strconv.FormatInt(int64(r), 16)
	b.WriteString(prefix)
	b.WriteString(strings.Repeat("0", width-len(digits)))
	b.WriteString(digits)
}
