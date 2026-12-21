// Package lockout is a read-only oracle for one question: can a person still
// get into this host, and is anything half-done? It reads files under a root
// and asks visudo and sshd to judge their own configuration. It never writes,
// never follows a link, and never needs the network. Each problem it finds
// names the unit that owns the fix.
package lockout

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Status is how one finding stands.
type Status string

// Statuses of a finding.
const (
	// StatusPass: the check read what it needed and found no problem.
	StatusPass Status = "pass"
	// StatusFail: the check found a problem, or could not judge for a
	// reason root would not fix.
	StatusFail Status = "fail"
	// StatusNeedsRoot: a file the check needs cannot be opened by this
	// account. It is never a pass.
	StatusNeedsRoot Status = "needs-root"
)

// CheckID names one of the oracle's checks.
type CheckID string

// The oracle's checks.
const (
	// CheckSudoers (C1): /etc/sudoers and each drop-in pass visudo -c.
	CheckSudoers CheckID = "sudoers"
	// CheckSSHD (C2): /etc/ssh/sshd_config passes sshd -t.
	CheckSSHD CheckID = "sshd"
	// CheckConsoleLogin (C3): the admin account can log in at the console.
	CheckConsoleLogin CheckID = "console-login"
	// CheckManagedBlock (C4): each listed managed block is whole or absent.
	CheckManagedBlock CheckID = "managed-block"
	// CheckEngineRecord (C5): the engine record is idle with no recovery due.
	CheckEngineRecord CheckID = "engine-record"
)

// Owner names who owns the fix for a finding: a unit, or the engine.
type Owner string

// Owners the oracle names itself. A managed block's owner is the unit the
// caller lists with it.
const (
	// OwnerAccounts owns sudoers and console login (EPC-014).
	OwnerAccounts = Owner(contract.UnitAccounts)
	// OwnerSSH owns the sshd configuration (EPC-015).
	OwnerSSH = Owner(contract.UnitSSH)
	// OwnerEngine owns the transaction record (EPC-005). The engine is not
	// a catalog unit, so it has no contract.UnitID.
	OwnerEngine Owner = "engine"
)

// Finding is one result of one check. Path is the host path the finding is
// about, as it would be on the host, not joined to the root.
type Finding struct {
	Check  CheckID
	Unit   Owner
	Path   string
	Status Status
	Detail string
}

// Report is every finding of one Check call, passes included, in check order.
type Report struct {
	Findings []Finding
}

// Clean reports whether every check ran and passed. A report with no
// findings proves nothing and is not clean.
func (r Report) Clean() bool {
	if len(r.Findings) == 0 {
		return false
	}
	for _, f := range r.Findings {
		if f.Status != StatusPass {
			return false
		}
	}
	return true
}

// Problems returns the findings that are not a pass.
func (r Report) Problems() []Finding {
	var out []Finding
	for _, f := range r.Findings {
		if f.Status != StatusPass {
			out = append(out, f)
		}
	}
	return out
}

// Block is one managed block the caller expects in a file.
type Block struct {
	// Path is the file's absolute host path.
	Path string
	// ID is the block ID; a marker line holds it as a word.
	ID contract.BlockID
	// Begin and End are the exact, distinct marker lines. Both are required:
	// a whole block is one Begin line, then one End line.
	Begin, End string
	// Unit owns the block and is named in its findings.
	Unit contract.UnitID
}

// Input is what Check reads. Every path except Root is a host path, resolved
// under Root, so a test root stands in for "/".
type Input struct {
	// Root is the absolute folder that stands for "/". It is resolved once;
	// below it no link is followed.
	Root string
	// Admin is the account that must keep a console login.
	Admin string
	// Blocks are the managed blocks to check (C4). None is allowed.
	Blocks []Block
	// JournalDir is the engine's journal folder (C5). It is required, so a
	// clean report always covers the engine record.
	JournalDir string
	// Runner runs visudo and sshd. Nothing else is run.
	Runner platform.CommandRunner
	// Visudo and SSHD are absolute binary paths; empty means /usr/sbin.
	Visudo, SSHD string
	// Now is the clock for account expiry; nil means time.Now.
	Now func() time.Time
}

