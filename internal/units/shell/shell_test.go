package shell_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/shell"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type revertTx struct {
	declared map[string]bool
	backups  map[contract.BackupRef][]byte
}

var (
	_ contract.Tx        = (*revertTx)(nil)
	_ shell.BackupReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Emit(contract.Event) {}
func (r *revertTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return errors.New("not implemented")
}
func (r *revertTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return errors.New("not implemented")
}
func (r *revertTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return errors.New("not implemented")
}
func (r *revertTx) Package(context.Context, contract.PackageState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Service(context.Context, contract.ServiceState) error {
	return errors.New("not implemented")
}
func (r *revertTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("not implemented")
}
func (r *revertTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("not implemented")
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func TestExistingZshrcPreservesForeignContentThroughRealEngineAndExactRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	osName := "linux"
	if runtime.GOOS == "darwin" {
		osName = "macos"
	}

	homeDir := filepath.Join(realTmp, "home")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, dir := range []string{homeDir, journalDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	zshrcPath := filepath.Join(homeDir, shell.ZshrcFilename)
	pluginsPath := filepath.Join(homeDir, shell.PluginsFilename)
	origZshrc := []byte("# Existing personal config\nexport MY_CUSTOM_VAR=keep-me\n# BEGIN other-tool\neval \"$(other-tool init)\"\n# END other-tool\n")
	if err := os.WriteFile(zshrcPath, origZshrc, 0o600); err != nil {
		t.Fatalf("write orig .zshrc: %v", err)
	}

	host := shell.NewOSHost(osName, homeDir)
	unit := shell.New(host)
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: osName}}

	plan, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("unexpected blockers: %v", plan.BlockedBy)
	}

	table := platformtest.NewProcessTable("boot-epc008")
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(table),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc008"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Apply(ctx, unit, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}

	// Verify foreign content stayed byte-identical and managed block was appended.
	gotZshrc, err := os.ReadFile(zshrcPath) //nolint:gosec // temp file under t.TempDir()
	if err != nil {
		t.Fatalf("read applied .zshrc: %v", err)
	}
	if !bytes.HasPrefix(gotZshrc, origZshrc) {
		t.Fatalf("existing .zshrc content was not preserved verbatim:\ngot:\n%s", gotZshrc)
	}
	if !bytes.Contains(gotZshrc, []byte(shell.BlockBegin)) || !bytes.Contains(gotZshrc, []byte(shell.BlockEnd)) {
		t.Fatalf("managed block markers missing from .zshrc:\n%s", gotZshrc)
	}

	res, err := unit.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// Re-plan after apply must be idempotent (all ActionNone).
	plan2, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	for _, ch := range plan2.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("expected ActionNone on re-plan for %s, got %q", ch.Target, ch.Action)
		}
	}

	// Load real engine receipt and real backup bytes from disk.
	receiptEntries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(receiptEntries) != 1 {
		t.Fatalf("expected 1 receipt, got %v err=%v", receiptEntries, err)
	}
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", receiptEntries[0].Name())) //nolint:gosec // receipt under t.TempDir()
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}

	desc, _ := unit.Describe(ctx)
	rtx := &revertTx{declared: map[string]bool{}, backups: map[contract.BackupRef][]byte{}}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionReplace {
			rtx.backups[ch.Backup] = origZshrc
		}
	}

	// Cross-instance Revert restores .zshrc byte-for-byte and removes newly created .zsh_plugins.txt.
	freshUnit := shell.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	restoredZshrc, err := os.ReadFile(zshrcPath) //nolint:gosec // temp file under t.TempDir()
	if err != nil {
		t.Fatalf("read restored .zshrc: %v", err)
	}
	if !bytes.Equal(restoredZshrc, origZshrc) {
		t.Fatalf("restored .zshrc mismatch:\ngot:  %q\nwant: %q", restoredZshrc, origZshrc)
	}
	if _, err := os.Stat(pluginsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .zsh_plugins.txt removed on revert, got err=%v", err)
	}
}

func TestZshSubshellSkipsInteractiveExtrasWhenCLAUDECODESet(t *testing.T) {
	t.Parallel()
	zshPath, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed on test host")
	}

	body, err := shell.RenderBlockBody(shell.PromptDefault)
	if err != nil {
		t.Fatalf("RenderBlockBody: %v", err)
	}
	tmp := t.TempDir()
	rcFile := filepath.Join(tmp, "test.zshrc")
	if err := os.WriteFile(rcFile, []byte(body), 0o600); err != nil {
		t.Fatalf("write test.zshrc: %v", err)
	}

	// 1. With CLAUDECODE=1 (even in an interactive -i zsh), interactive aliases (ll) MUST NOT load.
	cmdAgent := exec.Command(zshPath, "-f", "-i", "-c", fmt.Sprintf("source %q; alias ll 2>/dev/null || echo NO_EXTRAS", rcFile)) //nolint:gosec // constant zsh invocation on temp file
	cmdAgent.Env = []string{"HOME=" + tmp, "PATH=/usr/bin:/bin", "CLAUDECODE=1"}
	outAgent, err := cmdAgent.CombinedOutput()
	if err != nil {
		t.Fatalf("zsh with CLAUDECODE=1 failed: %v\n%s", err, outAgent)
	}
	if !strings.Contains(string(outAgent), "NO_EXTRAS") {
		t.Fatalf("expected interactive extras skipped when CLAUDECODE=1, got:\n%s", outAgent)
	}

	// 2. Without CLAUDECODE in an interactive -i zsh, interactive alias ll MUST load.
	cmdHuman := exec.Command(zshPath, "-f", "-i", "-c", fmt.Sprintf("source %q; alias ll", rcFile)) //nolint:gosec // constant zsh invocation on temp file
	cmdHuman.Env = []string{"HOME=" + tmp, "PATH=/usr/bin:/bin"}
	outHuman, err := cmdHuman.CombinedOutput()
	if err != nil {
		t.Fatalf("zsh interactive human shell failed: %v\n%s", err, outHuman)
	}
	if !strings.Contains(string(outHuman), "ls -lah") {
		t.Fatalf("expected ll alias in interactive human shell, got:\n%s", outHuman)
	}
}

func TestPromptModesAndValidation(t *testing.T) {
	t.Parallel()
	mode, nonDef, err := shell.ParsePromptMode(nil)
	if err != nil || mode != shell.PromptDefault || nonDef {
		t.Fatalf("nil prompt = (%q, %t, %v), want (default, false, nil)", mode, nonDef, err)
	}

	starshipBody, err := shell.RenderBlockBody(shell.PromptStarship)
	if err != nil {
		t.Fatalf("RenderBlockBody(starship): %v", err)
	}
	if !strings.Contains(starshipBody, "starship init zsh") || !shell.HasAgentShellGuard(starshipBody) {
		t.Fatalf("starship body missing init or CLAUDECODE guard:\n%s", starshipBody)
	}

	for _, bad := range []string{"", "   ", "powerlevel10k"} {
		_, _, err := shell.ParsePromptMode(map[contract.ConfigKey]string{shell.ConfigKeyPrompt: bad})
		var ve *shell.ValidationError
		if !errors.As(err, &ve) || ve.Field != shell.ConfigKeyPrompt {
			t.Fatalf("ParsePromptMode(%q) = %v, want ValidationError on %s", bad, err, shell.ConfigKeyPrompt)
		}
	}
}
