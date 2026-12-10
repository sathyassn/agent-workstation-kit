package remotedesktop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	cfgFilePerm     = fs.FileMode(0o644)
	planIDPrefix    = "remote-desktop-"
	planIDDigestLen = 16
)

// Display server identifiers and Verify check names (TSK-048).
const (
	DisplayWayland = "wayland"
	DisplayX11     = "x11"
	DisplayAqua    = "aqua"

	CheckNoMachineServer contract.CheckName = "nomachine-server-cfg"
	CheckNoMachineNode   contract.CheckName = "nomachine-node-cfg"
	CheckMacOSScreen     contract.CheckName = "macos-screen-sharing"
)

// BackupReader is the transaction view Revert uses to restore pre-apply files
// byte-for-byte from durable backups.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// FileState is the read-only metadata and content of one host file.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// MacOSScreenSharingState is the read-only Screen Sharing privacy state on macOS.
type MacOSScreenSharingState struct {
	Enabled          bool
	CurtainAvailable bool
	CurtainEnabled   bool
	LockOnDisconnect bool
}

// Host is the read-only host view the remote-desktop unit needs.
type Host interface {
	OS() string
	// LocalLogin reports whether a person also logs in locally at the desk.
	LocalLogin(ctx context.Context) (bool, error)
	// DisplayServer returns "wayland", "x11", or "aqua".
	DisplayServer(ctx context.Context) (string, error)
	// ReadFile reads path without following symlinks.
	ReadFile(ctx context.Context, path string) (FileState, error)
	// DirExists reports whether dir exists as a real directory.
	DirExists(ctx context.Context, dir string) (bool, error)
	// MacOSScreenSharing reads macOS Screen Sharing curtain and lock state.
	MacOSScreenSharing(ctx context.Context) (MacOSScreenSharingState, error)
}

// Report is the plan's explanation: active mode and privacy settings with
// defaults and reasons, warnings (virtual keyring/local-login, Wayland
// blanking limit), and macOS gaps.
type Report struct {
	OS            string
	Mode          Mode
	DefaultMode   Mode
	ModeReason    string
	Privacy       bool
	PrivacyReason string
	SourceRef     string
	Warnings      []string
	Gaps          []string
	Notes         []string
}

type targetFile struct {
	path   string
	data   []byte
	perm   fs.FileMode
	before contract.Digest
	action contract.ChangeAction
}

type build struct {
	os       string
	cfg      Config
	preset   PresetDefault
	files    map[string]targetFile
	order    []string
	warnings []string
	gaps     []string
	notes    []string
	blocked  []string
}

// Unit implements contract.Unit for contract.UnitRemoteDesktop (TSK-048, EPC-017).
type Unit struct {
	host Host

	mu      sync.Mutex
	planned map[contract.PlanID]*build
}

var _ contract.Unit = (*Unit)(nil)

// New returns a remote-desktop unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:    host,
		planned: map[contract.PlanID]*build{},
	}
}

// ID returns contract.UnitRemoteDesktop.
func (u *Unit) ID() contract.UnitID { return contract.UnitRemoteDesktop }

// Describe declares the remote-desktop unit's root scope and managed config paths.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	osName := u.host.OS()
	switch osName {
	case osLinux:
		return contract.Description{
			Unit:           u.ID(),
			Scope:          contract.ScopeRoot,
			DependsOn:      []contract.UnitID{contract.UnitPackages, contract.UnitFirewall},
			Capabilities:   []contract.Capability{},
			OwnedPaths:     []string{NoMachineServerCfgPath, NoMachineNodeCfgPath},
			OwnedStateKeys: []contract.StateKey{},
			Irreversible:   []string{},
			DeclaredEnv:    []string{},
		}, nil
	case osMacOS:
		return contract.Description{
			Unit:           u.ID(),
			Scope:          contract.ScopeRoot,
			DependsOn:      []contract.UnitID{contract.UnitPackages, contract.UnitFirewall},
			Capabilities:   []contract.Capability{},
			OwnedPaths:     []string{},
			OwnedStateKeys: []contract.StateKey{},
			Irreversible:   []string{},
			DeclaredEnv:    []string{},
		}, nil
	default:
		return contract.Description{}, fmt.Errorf("describe %s: %w: %q", u.ID(), ErrUnsupportedOS, osName)
	}
}