// ErrInput reports an Input that Check cannot judge. It is a sentinel for
// errors.Is and is never reassigned.
var ErrInput = errors.New("lockout input refused")

const (
	defaultVisudo = "/usr/sbin/visudo"
	defaultSSHD   = "/usr/sbin/sshd"
	// validatorTimeout is how long one visudo or sshd run may take. A run
	// that takes longer is stopped and reported as a failure.
	validatorTimeout = 5 * time.Second
)

// Check runs every check under in.Root and returns its findings. It returns
// an error only for refused input, an unresolvable root or an ended ctx; a
// problem on the host is a finding, never an error.
func Check(ctx context.Context, in Input) (Report, error) {
	return check(ctx, in, validatorTimeout)
}

func check(ctx context.Context, in Input, timeout time.Duration) (Report, error) {
	in, err := normalise(in)
	if err != nil {
		return Report{}, err
	}
	if err := ctx.Err(); err != nil {
		return Report{}, fmt.Errorf("lockout check: %w", err)
	}
	root, err := filepath.EvalSymlinks(in.Root)
	if err != nil {
		return Report{}, fmt.Errorf("%w: root %q: %w", ErrInput, in.Root, err)
	}
	c := &checker{ctx: ctx, in: in, root: rootFS{dir: root}, timeout: timeout}
	var rep Report
	for _, step := range []func() ([]Finding, error){c.sudoers, c.sshd, c.consoleLogin, c.blocks, c.engineRecord} {
		found, err := step()
		if err != nil {
			return Report{}, err
		}
		rep.Findings = append(rep.Findings, found...)
	}
	return rep, nil
}

// normalise fills defaults and refuses input the checks cannot use.
func normalise(in Input) (Input, error) {
	if !filepath.IsAbs(in.Root) {
		return in, fmt.Errorf("%w: root %q is not absolute", ErrInput, in.Root)
	}
	in.Root = filepath.Clean(in.Root)
	if in.Admin == "" || strings.ContainsAny(in.Admin, ":\n\r\t /") {
		return in, fmt.Errorf("%w: admin account %q is not an account name", ErrInput, in.Admin)
	}
	if in.Runner == nil {
		return in, fmt.Errorf("%w: no command runner", ErrInput)
	}
	if in.Visudo == "" {
		in.Visudo = defaultVisudo
	}
	if in.SSHD == "" {
		in.SSHD = defaultSSHD
	}
	for _, bin := range []string{in.Visudo, in.SSHD} {
		if !filepath.IsAbs(bin) {
			return in, fmt.Errorf("%w: binary %q is not absolute", ErrInput, bin)
		}
	}
	if !cleanAbs(in.JournalDir) {
		return in, fmt.Errorf("%w: journal folder %q is not a clean absolute path", ErrInput, in.JournalDir)
	}
	for _, b := range in.Blocks {
		if err := validBlock(b); err != nil {
			return in, err
		}
	}
	if in.Now == nil {
		in.Now = time.Now
	}
	return in, nil
}

func validBlock(b Block) error {
	if !cleanAbs(b.Path) || b.Path == "/" {
		return fmt.Errorf("%w: block path %q is not a clean absolute file path", ErrInput, b.Path)
	}
	if b.ID == "" || len(strings.Fields(string(b.ID))) != 1 {
		return fmt.Errorf("%w: block in %q has no single-word ID", ErrInput, b.Path)
	}
	if !b.Unit.Valid() {
		return fmt.Errorf("%w: block %q names unknown unit %q", ErrInput, b.ID, b.Unit)
	}
	for _, m := range []string{b.Begin, b.End} {
		if m == "" || strings.ContainsAny(m, "\r\n") || !slices.Contains(strings.Fields(m), string(b.ID)) {
			return fmt.Errorf("%w: marker %q of block %q must be one line holding its ID", ErrInput, m, b.ID)
		}
	}
	if b.Begin == b.End {
		return fmt.Errorf("%w: block %q needs distinct Begin and End markers", ErrInput, b.ID)
	}
	return nil
}

// cleanAbs reports whether p is a clean absolute path, so joining it to the
// root cannot climb out of the root.
func cleanAbs(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p
}

// checker carries one Check call's state; there is no package-level state.
type checker struct {
	ctx     context.Context
	in      Input
	root    rootFS
	timeout time.Duration
}
