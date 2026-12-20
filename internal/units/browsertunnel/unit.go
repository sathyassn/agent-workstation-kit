// Package browsertunnel manages the SSH client entries and the Linux
// workstation's browser hook setting.
package browsertunnel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Errors returned by the browser-tunnel unit.
var (
	ErrConfig = errors.New("invalid browser-tunnel configuration")
	ErrDrift  = errors.New("browser-tunnel files changed")
	ErrTx     = errors.New("browser-tunnel requires file transactions")
)

const (
	linuxOS  = "linux"
	darwinOS = "darwin"

	separateReason = "Browser sign-in requires one account for the hook and SSH fetch"
	macHookReason  = "The browser hook is supported on Linux workstations"
)

// HookSetting selects what to do with the workstation's shell block.
type HookSetting string

// Hook settings. The zero value leaves the shell block alone.
const (
	HookUnchanged HookSetting = ""
	HookEnable    HookSetting = "enable"
	HookDisable   HookSetting = "disable"
)

// Options specifies the requested edits for one account. An empty OS uses
// the running system.
type Options struct {
	Home        string
	OS          string
	HostChanges []HostChange
	Hook        HookSetting
}

// Unit implements the browser-tunnel file changes.
type Unit struct {
	sshConfig string
	hostFile  string
	zshenv    string
	os        string
	hosts     []HostChange
	hook      HookSetting
}

var _ contract.Unit = (*Unit)(nil)

// New validates the request without reading or modifying the account's files.
func New(opts Options) (*Unit, error) {
	if !filepath.IsAbs(opts.Home) || filepath.Clean(opts.Home) != opts.Home || opts.Home == "/" {
		return nil, fmt.Errorf("%w: home must be a clean absolute account path", ErrConfig)
	}
	if opts.OS == "" {
		opts.OS = runtime.GOOS
	}
	if opts.OS != linuxOS && opts.OS != darwinOS {
		return nil, fmt.Errorf("%w: the client must run on Linux or macOS", ErrConfig)
	}
	if opts.Hook != HookUnchanged && opts.Hook != HookEnable && opts.Hook != HookDisable {
		return nil, fmt.Errorf("%w: unknown hook setting", ErrConfig)
	}
	if err := validateHostChanges(opts.HostChanges); err != nil {
		return nil, err
	}
	return &Unit{
		sshConfig: filepath.Join(opts.Home, ".ssh", "config"),
		hostFile:  filepath.Join(opts.Home, ".ssh", "config.d", "agent-workstations"),
		zshenv:    filepath.Join(opts.Home, ".zshenv"),
		os:        opts.OS,
		hosts:     slices.Clone(opts.HostChanges),
		hook:      opts.Hook,
	}, nil
}

// ID is the generated unit ID.
func (*Unit) ID() contract.UnitID { return contract.UnitBrowserTunnel }

// Describe declares the files this request can change.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	d := contract.Description{Unit: u.ID(), Scope: contract.ScopeUser}
	if len(u.hosts) > 0 {
		d.OwnedPaths = append(d.OwnedPaths, u.hostFile, u.sshConfig)
	}
	if u.os == linuxOS && u.hook != HookUnchanged {
		d.OwnedPaths = append(d.OwnedPaths, u.zshenv)
	}
	return d, contextError(ctx)
}

// Plan reads the managed files and binds each desired edit to their current
// and desired byte digests.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p := contract.Plan{Unit: u.ID()}
	if err := contextError(ctx); err != nil {
		return p, err
	}
	if in.Platform.OS != "" && in.Platform.OS != u.os {
		return p, fmt.Errorf("%w: plan platform differs from the target platform", ErrConfig)
	}
	if in.Topology == contract.TopologySeparate {
		skip(&p, separateReason)
		return p, nil
	}
	if in.Topology != "" && in.Topology != contract.TopologySingle {
		return p, fmt.Errorf("%w: unknown account topology", ErrConfig)
	}
	if u.os == darwinOS && u.hook != HookUnchanged {
		if len(u.hosts) == 0 {
			skip(&p, macHookReason)
			return p, nil
		}
		// As specified by SPC-002, the reason applies to the workstation
		// hook. The plan still includes the requested client host edits.
		p.BlockedBy = append(p.BlockedBy, macHookReason)
	}
	edits, err := u.edits(ctx)
	if err != nil {
		return p, err
	}
	for _, e := range edits {
		p.Changes = append(p.Changes, e.change)
	}
	return p, nil
}