// Explain returns the mode and privacy defaults, reasons, warnings, and platform gaps.
func (u *Unit) Explain(ctx context.Context, in contract.Inputs) (Report, error) {
	b, err := u.build(ctx, in)
	if err != nil {
		return Report{}, fmt.Errorf("explain %s: %w", u.ID(), err)
	}
	return Report{
		OS:            b.os,
		Mode:          b.cfg.Mode,
		DefaultMode:   b.cfg.DefaultMode,
		ModeReason:    b.preset.ModeReason,
		Privacy:       b.cfg.Privacy,
		PrivacyReason: b.preset.PrivacyReason,
		SourceRef:     b.preset.SourceRef,
		Warnings:      slices.Clone(b.warnings),
		Gaps:          slices.Clone(b.gaps),
		Notes:         slices.Clone(b.notes),
	}, nil
}

// Plan validates the configuration and computes the exact file changes.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	b, err := u.build(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	changes := make([]contract.Change, 0, len(b.order))
	for _, path := range b.order {
		tf := b.files[path]
		changes = append(changes, contract.Change{
			Target: tf.path,
			Action: tf.action,
			Before: tf.before,
			After:  digestBytes(tf.data),
			Risk:   contract.RiskMedium,
		})
	}
	nonDefaults := b.cfg.NonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	blocked := b.blocked
	if blocked == nil {
		blocked = []string{}
	}
	p := contract.Plan{
		Unit:        u.ID(),
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   blocked,
		CannotUndo:  []string{},
	}
	d, err := planDigest(p)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	p.Digest = d
	p.ID = contract.PlanID(planIDPrefix + string(d)[:planIDDigestLen])

	u.mu.Lock()
	u.planned[p.ID] = b
	u.mu.Unlock()
	return p, nil
}

// Apply verifies no pre-apply file drift and writes each planned config file through tx.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if len(p.BlockedBy) > 0 {
		return fmt.Errorf("apply %s: %w: %v", u.ID(), ErrBlocked, p.BlockedBy)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	for _, c := range p.Changes {
		if c.Action != contract.ActionCreate && c.Action != contract.ActionReplace {
			continue
		}
		tf, ok := b.files[c.Target]
		if !ok {
			return fmt.Errorf("apply %s: %w: unexpected target %s", u.ID(), ErrPlanDrifted, c.Target)
		}
		cur, err := u.host.ReadFile(ctx, c.Target)
		if err != nil {
			return fmt.Errorf("apply %s: read %s: %w", u.ID(), c.Target, err)
		}
		if c.Action == contract.ActionCreate && cur.Exists {
			return fmt.Errorf("apply %s: %w: %s appeared after plan", u.ID(), ErrPlanDrifted, c.Target)
		}
		if c.Action == contract.ActionReplace {
			if !cur.Exists || cur.Symlink || !cur.Regular || digestBytes(cur.Data) != c.Before {
				return fmt.Errorf("apply %s: %w: %s changed after plan", u.ID(), ErrPlanDrifted, c.Target)
			}
		}
		if err := tx.WriteFile(ctx, tf.path, tf.data, tf.perm, contract.Owner{UID: 0, GID: 0}); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), tf.path, err)
		}
	}
	return nil
}

// Verify checks the live NoMachine configuration (Linux) or macOS Screen Sharing state.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	switch b.os {
	case osLinux:
		return u.verifyLinux(ctx, b)
	case osMacOS:
		return u.verifyMacOS(ctx, b)
	default:
		return contract.Result{}, fmt.Errorf("verify %s: %w: %q", u.ID(), ErrUnsupportedOS, b.os)
	}
}

