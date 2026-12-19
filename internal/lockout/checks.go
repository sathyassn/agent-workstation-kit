package lockout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Host paths the checks read.
const (
	hostSudoers    = "/etc/sudoers"
	hostSudoersDir = "/etc/sudoers.d"
	hostSSHD       = "/etc/ssh/sshd_config"
	hostPasswd     = "/etc/passwd"
	hostShells     = "/etc/shells"
	hostShadow     = "/etc/shadow"
	// recordFile is the engine record's name in the journal folder
	// (internal/engine/record.go).
	recordFile = "record.json"
	// maxDropIns is the most entries the oracle reads from the sudoers
	// drop-in folder. A host with more fails C1 rather than running visudo
	// without bound.
	maxDropIns = 256
)

// validatorEnv returns the whole environment visudo and sshd run with.
func validatorEnv() []string {
	return []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
}

// sudoers is C1: /etc/sudoers, then each drop-in sudo reads, judged by
// visudo -c -f.
func (c *checker) sudoers() ([]Finding, error) {
	first, err := c.validate(CheckSudoers, OwnerAccounts, hostSudoers, c.in.Visudo, "-c", "-f")
	if err != nil {
		return nil, err
	}
	out := []Finding{first}
	names, err := c.root.files(hostSudoersDir, maxDropIns)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if errors.Is(err, errTooMany) {
		return append(out, Finding{Check: CheckSudoers, Unit: OwnerAccounts, Path: hostSudoersDir, Status: StatusFail,
			Detail: fmt.Sprintf("holds more than %d entries; the check reads no further and judges no drop-in", maxDropIns)}), nil
	}
	if err != nil {
		return append(out, unreadable(CheckSudoers, OwnerAccounts, hostSudoersDir, err)), nil
	}
	for _, n := range names {
		// sudo's @includedir skips names that end in "~" or hold a ".".
		if strings.HasSuffix(n, "~") || strings.Contains(n, ".") {
			continue
		}
		f, err := c.validate(CheckSudoers, OwnerAccounts, filepath.Join(hostSudoersDir, n), c.in.Visudo, "-c", "-f")
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// sshd is C2: the sshd configuration, judged by sshd -t -f.
func (c *checker) sshd() ([]Finding, error) {
	f, err := c.validate(CheckSSHD, OwnerSSH, hostSSHD, c.in.SSHD, "-t", "-f")
	if err != nil {
		return nil, err
	}
	return []Finding{f}, nil
}

// validate reads hostPath and, only when it can, hands its root-joined path
// to bin with args. The file is never handed over unread, so an unreadable
// file is needs-root rather than whatever the validator says about it.
//
// The validator opens the file again itself and resolves any include on
// the host. Under a test root that include cannot be confined to the root,
// so a file with an include directive fails without a run. With the root
// at "/", the host's includes are the real ones and the run goes ahead.
// Every run has a fixed deadline and runs in the resolved root.
func (c *checker) validate(check CheckID, unit Owner, hostPath, bin string, args ...string) (Finding, error) {
	data, err := c.root.read(hostPath)
	if err != nil {
		return unreadable(check, unit, hostPath, err), nil
	}
	prog := filepath.Base(bin)
	if c.root.dir != "/" {
		if n := includeLine(check, data); n > 0 {
			return Finding{Check: check, Unit: unit, Path: hostPath, Status: StatusFail,
				Detail: fmt.Sprintf("line %d is an include directive; under a test root the include cannot be confined, so %s was not run", n, prog)}, nil
		}
	}
	if err := c.ctx.Err(); err != nil {
		return Finding{}, fmt.Errorf("lockout %s: %w", check, err)
	}
	runCtx, cancel := context.WithTimeout(c.ctx, c.timeout)
	defer cancel()
	argv := append(append([]string{bin}, args...), c.root.abs(hostPath))
	res, err := c.in.Runner.Run(runCtx, platform.ExecSpec{Argv: argv, Env: validatorEnv(), Dir: c.root.dir})
	if ctxErr := c.ctx.Err(); ctxErr != nil {
		return Finding{}, fmt.Errorf("lockout %s: %w", check, ctxErr)
	}
	// The detail names the program and its exit code only: a validator's
	// output can quote the file it read, such as a shadow line.
	f := Finding{Check: check, Unit: unit, Path: hostPath}
	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		f.Status, f.Detail = StatusFail, fmt.Sprintf("%s did not finish within %v", prog, c.timeout)
	case err != nil:
		f.Status, f.Detail = StatusFail, "could not run "+prog
	case res.ExitCode != 0:
		f.Status, f.Detail = StatusFail, fmt.Sprintf("%s exited %d", prog, res.ExitCode)
	default:
		f.Status, f.Detail = StatusPass, prog+" accepts it"
	}
	return f, nil
}

// includeLine returns the 1-based number of the first line of data that is
// an include directive for check's validator, or 0. For sudoers these are
// #include, @include, #includedir and @includedir ("# include", with a
// space, is a comment). For sshd it is Include, in any case, written with a
// space or "=".
func includeLine(check CheckID, data []byte) int {
	for i, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch key := fields[0]; check {
		case CheckSudoers:
			if key == "#include" || key == "@include" || key == "#includedir" || key == "@includedir" {
				return i + 1
			}
		case CheckSSHD:
			if k, _, _ := strings.Cut(key, "="); strings.EqualFold(k, "Include") {
				return i + 1
			}
		}
	}
	return 0
}