func skip(p *contract.Plan, reason string) {
	outcome := contract.OutcomeSkipped
	p.Outcome = &outcome
	p.BlockedBy = []string{reason}
}

func skipped(p contract.Plan) bool {
	return p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0
}

type fileEdit struct {
	change contract.Change
	data   []byte
}

func (u *Unit) edits(ctx context.Context) ([]fileEdit, error) {
	var edits []fileEdit
	if len(u.hosts) > 0 {
		hosts, err := planEdit(ctx, u.hostFile, u.updateHosts)
		if err != nil {
			return nil, err
		}
		if hosts.data != nil {
			edits = append(edits, hosts)
		}
		include, err := planEdit(ctx, u.sshConfig, func(data []byte) ([]byte, error) {
			return includeBlock().edit(data, hosts.data != nil)
		})
		if err != nil {
			return nil, err
		}
		// Install the file before including it. Remove the Include before
		// deleting the last host file.
		edits = append(edits, include)
		if hosts.data == nil {
			edits = append(edits, hosts)
		}
	}
	if u.os == linuxOS && u.hook != HookUnchanged {
		hook, err := planEdit(ctx, u.zshenv, func(data []byte) ([]byte, error) {
			return hookBlock().edit(data, u.hook == HookEnable)
		})
		if err != nil {
			return nil, err
		}
		edits = append(edits, hook)
	}
	return edits, nil
}

func planEdit(ctx context.Context, path string, edit func([]byte) ([]byte, error)) (fileEdit, error) {
	before, err := readFile(ctx, path)
	if err != nil {
		return fileEdit{}, err
	}
	after, err := edit(before)
	if err != nil {
		return fileEdit{}, err
	}
	return newEdit(path, before, after), nil
}

func newEdit(path string, before, after []byte) fileEdit {
	ch := contract.Change{Target: path, Before: digest(before), After: digest(after), Risk: contract.RiskLow}
	switch {
	case ch.Before == ch.After:
		ch.Action = contract.ActionNone
	case before == nil:
		ch.Action = contract.ActionCreate
	case after == nil:
		ch.Action = contract.ActionRemove
	default:
		ch.Action = contract.ActionReplace
	}
	return fileEdit{change: ch, data: after}
}

func digest(data []byte) contract.Digest {
	if data == nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// Apply uses the approved file changes. Changes to the request or to the
// previewed bytes require a new plan.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if p.Unit != u.ID() {
		return fmt.Errorf("%w: %w: plan belongs to a different unit", contract.ErrApplyPreflight, ErrConfig)
	}
	if skipped(p) {
		return contextError(ctx)
	}
	edits, err := u.edits(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if len(edits) != len(p.Changes) {
		return fmt.Errorf("%w: %w: request differs from its preview", contract.ErrApplyPreflight, ErrDrift)
	}
	for i, e := range edits {
		if e.change != p.Changes[i] {
			return fmt.Errorf("%w: %w: preview no longer matches %q", contract.ErrApplyPreflight, ErrDrift, e.change.Target)
		}
	}
	return applyEdits(ctx, tx, edits)
}

func applyEdits(ctx context.Context, tx contract.Tx, edits []fileEdit) error {
	for _, e := range edits {
		if e.change.Action == contract.ActionNone {
			continue
		}
		files, ok := tx.(contract.FileTx)
		if !ok {
			return ErrTx
		}
		if err := files.ReplaceFile(ctx, e.change.Target, e.change.Before, e.data); err != nil {
			return fmt.Errorf("change %q: %w", e.change.Target, err)
		}
	}
	return nil
}