func (u *Unit) verifyLinux(ctx context.Context, b *build) (contract.Result, error) {
	wantCreate := "0"
	wantSession := sessionTypesPhysical
	wantPhys := "1"
	if b.cfg.Mode == ModeVirtual {
		wantCreate = "1"
		wantSession = sessionTypesVirtual
		wantPhys = "0"
	}
	wantBlank := "0"
	wantLock := "0"
	if b.cfg.Privacy {
		wantBlank = "1"
		wantLock = "1"
	}

	var serverIssues, nodeIssues []string
	srvFile, err := u.host.ReadFile(ctx, NoMachineServerCfgPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify read %s: %w", NoMachineServerCfgPath, err)
	}
	if !srvFile.Exists || srvFile.Symlink || !srvFile.Regular {
		serverIssues = append(serverIssues, NoMachineServerCfgPath+" is missing or not a regular file")
	} else {
		st := InspectServerCfg(srvFile.Data)
		if st.CreateDisplay != wantCreate {
			serverIssues = append(serverIssues, fmt.Sprintf("CreateDisplay=%q, want %q", st.CreateDisplay, wantCreate))
		}
		if st.EnableScreenBlanking != wantBlank {
			serverIssues = append(serverIssues, fmt.Sprintf("EnableScreenBlanking=%q, want %q", st.EnableScreenBlanking, wantBlank))
		}
		if st.EnableScreenBlankingEffect != "0" {
			serverIssues = append(serverIssues, fmt.Sprintf("EnableScreenBlankingEffect=%q, want \"0\"", st.EnableScreenBlankingEffect))
		}
		if st.EnableLockScreen != wantLock {
			serverIssues = append(serverIssues, fmt.Sprintf("EnableLockScreen=%q, want %q", st.EnableLockScreen, wantLock))
		}
	}

	nodeFile, err := u.host.ReadFile(ctx, NoMachineNodeCfgPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify read %s: %w", NoMachineNodeCfgPath, err)
	}
	if !nodeFile.Exists || nodeFile.Symlink || !nodeFile.Regular {
		nodeIssues = append(nodeIssues, NoMachineNodeCfgPath+" is missing or not a regular file")
	} else {
		st := InspectNodeCfg(nodeFile.Data)
		if st.AvailableSessionTypes != wantSession {
			nodeIssues = append(nodeIssues, fmt.Sprintf("AvailableSessionTypes=%q, want %q", st.AvailableSessionTypes, wantSession))
		}
		if st.PhysicalDesktopSharing != wantPhys {
			nodeIssues = append(nodeIssues, fmt.Sprintf("PhysicalDesktopSharing=%q, want %q", st.PhysicalDesktopSharing, wantPhys))
		}
		if st.StartKeyringDaemon != "0" {
			nodeIssues = append(nodeIssues, fmt.Sprintf("StartKeyringDaemon=%q, want \"0\"", st.StartKeyringDaemon))
		}
		if st.EnableScreenBlanking != wantBlank || st.EnableScreenBlankingEffect != "0" || st.EnableLockScreen != wantLock {
			nodeIssues = append(nodeIssues, "node.cfg privacy keys do not match planned state")
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckNoMachineServer, OK: len(serverIssues) == 0, Detail: detailOrOK(serverIssues)},
		{Name: CheckNoMachineNode, OK: len(nodeIssues) == 0, Detail: detailOrOK(nodeIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(serverIssues) > 0 || len(nodeIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

func (u *Unit) verifyMacOS(ctx context.Context, b *build) (contract.Result, error) {
	st, err := u.host.MacOSScreenSharing(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify macOS Screen Sharing: %w", err)
	}
	var issues []string
	if b.cfg.Privacy && st.Enabled {
		if st.CurtainAvailable && !st.CurtainEnabled {
			issues = append(issues, "Screen Sharing curtain mode is available but not enabled")
		}
		if !st.LockOnDisconnect {
			issues = append(issues, "Screen Sharing lock-on-disconnect is not enabled")
		}
	}
	outcome := contract.OutcomeVerified
	if len(issues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{
		Unit:    u.ID(),
		Outcome: outcome,
		Checks: []contract.CheckResult{
			{Name: CheckMacOSScreen, OK: len(issues) == 0, Detail: detailOrOK(issues)},
		},
	}, nil
}

// Revert restores each earlier configuration file byte-for-byte from durable
// backups, refusing to clobber post-apply edits.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	for _, ch := range r.Changes {
		if (ch.Action == contract.ActionCreate || ch.Action == contract.ActionReplace) && ch.After != "" {
			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists || cur.Symlink || !cur.Regular || digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
		}
	}

	reader, _ := tx.(BackupReader)
	for i := len(r.Changes) - 1; i >= 0; i-- {
		ch := r.Changes[i]
		switch ch.Action {
		case contract.ActionCreate:
			if err := tx.Remove(ctx, ch.Target); err != nil {
				return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionReplace:
			if reader == nil {
				return fmt.Errorf("revert %s: %w: no backup reader for %s", u.ID(), ErrBackupMissing, ch.Target)
			}
			orig, ok := reader.Backup(ch.Backup)
			if !ok {
				return fmt.Errorf("revert %s: %w: backup %s for %s", u.ID(), ErrBackupMissing, ch.Backup, ch.Target)
			}
			perm := cfgFilePerm
			if cur, err := u.host.ReadFile(ctx, ch.Target); err == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
				perm = cur.Mode
			}
			if err := tx.WriteFile(ctx, ch.Target, orig, perm, contract.Owner{UID: 0, GID: 0}); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}
	return nil
}

// Status reports whether the live host matches the default configuration.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: u.host.OS()}}
	p, err := u.Plan(ctx, in)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	res, err := u.Verify(ctx, p)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	var drift []string
	for _, c := range res.Checks {
		if !c.OK {
			drift = append(drift, c.Detail)
		}
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: res.Outcome == contract.OutcomeVerified,
		Drift:   drift,
	}, nil
}

func (u *Unit) build(ctx context.Context, in contract.Inputs) (*build, error) {
	osName := in.Platform.OS
	if osName == "" {
		osName = u.host.OS()
	}
	if osName != osLinux && osName != osMacOS {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedOS, osName)
	}
	if hostOS := u.host.OS(); hostOS != "" && hostOS != osName {
		return nil, fmt.Errorf("%w: plan OS %q does not match host OS %q", ErrUnsupportedOS, osName, hostOS)
	}

	preset, err := PresetDefaults()
	if err != nil {
		return nil, err
	}
	localLogin, err := u.host.LocalLogin(ctx)
	if err != nil {
		return nil, fmt.Errorf("check local login: %w", err)
	}
	cfg, err := ParseConfig(osName, localLogin, in.Config)
	if err != nil {
		return nil, err
	}

	b := &build{
		os:     osName,
		cfg:    cfg,
		preset: preset,
		files:  map[string]targetFile{},
	}

	switch osName {
	case osLinux:
		if err := u.buildLinux(ctx, b); err != nil {
			return nil, err
		}
	case osMacOS:
		if err := u.buildMacOS(ctx, b); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (u *Unit) buildLinux(ctx context.Context, b *build) error {
	if b.cfg.Mode == ModeVirtual {
		b.warnings = append(b.warnings,
			"virtual mode (CreateDisplay 1): the login keyring stays locked in a virtual session; unlock it manually (Passwords and Keys / gnome-keyring-daemon) after connecting, and NEVER also log in locally at the console with the same account.",
		)
	}
	display, err := u.host.DisplayServer(ctx)
	if err != nil {
		return fmt.Errorf("read display server: %w", err)
	}
	if b.cfg.Privacy && strings.EqualFold(display, DisplayWayland) {
		b.notes = append(b.notes,
			"Wayland limit: screen blanking blanks the physical display while connected, but does not block local keyboard or mouse input on Wayland.",
		)
	}

	targets := []struct {
		path   string
		render func([]byte, Config) []byte
	}{
		{path: NoMachineServerCfgPath, render: RenderServerCfg},
		{path: NoMachineNodeCfgPath, render: RenderNodeCfg},
	}
	for _, t := range targets {
		cur, err := u.host.ReadFile(ctx, t.path)
		if err != nil {
			return fmt.Errorf("read %s: %w", t.path, err)
		}
		switch {
		case !cur.Exists:
			ok, err := u.host.DirExists(ctx, filepath.Dir(t.path))
			if err != nil {
				return fmt.Errorf("check %s: %w", filepath.Dir(t.path), err)
			}
			if !ok {
				b.blocked = append(b.blocked, fmt.Sprintf("%s: folder %s is missing; install NoMachine first", t.path, filepath.Dir(t.path)))
				continue
			}
			b.add(targetFile{
				path:   t.path,
				data:   t.render(nil, b.cfg),
				perm:   cfgFilePerm,
				action: contract.ActionCreate,
			})
		case cur.Symlink || !cur.Regular:
			b.blocked = append(b.blocked, fmt.Sprintf("%s is a symlink or not a regular file; review it by hand", t.path))
		default:
			rendered := t.render(cur.Data, b.cfg)
			perm := cur.Mode
			if perm == 0 {
				perm = cfgFilePerm
			}
			action := contract.ActionReplace
			if bytes.Equal(cur.Data, rendered) {
				action = contract.ActionNone
			}
			b.add(targetFile{
				path:   t.path,
				data:   rendered,
				perm:   perm,
				before: digestBytes(cur.Data),
				action: action,
			})
		}
	}
	return nil
}

func (u *Unit) buildMacOS(ctx context.Context, b *build) error {
	st, err := u.host.MacOSScreenSharing(ctx)
	if err != nil {
		return fmt.Errorf("read macOS Screen Sharing: %w", err)
	}
	b.gaps = append(b.gaps,
		"macOS Screen Sharing and NoMachine always share the physical console session; virtual desktops are not supported.",
		"macOS Screen Sharing High Performance mode uses a virtual display capped at 3840x2160 or 1920x1080 HiDPI (ultrawide 5K2K monitors cannot be matched 1:1) and requires Apple silicon on both sides, macOS 14+, and UDP 5900-5902.",
	)
	if b.cfg.Privacy && !st.CurtainAvailable {
		b.gaps = append(b.gaps,
			"macOS Screen Sharing curtain mode is unavailable on this host (requires Apple Remote Desktop / MDM curtain entitlement); lock-on-disconnect still applies.",
		)
	}
	return nil
}

func (b *build) add(tf targetFile) {
	b.files[tf.path] = tf
	b.order = append(b.order, tf.path)
}

func (u *Unit) lookup(id contract.PlanID) (*build, error) {
	u.mu.Lock()
	b, ok := u.planned[id]
	u.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownPlan, id)
	}
	return b, nil
}

func digestBytes(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func planDigest(p contract.Plan) (contract.Digest, error) {
	type canonical struct {
		Unit        contract.UnitID      `json:"unit"`
		Changes     []contract.Change    `json:"changes"`
		NonDefaults []contract.ConfigKey `json:"non_defaults"`
		BlockedBy   []string             `json:"blocked_by"`
		CannotUndo  []string             `json:"cannot_undo"`
	}
	b, err := json.Marshal(canonical{
		Unit:        p.Unit,
		Changes:     p.Changes,
		NonDefaults: p.NonDefaults,
		BlockedBy:   p.BlockedBy,
		CannotUndo:  p.CannotUndo,
	})
	if err != nil {
		return "", fmt.Errorf("marshal canonical plan: %w", err)
	}
	return digestBytes(b), nil
}

func detailOrOK(issues []string) string {
	if len(issues) == 0 {
		return "ok"
	}
	return strings.Join(issues, "; ")
}
