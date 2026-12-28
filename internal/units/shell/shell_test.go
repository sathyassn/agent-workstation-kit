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
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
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
	declared      map[string]bool
	backups       map[contract.BackupRef][]byte
	failWriteOnce bool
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
	if r.failWriteOnce {
		r.failWriteOnce = false
		return errors.New("injected write interruption")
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
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Containment:     platformtest.NewContainment(table),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc008"}},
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

	// Load durable backup bytes from the real engine backup manifest on disk.
	backupDir := filepath.Join(journalDir, "backups", string(receipt.RunID))
	rawManifest, err := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // manifest under t.TempDir()
	if err != nil {
		t.Fatalf("read backup manifest: %v", err)
	}
	var manifest engine.Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatalf("unmarshal backup manifest: %v", err)
	}
	copyByPath := map[string]string{}
	for _, en := range manifest.Entries {
		if en.Kind == engine.KindFile && en.Data != "" {
			copyByPath[en.Path] = en.Data
		}
	}

	desc, _ := unit.Describe(ctx)
	rtx := &revertTx{declared: map[string]bool{}, backups: map[contract.BackupRef][]byte{}, failWriteOnce: true}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionReplace {
			copyName, ok := copyByPath[ch.Target]
			if !ok {
				t.Fatalf("no durable backup entry in manifest for %s", ch.Target)
			}
			backupBytes, err := os.ReadFile(filepath.Join(backupDir, copyName)) //nolint:gosec // backup file under t.TempDir()
			if err != nil {
				t.Fatalf("read durable backup %s: %v", copyName, err)
			}
			rtx.backups[ch.Backup] = backupBytes
		}
	}

	// Simulate an interrupted Revert: .zsh_plugins.txt is removed, then .zshrc
	// restore fails mid-way. Retrying Revert MUST accept the already-absent
	// plugin file instead of failing with ErrPlanDrifted, restore .zshrc
	// byte-for-byte, and be idempotent on a subsequent repeat call.
	freshUnit := shell.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected interruption on first Revert")
	}
	if _, err := os.Stat(pluginsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .zsh_plugins.txt already removed before interruption, got err=%v", err)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert after interruption: %v", err)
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
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}

func TestZshSubshellSkipsInteractiveExtrasWhenCLAUDECODESet(t *testing.T) {
	t.Parallel()
	zshPath, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed on test host")
	}

	body, err := shell.RenderBlockBody(shell.PromptStarship)
	if err != nil {
		t.Fatalf("RenderBlockBody: %v", err)
	}
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	starshipStub := filepath.Join(binDir, "starship")
	if err := os.WriteFile(starshipStub, []byte("#!/bin/sh\necho 'STARSHIP_MARKER=1'\n"), 0o700); err != nil { //nolint:gosec // executable test stub in temp dir
		t.Fatalf("write starship stub: %v", err)
	}
	rcFile := filepath.Join(tmp, "test.zshrc")
	if err := os.WriteFile(rcFile, []byte(body), 0o600); err != nil {
		t.Fatalf("write test.zshrc: %v", err)
	}

	probeScript := fmt.Sprintf(
		"source %q; "+
			"if alias ll >/dev/null 2>&1; then echo LL=ON; else echo LL=OFF; fi; "+
			"echo STARSHIP=${STARSHIP_MARKER:-OFF}; "+
			"if (( $+functions[compdef] )); then echo COMPINIT=ON; else echo COMPINIT=OFF; fi",
		rcFile,
	)

	// 1. Both CLAUDECODE=1 and empty CLAUDECODE= (variable present) MUST skip
	// interactive extras (ll, starship, compinit) even in an interactive -i zsh.
	for _, tc := range []struct {
		name string
		env  string
	}{
		{name: "non-empty", env: "CLAUDECODE=1"},
		{name: "empty-present", env: "CLAUDECODE="},
	} {
		home := filepath.Join(tmp, "home-"+tc.name)
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", home, err)
		}
		cmdAgent := exec.Command(zshPath, "-f", "-i", "-c", probeScript) //nolint:gosec // constant zsh invocation on temp file
		cmdAgent.Env = []string{"HOME=" + home, "PATH=" + binDir + ":/usr/bin:/bin", tc.env}
		outAgent, err := cmdAgent.CombinedOutput()
		if err != nil {
			t.Fatalf("zsh (%s) failed: %v\n%s", tc.name, err, outAgent)
		}
		s := string(outAgent)
		if !strings.Contains(s, "LL=OFF") || !strings.Contains(s, "STARSHIP=OFF") || !strings.Contains(s, "COMPINIT=OFF") {
			t.Fatalf("expected all interactive extras skipped for %s, got:\n%s", tc.name, s)
		}
		if _, err := os.Stat(filepath.Join(home, ".cache", "zsh", "zcompdump")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no zcompdump created for %s, got err=%v", tc.name, err)
		}
	}

	// 2. Without CLAUDECODE in an interactive -i zsh, ll, starship, and compinit MUST load.
	humanHome := filepath.Join(tmp, "home-human")
	if err := os.MkdirAll(humanHome, 0o700); err != nil {
		t.Fatalf("mkdir humanHome: %v", err)
	}
	cmdHuman := exec.Command(zshPath, "-f", "-i", "-c", probeScript) //nolint:gosec // constant zsh invocation on temp file
	cmdHuman.Env = []string{"HOME=" + humanHome, "PATH=" + binDir + ":/usr/bin:/bin"}
	outHuman, err := cmdHuman.CombinedOutput()
	if err != nil {
		t.Fatalf("zsh interactive human shell failed: %v\n%s", err, outHuman)
	}
	sHuman := string(outHuman)
	if !strings.Contains(sHuman, "LL=ON") || !strings.Contains(sHuman, "STARSHIP=1") || !strings.Contains(sHuman, "COMPINIT=ON") {
		t.Fatalf("expected ll, starship, and compinit active in interactive human shell, got:\n%s", sHuman)
	}
}

// The engine asks for the status under its lock before it writes. Without a
// finished run, only a block with other contents than the kit's stops it.
func TestStatusWithoutAReceiptNamesAnotherBlock(t *testing.T) {
	t.Parallel()
	block := func(body string) string { return shell.BlockBegin + "\n" + body + shell.BlockEnd + "\n" }
	body, err := shell.RenderBlockBody(shell.PromptDefault)
	if err != nil {
		t.Fatal(err)
	}
	starship, err := shell.RenderBlockBody(shell.PromptStarship)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		text  string
		stops bool
	}{
		"no block":                      {"alias a=b\n", false},
		"the block of the kit":          {block(body), false},
		"the block with another choice": {block(starship), false},
		"a person's line":               {block("export MINE=1\n"), true},
		"a line added":                  {block(body + "export MINE=1\n"), true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, shell.ZshrcFilename), []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := shell.New(shell.NewOSHost("linux", home)).StatusWithReceipt(t.Context(), nil)
			if err != nil || (len(st.Drift) > 0) != tc.stops {
				t.Fatalf("status = %+v, %v, want a difference: %t", st, err, tc.stops)
			}
			if strings.Contains(strings.Join(st.Drift, "\n"), "MINE") {
				t.Errorf("the status shows a line of the person: %q", st.Drift)
			}
		})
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