// Verify compares live bytes to the approved result for every managed path.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	r := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeFailed}
	if p.Unit != u.ID() {
		return r, fmt.Errorf("%w: plan belongs to a different unit", ErrConfig)
	}
	if skipped(p) {
		r.Outcome = contract.OutcomeSkipped
		return r, contextError(ctx)
	}
	r.Outcome = contract.OutcomeVerified
	for _, ch := range p.Changes {
		if ch.Target != u.hostFile && ch.Target != u.sshConfig && ch.Target != u.zshenv {
			return r, fmt.Errorf("%w: plan has an unknown file", ErrConfig)
		}
		data, err := readFile(ctx, ch.Target)
		if err != nil {
			r.Outcome = contract.OutcomeFailed
			return r, err
		}
		check := contract.CheckResult{Name: "browser-tunnel-file", OK: digest(data) == ch.After, Detail: ch.Target}
		r.Checks = append(r.Checks, check)
		if !check.OK {
			r.Outcome = contract.OutcomeStale
		}
	}
	return r, contextError(ctx)
}

// Status reports whether the requested settings are already in place and
// distinguishes first installs from drift on existing managed state.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	return u.StatusWithReceipt(ctx, nil)
}

// StatusWithReceipt reports live status using the last verified receipt when
// available so first installs are not misreported as drift while manual
// changes to managed files or blocks are detected.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	return u.StatusWithReceiptBackup(ctx, last, nil)
}

// StatusWithReceiptBackup reports live status using the last verified receipt
// and its verified backups so removal or re-addition of a previously verified
// managed block in a shared file is detected as drift without misclassifying
// fresh installs, intentional disables or foreign edits.
func (u *Unit) StatusWithReceiptBackup(
	ctx context.Context,
	last *contract.Receipt,
	readBackup func(ctx context.Context, run contract.RunID, path string) ([]byte, error),
) (contract.Status, error) {
	s := contract.Status{Unit: u.ID(), LastReceipt: last}
	edits, err := u.edits(ctx)
	if err != nil {
		return s, err
	}
	s.Applied = len(edits) > 0
	for _, e := range edits {
		if e.change.Action != contract.ActionNone {
			s.Applied = false
		}
	}
	var verifiedHost, verifiedSSH, verifiedHook *contract.AppliedChange
	var fallbackRun contract.RunID
	if last != nil && last.Outcome == contract.OutcomeVerified && last.Unit == u.ID() {
		fallbackRun = last.RunID
		for i := range last.Changes {
			ch := last.Changes[i]
			switch ch.Target {
			case u.hostFile:
				verifiedHost = &ch
			case u.sshConfig:
				verifiedSSH = &ch
			case u.zshenv:
				verifiedHook = &ch
			}
		}
	}
	addDrift := func(target string) {
		if !slices.Contains(s.Drift, target) {
			s.Drift = append(s.Drift, target)
		}
	}
	if len(u.hosts) > 0 {
		hostBefore, err := readFile(ctx, u.hostFile)
		if err != nil {
			return s, err
		}
		sshBefore, err := readFile(ctx, u.sshConfig)
		if err != nil {
			return s, err
		}
		incRegion, err := includeBlock().find(sshBefore)
		if err != nil {
			return s, err
		}
		if verifiedHost != nil {
			if verifiedHost.Action == contract.ActionRemove {
				if hostBefore != nil {
					addDrift(u.hostFile)
				}
			} else if verifiedHost.After != "" && digest(hostBefore) != verifiedHost.After {
				addDrift(u.hostFile)
			}
		}
		verifiedSSHState, err := verifiedBlockState(ctx, includeBlock(), verifiedSSH, fallbackRun, readBackup)
		if err != nil {
			return s, err
		}
		if (verifiedSSHState == blockEnabled && !incRegion.present()) ||
			(verifiedSSHState == blockDisabled && incRegion.present()) {
			addDrift(u.sshConfig)
		}
		hostsInstalled := hostBefore != nil || incRegion.present()
		if hostsInstalled {
			if hostBefore == nil {
				addDrift(u.hostFile)
			} else if verifiedHost == nil {
				hosts, err := readHosts(hostBefore)
				if err != nil {
					return s, err
				}
				for _, ch := range u.hosts {
					if ch.Action == HostSet {
						if existing, ok := hosts[ch.Alias]; ok && existing != ch.HostName {
							addDrift(u.hostFile)
						}
					}
				}
			}
			if !incRegion.present() {
				addDrift(u.sshConfig)
			} else {
				canonicalSSH, err := includeBlock().edit(sshBefore, true)
				if err != nil {
					return s, err
				}
				if !bytes.Equal(canonicalSSH, sshBefore) {
					addDrift(u.sshConfig)
				}
			}
		}
	}
	if u.os == linuxOS && u.hook != HookUnchanged {
		zshenvBefore, err := readFile(ctx, u.zshenv)
		if err != nil {
			return s, err
		}
		hookRegion, err := hookBlock().find(zshenvBefore)
		if err != nil {
			return s, err
		}
		verifiedHookState, err := verifiedBlockState(ctx, hookBlock(), verifiedHook, fallbackRun, readBackup)
		if err != nil {
			return s, err
		}
		if hookRegion.present() {
			if verifiedHookState == blockDisabled {
				addDrift(u.zshenv)
			} else {
				canonicalZsh, err := hookBlock().edit(zshenvBefore, true)
				if err != nil {
					return s, err
				}
				if !bytes.Equal(canonicalZsh, zshenvBefore) {
					addDrift(u.zshenv)
				}
			}
		} else if verifiedHookState == blockEnabled {
			addDrift(u.zshenv)
		}
	}
	if len(s.Drift) > 0 {
		s.Applied = false
	}
	return s, nil
}

