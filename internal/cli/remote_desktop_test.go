package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/remotedesktop"
)

func compileCLISchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.AssertFormat()

	entries, err := fs.ReadDir(wskit.SchemaFS(), "schema/json")
	if err != nil {
		t.Fatalf("read schema/json: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".schema.json") {
			continue
		}
		p := path.Join("schema/json", entry.Name())
		raw, err := fs.ReadFile(wskit.SchemaFS(), p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("unmarshal %s: %v", p, err)
		}
		if err := compiler.AddResource("https://github.com/sathyassn/agent-workstation-kit/"+p, doc); err != nil {
			t.Fatalf("add resource %s: %v", p, err)
		}
	}
	s, err := compiler.Compile("https://github.com/sathyassn/agent-workstation-kit/schema/json/" + name + ".schema.json")
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	return s
}

func validateCLIJSON(t *testing.T, schemaName string, data []byte) {
	t.Helper()
	s := compileCLISchema(t, schemaName)
	val, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("unmarshal JSON (%s): %v\nraw:\n%s", schemaName, err, string(data))
	}
	if err := s.Validate(val); err != nil {
		t.Fatalf("JSON failed %s schema: %v\nraw:\n%s", schemaName, err, string(data))
	}
}

func newCLIRemoteDesktopFixture(t *testing.T) (string, *cli.RemoteDesktopOptions, *platformtest.Containment) {
	t.Helper()
	root := t.TempDir()
	paths := remotedesktop.DefaultLinuxPaths()
	for _, p := range []string{paths.ServerCfg, paths.NodeCfg, paths.SnapshotFile} {
		dir := filepath.Join(root, filepath.Dir(filepath.Clean(p)))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, filepath.Clean(paths.ServerCfg)), []byte("CreateDisplay 1\n#EnableLockScreen 0\n"), 0o600); err != nil {
		t.Fatalf("seed server.cfg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.Clean(paths.NodeCfg)), []byte("#EnableScreenBlanking 0\n#EnableScreenBlankingEffect 1\n"), 0o600); err != nil {
		t.Fatalf("seed node.cfg: %v", err)
	}

	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private engine journal root
		t.Fatalf("chmod base: %v", err)
	}
	if platform.CheckTrustedAncestors(base) != nil {
		priv, err := os.MkdirTemp("/tmp", "wskit-cli-rd-*")
		if err != nil {
			t.Fatalf("mkdtemp /tmp: %v", err)
		}
		if err := os.Chmod(priv, 0o700); err != nil { //nolint:gosec // private engine journal root
			t.Fatalf("chmod priv: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(priv) })
		base = priv
	}
	lockDir := filepath.Join(base, "lock")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatalf("mkdir lockDir: %v", err)
	}

	table := platformtest.NewProcessTable("boot-cli-1")
	cont := platformtest.NewContainment(table)
	self := table.Spawn()
	rdOpts := &cli.RemoteDesktopOptions{
		UnitOptions: remotedesktop.Options{
			Platform: remotedesktop.PlatformLinux,
			Inspector: &remotedesktop.FSInspector{
				Root:          root,
				DisplayServer: remotedesktop.DisplayServerWayland,
			},
		},
		JournalDir:  filepath.Join(base, "journal"),
		HostLock:    filepath.Join(lockDir, "host.lock"),
		Root:        root,
		Containment: cont,
		Inspector:   table.Inspector(self),
	}
	return root, rdOpts, cont
}

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestRemoteDesktopCLIPlanApplyVerifyRevertStatusExplain(t *testing.T) {
	t.Parallel()

	t.Run("plan surfaces warnings and handovers in plain and JSON conforming to plan.schema.json", func(t *testing.T) {
		t.Parallel()
		_, rdOpts, _ := newCLIRemoteDesktopFixture(t)
		env := envMap(map[string]string{
			"WSKIT_PROFILE":                 "work",
			"WSKIT_REMOTE_DESKTOP_HEADLESS": "true",
			"WSKIT_REMOTE_DESKTOP_MODE":     "virtual",
			"WSKIT_REMOTE_DESKTOP_ACTIVATE": "handover",
		})

		var outPlain, errPlain bytes.Buffer
		err := cli.Execute(context.Background(), []string{"--plain", "remote-desktop", "plan"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &outPlain,
			Stderr:        &errPlain,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		})
		if err != nil {
			t.Fatalf("plan plain failed: %v (stderr=%q)", err, errPlain.String())
		}
		plain := outPlain.String()
		for _, want := range []string{"WARNING:", "login keyring stays locked", "UNLOCK PATH:", "RESTART HAND-OFF:"} {
			if !strings.Contains(plain, want) {
				t.Errorf("plan plain output missing %q:\n%s", want, plain)
			}
		}

		var outJSON, errJSON bytes.Buffer
		err = cli.Execute(context.Background(), []string{"--json", "remote-desktop", "plan"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &outJSON,
			Stderr:        &errJSON,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		})
		if err != nil {
			t.Fatalf("plan json failed: %v (stderr=%q)", err, errJSON.String())
		}
		validateCLIJSON(t, "plan", outJSON.Bytes())
		var decoded struct {
			Warnings  []string `json:"warnings"`
			Handovers []string `json:"handovers"`
		}
		if err := json.Unmarshal(outJSON.Bytes(), &decoded); err != nil {
			t.Fatalf("unmarshal plan json: %v", err)
		}
		if len(decoded.Warnings) == 0 || len(decoded.Handovers) == 0 {
			t.Errorf("plan --json must surface warnings and handovers: warnings=%v handovers=%v", decoded.Warnings, decoded.Handovers)
		}
	})

	t.Run("refuses virtual mode without headless flag with exit code 2", func(t *testing.T) {
		t.Parallel()
		_, rdOpts, _ := newCLIRemoteDesktopFixture(t)
		var out, errBuf bytes.Buffer
		err := cli.Execute(context.Background(), []string{"--plain", "remote-desktop", "plan"}, cli.Options{
			Stdin:  strings.NewReader(""),
			Stdout: &out,
			Stderr: &errBuf,
			Getenv: envMap(map[string]string{
				"WSKIT_PROFILE":             "work",
				"WSKIT_REMOTE_DESKTOP_MODE": "virtual",
			}),
			RemoteDesktop: rdOpts,
		})
		if err == nil {
			t.Fatal("expected refusal for virtual mode without headless=true")
		}
		if got := cli.ExitCodeFor(err); got != contract.ExitRefused {
			t.Errorf("exit code = %d, want %d (err=%v)", got, contract.ExitRefused, err)
		}
	})

	t.Run("apply previews without --apply and applies then reverts with --apply", func(t *testing.T) {
		t.Parallel()
		root, rdOpts, cont := newCLIRemoteDesktopFixture(t)
		paths := remotedesktop.DefaultLinuxPaths()
		origServer, err := os.ReadFile(filepath.Join(root, filepath.Clean(paths.ServerCfg))) //nolint:gosec // test fixture
		if err != nil {
			t.Fatalf("read orig server.cfg: %v", err)
		}
		env := envMap(map[string]string{
			"WSKIT_PROFILE": "work",
		})

		// 1. Preview without --apply: does not write files.
		var prevOut, prevErr bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--plain", "remote-desktop", "apply"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &prevOut,
			Stderr:        &prevErr,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("apply preview failed: %v", err)
		}
		if !strings.Contains(prevOut.String(), "PREVIEW") || !strings.Contains(prevOut.String(), "Wayland limit") {
			t.Errorf("apply preview missing PREVIEW or Wayland warning:\n%s", prevOut.String())
		}
		afterPreview, _ := os.ReadFile(filepath.Join(root, filepath.Clean(paths.ServerCfg))) //nolint:gosec // test fixture
		if !bytes.Equal(afterPreview, origServer) {
			t.Fatal("apply without --apply mutated server.cfg")
		}
		if len(cont.Launched()) != 0 {
			t.Fatalf("apply preview launched commands: %+v", cont.Launched())
		}

		// 2. Apply with --apply --json: writes files, runs nxserver --restart, emits JSON events on stderr.
		var applyOut, applyErr bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--json", "--apply", "remote-desktop", "apply"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &applyOut,
			Stderr:        &applyErr,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("apply --apply failed: %v (stderr=%q)", err, applyErr.String())
		}
		if len(cont.Launched()) == 0 {
			t.Fatal("apply --apply did not launch nxserver --restart")
		}
		appliedServer, _ := os.ReadFile(filepath.Join(root, filepath.Clean(paths.ServerCfg))) //nolint:gosec // test fixture
		if !strings.Contains(string(appliedServer), "CreateDisplay 0") || !strings.Contains(string(appliedServer), "EnableLockScreen 1") {
			t.Fatalf("server.cfg after apply missing expected directives:\n%s", string(appliedServer))
		}

		// 3. Status --json conforms to status.schema.json.
		var stOut, stErr bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--json", "remote-desktop", "status"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &stOut,
			Stderr:        &stErr,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("status --json failed: %v", err)
		}
		validateCLIJSON(t, "status", stOut.Bytes())

		// 4. Explain --json conforms to explain.schema.json.
		var expOut, expErr bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--json", "remote-desktop", "explain"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &expOut,
			Stderr:        &expErr,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("explain --json failed: %v", err)
		}
		validateCLIJSON(t, "explain", expOut.Bytes())

		// 5. Revert --apply restores original server.cfg byte-for-byte.
		var revOut, revErr bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--plain", "--apply", "remote-desktop", "revert"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &revOut,
			Stderr:        &revErr,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("revert --apply failed: %v (stderr=%q)", err, revErr.String())
		}
		revertedServer, _ := os.ReadFile(filepath.Join(root, filepath.Clean(paths.ServerCfg))) //nolint:gosec // test fixture
		if !bytes.Equal(revertedServer, origServer) {
			t.Errorf("server.cfg after revert differs:\ngot:\n%s\nwant:\n%s", string(revertedServer), string(origServer))
		}
	})

	t.Run("apply with handover activation keeps files and reports activation_pending", func(t *testing.T) {
		t.Parallel()
		root, rdOpts, cont := newCLIRemoteDesktopFixture(t)
		paths := remotedesktop.DefaultLinuxPaths()
		env := envMap(map[string]string{
			"WSKIT_PROFILE":                 "work",
			"WSKIT_REMOTE_DESKTOP_ACTIVATE": "handover",
		})

		var out, errBuf bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--json", "--apply", "remote-desktop", "apply"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &out,
			Stderr:        &errBuf,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("handover apply failed: %v (stderr=%q)", err, errBuf.String())
		}
		if len(cont.Launched()) != 0 {
			t.Errorf("handover apply must not launch nxserver --restart, launched %+v", cont.Launched())
		}
		var resp struct {
			Applied           bool `json:"applied"`
			FilesOK           bool `json:"files_ok"`
			Activated         bool `json:"activated"`
			ActivationPending bool `json:"activation_pending"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal handover apply json: %v", err)
		}
		if !resp.Applied || !resp.FilesOK || resp.Activated || !resp.ActivationPending {
			t.Fatalf("unexpected handover apply response: %+v", resp)
		}
		gotServer, _ := os.ReadFile(filepath.Join(root, filepath.Clean(paths.ServerCfg))) //nolint:gosec // test fixture
		if !strings.Contains(string(gotServer), "CreateDisplay 0") {
			t.Fatalf("handover apply rolled back server.cfg:\n%s", string(gotServer))
		}
	})

	t.Run("config explain works for remote_desktop schema keys", func(t *testing.T) {
		t.Parallel()
		for _, key := range []string{"remote_desktop.mode", "remote_desktop.privacy", "remote_desktop.headless", "remote_desktop.activate"} {
			var out, errBuf bytes.Buffer
			err := cli.Execute(context.Background(), []string{"--plain", "config", "explain", key}, cli.Options{
				Stdin:  strings.NewReader(""),
				Stdout: &out,
				Stderr: &errBuf,
				Getenv: envMap(nil),
			})
			if err != nil {
				t.Fatalf("config explain %s failed: %v (stderr=%q)", key, err, errBuf.String())
			}
			if !strings.Contains(out.String(), key) {
				t.Errorf("config explain %s output missing key:\n%s", key, out.String())
			}
		}
	})

	t.Run("plan reads remote_desktop section from --config profile file", func(t *testing.T) {
		t.Parallel()
		_, rdOpts, _ := newCLIRemoteDesktopFixture(t)
		baseProfile, err := os.ReadFile(filepath.Join("..", "..", "testdata", "profiles", "valid", "ready", "work-linux-ready.toml")) //nolint:gosec // repository test fixture
		if err != nil {
			t.Fatalf("read work-linux-ready.toml: %v", err)
		}
		validProfile := filepath.Join(t.TempDir(), "headless.toml")
		if err := os.WriteFile(validProfile, append(append([]byte(nil), baseProfile...), []byte("\n[remote_desktop]\nmode = \"virtual\"\nheadless = true\nactivate = \"handover\"\n")...), 0o600); err != nil { //nolint:gosec // test file inside t.TempDir()
			t.Fatalf("write validProfile: %v", err)
		}
		var out, errBuf bytes.Buffer
		err = cli.Execute(context.Background(), []string{"--json", "--config", validProfile, "remote-desktop", "plan"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &out,
			Stderr:        &errBuf,
			Getenv:        envMap(nil),
			RemoteDesktop: rdOpts,
		})
		if err != nil {
			t.Fatalf("plan --config failed: %v (stderr=%q)", err, errBuf.String())
		}
		validateCLIJSON(t, "plan", out.Bytes())
		if !strings.Contains(out.String(), "login keyring stays locked") {
			t.Errorf("plan --config missing virtual warning:\n%s", out.String())
		}

		invalidProfile := filepath.Join(t.TempDir(), "bad-virtual.toml")
		if err := os.WriteFile(invalidProfile, append(append([]byte(nil), baseProfile...), []byte("\n[remote_desktop]\nmode = \"virtual\"\n")...), 0o600); err != nil { //nolint:gosec // test file inside t.TempDir()
			t.Fatalf("write invalidProfile: %v", err)
		}
		var badOut, badErr bytes.Buffer
		err = cli.Execute(context.Background(), []string{"--plain", "--config", invalidProfile, "remote-desktop", "plan"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &badOut,
			Stderr:        &badErr,
			Getenv:        envMap(nil),
			RemoteDesktop: rdOpts,
		})
		if err == nil || cli.ExitCodeFor(err) != contract.ExitRefused {
			t.Fatalf("expected refusal exit 2 for invalid --config profile, got err=%v code=%d", err, cli.ExitCodeFor(err))
		}
	})

	t.Run("fresh CLI verify observes handover activation before and after manual nxserver restart", func(t *testing.T) {
		t.Parallel()
		root, rdOpts, _ := newCLIRemoteDesktopFixture(t)
		procRoot := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		env := envMap(map[string]string{
			"WSKIT_PROFILE":                 "work",
			"WSKIT_REMOTE_DESKTOP_ACTIVATE": "handover",
		})

		// Use the default FSInspector wired via Root + ProcRoot (no custom Inspector fake).
		rdOpts.UnitOptions = remotedesktop.Options{
			Platform: remotedesktop.PlatformLinux,
			Root:     root,
			ProcRoot: procRoot,
		}

		// 1. Apply in handover mode.
		var applyOut, applyErr bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--json", "--apply", "remote-desktop", "apply"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &applyOut,
			Stderr:        &applyErr,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("handover apply failed: %v (stderr=%q)", err, applyErr.String())
		}

		// Pin config mtimes and seed procfs with an older nxserver.bin process.
		configTime := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
		for _, rel := range []string{paths.ServerCfg, paths.NodeCfg} {
			full := filepath.Join(root, filepath.Clean(rel))
			if err := os.Chtimes(full, configTime, configTime); err != nil {
				t.Fatalf("chtimes %s: %v", rel, err)
			}
		}
		bootSec := configTime.Add(-2 * time.Hour).Unix()
		if err := os.WriteFile(filepath.Join(procRoot, "stat"), []byte("btime "+strconv.FormatInt(bootSec, 10)+"\n"), 0o600); err != nil {
			t.Fatalf("write proc/stat: %v", err)
		}
		seedNXProc := func(pid string, offset time.Duration) {
			t.Helper()
			dir := filepath.Join(procRoot, pid)
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatalf("mkdir %s: %v", dir, err)
			}
			if err := os.WriteFile(filepath.Join(dir, "comm"), []byte("nxserver.bin\n"), 0o600); err != nil {
				t.Fatalf("write comm: %v", err)
			}
			if err := os.Symlink("/usr/NX/bin/nxserver.bin", filepath.Join(dir, "exe")); err != nil {
				t.Fatalf("symlink exe: %v", err)
			}
			ticks := int64(offset / (time.Second / 100))
			line := pid + " (nxserver.bin) S 1 1 1 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 " + strconv.FormatInt(ticks, 10) + " 0\n"
			if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(line), 0o600); err != nil {
				t.Fatalf("write stat: %v", err)
			}
		}
		seedNXProc("1200", time.Hour) // started 1 hour before configTime

		// 2. Fresh CLI `verify` invocation BEFORE restart reports handover pending.
		var verBeforeOut, verBeforeErr bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--json", "remote-desktop", "verify"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &verBeforeOut,
			Stderr:        &verBeforeErr,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("fresh verify before restart failed: %v (stderr=%q)", err, verBeforeErr.String())
		}
		var repBefore struct {
			FilesOK           bool `json:"files_ok"`
			Activated         bool `json:"activated"`
			ActivationPending bool `json:"activation_pending"`
		}
		if err := json.Unmarshal(verBeforeOut.Bytes(), &repBefore); err != nil {
			t.Fatalf("unmarshal verify before restart: %v", err)
		}
		if !repBefore.FilesOK || repBefore.Activated || !repBefore.ActivationPending {
			t.Fatalf("before restart expected FilesOK=true Activated=false ActivationPending=true, got %+v", repBefore)
		}

		// 3. Simulate operator running `sudo /etc/NX/nxserver --restart`.
		if err := os.RemoveAll(filepath.Join(procRoot, "1200")); err != nil {
			t.Fatalf("remove old nxserver proc: %v", err)
		}
		seedNXProc("1201", 2*time.Hour+2*time.Minute) // started 2 min after configTime

		// 4. Fresh CLI `verify` invocation AFTER restart reports activation complete!
		var verAfterOut, verAfterErr bytes.Buffer
		if err := cli.Execute(context.Background(), []string{"--json", "remote-desktop", "verify"}, cli.Options{
			Stdin:         strings.NewReader(""),
			Stdout:        &verAfterOut,
			Stderr:        &verAfterErr,
			Getenv:        env,
			RemoteDesktop: rdOpts,
		}); err != nil {
			t.Fatalf("fresh verify after restart failed: %v (stderr=%q)", err, verAfterErr.String())
		}
		var repAfter struct {
			FilesOK           bool `json:"files_ok"`
			Activated         bool `json:"activated"`
			ActivationPending bool `json:"activation_pending"`
		}
		if err := json.Unmarshal(verAfterOut.Bytes(), &repAfter); err != nil {
			t.Fatalf("unmarshal verify after restart: %v", err)
		}
		if !repAfter.FilesOK || !repAfter.Activated || repAfter.ActivationPending {
			t.Fatalf("after restart expected FilesOK=true Activated=true ActivationPending=false, got %+v", repAfter)
		}
	})
}