// consoleLogin is C3: the admin account is in the passwd file with a login
// shell listed in /etc/shells, and the shadow file neither locks nor
// expires it. It reports one finding: the first problem, or a pass.
func (c *checker) consoleLogin() ([]Finding, error) {
	return []Finding{c.consoleFinding()}, nil
}

func (c *checker) consoleFinding() Finding {
	fail := func(path, detail string) Finding {
		return Finding{Check: CheckConsoleLogin, Unit: OwnerAccounts, Path: path, Status: StatusFail, Detail: detail}
	}
	name := c.in.Admin
	passwd, err := c.root.read(hostPasswd)
	if err != nil {
		return unreadable(CheckConsoleLogin, OwnerAccounts, hostPasswd, err)
	}
	entry := colonEntry(passwd, name, 7)
	if entry == nil {
		return fail(hostPasswd, fmt.Sprintf("account %q is not in the passwd file", name))
	}
	shell := entry[6]
	shells, err := c.root.read(hostShells)
	if err != nil {
		return unreadable(CheckConsoleLogin, OwnerAccounts, hostShells, err)
	}
	if !slices.Contains(loginShells(shells), shell) {
		return fail(hostPasswd, fmt.Sprintf("account %q has shell %q, which /etc/shells does not list", name, shell))
	}
	if base := filepath.Base(shell); base == "nologin" || base == "false" {
		return fail(hostPasswd, fmt.Sprintf("account %q has shell %q, which refuses logins", name, shell))
	}
	shadow, err := c.root.read(hostShadow)
	if err != nil {
		return unreadable(CheckConsoleLogin, OwnerAccounts, hostShadow, err)
	}
	sentry := colonEntry(shadow, name, 2)
	if sentry == nil {
		return fail(hostShadow, fmt.Sprintf("account %q has no shadow entry", name))
	}
	switch hash := sentry[1]; {
	case hash == "":
		return fail(hostShadow, fmt.Sprintf("account %q has an empty password, which pam_unix refuses without nullok", name))
	case strings.HasPrefix(hash, "!"):
		return fail(hostShadow, fmt.Sprintf("account %q has a locked password", name))
	case strings.HasPrefix(hash, "*"):
		return fail(hostShadow, fmt.Sprintf("account %q has no usable password", name))
	}
	if detail := shadowAging(sentry, c.in.Now().Unix()/secondsPerDay); detail != "" {
		return fail(hostShadow, fmt.Sprintf("account %q %s", name, detail))
	}
	return Finding{Check: CheckConsoleLogin, Unit: OwnerAccounts, Path: hostPasswd, Status: StatusPass,
		Detail: fmt.Sprintf("account %q has login shell %q and is not locked or expired", name, shell)}
}

const secondsPerDay = 24 * 60 * 60

// Shadow fields after the name and password (shadow(5)).
const (
	shadowLastChange = 2
	shadowMax        = 4
	shadowInactive   = 6
	shadowExpire     = 7
)

// shadowAging returns why the shadow entry's dates refuse a login today, or
// "". The rules are pam_unix's check_shadow_expiry and shadow's isexpired:
// the account is off from its expiry day, and from the day last change plus
// maximum plus inactive is reached. A last change of 0 only asks for a new
// password, and an empty field is not set.
func shadowAging(entry []string, today int64) string {
	day := func(i int) (int64, bool, bool) {
		if i >= len(entry) || entry[i] == "" {
			return 0, false, true
		}
		n, err := strconv.ParseInt(entry[i], 10, 64)
		return n, err == nil, err == nil
	}
	expire, set, ok := day(shadowExpire)
	if !ok {
		return "has a shadow expiry that is not a day number"
	}
	if set && expire >= 0 && today >= expire {
		return fmt.Sprintf("expired on day %d; today is day %d", expire, today)
	}
	last, lastSet, ok1 := day(shadowLastChange)
	maxDays, maxSet, ok2 := day(shadowMax)
	inactive, inactiveSet, ok3 := day(shadowInactive)
	if !ok1 || !ok2 || !ok3 {
		return "has a shadow aging field that is not a day number"
	}
	if lastSet && maxSet && inactiveSet && last > 0 && maxDays >= 0 && inactive >= 0 {
		if off := last + maxDays + inactive; today >= off {
			return fmt.Sprintf("was disabled on day %d after its password aged out; today is day %d", off, today)
		}
	}
	return ""
}