type blockState uint8

const (
	blockUnknown blockState = iota
	blockEnabled
	blockDisabled
)

func verifiedBlockState(
	ctx context.Context,
	b managedBlock,
	ch *contract.AppliedChange,
	fallbackRun contract.RunID,
	readBackup func(ctx context.Context, run contract.RunID, path string) ([]byte, error),
) (blockState, error) {
	if ch == nil {
		return blockUnknown, nil
	}
	switch ch.Action {
	case contract.ActionCreate:
		return blockEnabled, nil
	case contract.ActionRemove:
		return blockDisabled, nil
	case contract.ActionReplace:
		if readBackup == nil {
			return blockUnknown, nil
		}
		runID := backupRunID(ch.Backup, ch.Target, fallbackRun)
		if runID == "" {
			return blockUnknown, fmt.Errorf("%w: missing backup run for %q", ErrConfig, ch.Target)
		}
		backup, err := readBackup(ctx, runID, ch.Target)
		if err != nil {
			return blockUnknown, fmt.Errorf("read verified backup for %q: %w", ch.Target, err)
		}
		if digest(backup) != ch.Before {
			return blockUnknown, fmt.Errorf("%w: backup for %q differs from the receipt", ErrDrift, ch.Target)
		}
		enabled, err := b.edit(backup, true)
		if err != nil {
			return blockUnknown, err
		}
		if digest(enabled) == ch.After {
			return blockEnabled, nil
		}
		disabled, err := b.edit(backup, false)
		if err != nil {
			return blockUnknown, err
		}
		if digest(disabled) == ch.After {
			return blockDisabled, nil
		}
		// Any verified replacement that does not match the block-removed image
		// left a managed block in place (for example, a prior template body or
		// a revert that restored an earlier managed block).
		if ch.After != "" {
			return blockEnabled, nil
		}
		return blockUnknown, nil
	default:
		return blockUnknown, nil
	}
}

func backupRunID(ref contract.BackupRef, target string, fallback contract.RunID) contract.RunID {
	if run, path, ok := strings.Cut(string(ref), ":"); ok && run != "" && path == target {
		return contract.RunID(run)
	}
	return fallback
}

func contextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("browser tunnel: %w", err)
	}
	return nil
}

// readFile never follows a link or waits on a FIFO. An absent file has nil
// bytes, which is distinct from an existing empty file.
func readFile(ctx context.Context, path string) ([]byte, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	dir, err := platform.OpenDirNoFollow(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("stat %q: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return nil, fmt.Errorf("%w: %q must be a regular file with one link", ErrConfig, path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	if int64(len(data)) != st.Size {
		return nil, fmt.Errorf("%w: %q changed during the read", ErrDrift, path)
	}
	return data, nil
}