// colonEntry returns the fields of the first line of a passwd-style file
// whose first field is name and that has at least minFields fields.
func colonEntry(data []byte, name string, minFields int) []string {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), ":")
		if len(fields) >= minFields && fields[0] == name {
			return fields
		}
	}
	return nil
}

// loginShells returns the shells /etc/shells lists, without comments.
func loginShells(data []byte) []string {
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// blocks is C4: each listed block is absent or whole. The marker rule is
// the engine's (internal/engine/block.go, markerLines and ensureBlock): a
// marker line holds the block ID as a word, and a file holds either none or
// exactly two, Begin then End.
func (c *checker) blocks() ([]Finding, error) {
	out := make([]Finding, 0, len(c.in.Blocks))
	for _, b := range c.in.Blocks {
		out = append(out, c.block(b))
	}
	return out, nil
}

func (c *checker) block(b Block) Finding {
	unit := Owner(b.Unit)
	f := Finding{Check: CheckManagedBlock, Unit: unit, Path: b.Path, Status: StatusFail}
	data, err := c.root.read(b.Path)
	if errors.Is(err, fs.ErrNotExist) {
		f.Status, f.Detail = StatusPass, fmt.Sprintf("no file, so no block %q", b.ID)
		return f
	}
	if err != nil {
		return unreadable(CheckManagedBlock, unit, b.Path, err)
	}
	lines := strings.Split(string(data), "\n")
	var idx []int
	for i, l := range lines {
		if slices.Contains(strings.Fields(l), string(b.ID)) {
			idx = append(idx, i)
		}
	}
	switch len(idx) {
	case 0:
		f.Status, f.Detail = StatusPass, fmt.Sprintf("no block %q", b.ID)
	case 1:
		f.Detail = fmt.Sprintf("block %q has one marker line (line %d): unterminated or a lone marker", b.ID, idx[0]+1)
	case 2:
		begin, end := strings.TrimRight(lines[idx[0]], "\r"), strings.TrimRight(lines[idx[1]], "\r")
		if begin != b.Begin || end != b.End {
			f.Detail = fmt.Sprintf("block %q marker lines %d and %d are not its Begin then End markers", b.ID, idx[0]+1, idx[1]+1)
			break
		}
		f.Status, f.Detail = StatusPass, fmt.Sprintf("block %q is whole (lines %d to %d)", b.ID, idx[0]+1, idx[1]+1)
	default:
		f.Detail = fmt.Sprintf("block %q has %d marker lines: duplicated", b.ID, len(idx))
	}
	return f
}

// engineRecord is C5: the engine record, read as JSON into the engine's
// exported Record type, is idle and holds no recovery claim. The engine's
// own read path is not used: it takes the journal lock.
func (c *checker) engineRecord() ([]Finding, error) {
	path := filepath.Join(c.in.JournalDir, recordFile)
	f := Finding{Check: CheckEngineRecord, Unit: OwnerEngine, Path: path, Status: StatusFail}
	data, err := c.root.read(path)
	if errors.Is(err, fs.ErrNotExist) {
		f.Status, f.Detail = StatusPass, "no record: no run has started here"
		return []Finding{f}, nil
	}
	if err != nil {
		return []Finding{unreadable(CheckEngineRecord, OwnerEngine, path, err)}, nil
	}
	var rec engine.Record
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		f.Detail = "record does not decode: " + err.Error()
		return []Finding{f}, nil
	}
	if rec.Op != engine.OpApply {
		f.Detail = fmt.Sprintf("record has unknown operation %q", rec.Op)
		return []Finding{f}, nil
	}
	switch rec.Status {
	case engine.StatusIdle:
		if rec.Claim != nil {
			f.Detail = fmt.Sprintf("idle record still holds a recovery claim by pid %d", rec.Claim.Claimant.PID)
			break
		}
		f.Status, f.Detail = StatusPass, "idle"
	case engine.StatusApplying, engine.StatusRestoring, engine.StatusRestored:
		f.Detail = fmt.Sprintf("run %s of unit %s is %s; ", rec.RunID, rec.Unit, rec.Status)
		if rec.Claim == nil {
			f.Detail += "recovery is due and unclaimed"
		} else {
			f.Detail += fmt.Sprintf("recovery is claimed by pid %d; check that it is still running", rec.Claim.Claimant.PID)
		}
	default:
		f.Detail = fmt.Sprintf("record has unknown status %q", rec.Status)
	}
	return []Finding{f}, nil
}
