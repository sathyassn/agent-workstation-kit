package resourcelimits_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

func checkGoldenText(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	want, err := os.ReadFile(path) //nolint:gosec // fixed testdata fixture path
	if err != nil {
		t.Fatalf("read golden %s: %v", path, err)
	}
	if got != string(want) {
		t.Fatalf("golden %s mismatch:\n--- got ---\n%s--- want ---\n%s", path, got, string(want))
	}
}

func compileHandoverSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	raw, err := wskit.SchemaFS().Open("schema/json/handover.schema.json")
	if err != nil {
		t.Fatalf("open handover schema: %v", err)
	}
	defer func() { _ = raw.Close() }()
	doc, err := jsonschema.UnmarshalJSON(raw)
	if err != nil {
		t.Fatalf("parse handover schema: %v", err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	const schemaURL = "https://example.invalid/handover.schema.json"
	if err := c.AddResource(schemaURL, doc); err != nil {
		t.Fatalf("add schema: %v", err)
	}
	s, err := c.Compile(schemaURL)
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	return s
}

func TestHandoverGoldenAndSchemaBothOSes(t *testing.T) {
	t.Parallel()

	schema := compileHandoverSchema(t)

	for _, tc := range []struct {
		name   string
		opts   resourcelimits.HandoverOptions
		golden string
	}{
		{
			name: "linux",
			opts: resourcelimits.HandoverOptions{
				OS:      "linux",
				Machine: "acme-ws-001",
				Account: "agent-01",
			},
			golden: "handover-linux",
		},
		{
			name: "macos",
			opts: resourcelimits.HandoverOptions{
				OS:      "darwin",
				Machine: "acme-mac-001",
				Account: "agent-01",
			},
			golden: "handover-macos",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ho, err := resourcelimits.AgentManagerShellHandover(tc.opts)
			if err != nil {
				t.Fatalf("AgentManagerShellHandover(%s): %v", tc.name, err)
			}
			rawJSON, err := json.Marshal(ho)
			if err != nil {
				t.Fatalf("marshal handover: %v", err)
			}
			inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(rawJSON))
			if err != nil {
				t.Fatalf("unmarshal handover json: %v", err)
			}
			if err := schema.Validate(inst); err != nil {
				t.Fatalf("handover JSON fails handover.schema.json: %v\n%s", err, rawJSON)
			}
			checkGoldenText(t, tc.golden, resourcelimits.FormatHandoverPlain(ho))
		})
	}
}

func TestHandoverMacOSCustomOverridesIncludeFlags(t *testing.T) {
	t.Parallel()

	ho, err := resourcelimits.AgentManagerShellHandover(resourcelimits.HandoverOptions{
		OS:      "macos",
		Machine: "acme-mac-002",
		Account: "agent-02",
		QoS:     darwin.QoSBackground,
		Nice:    resourcelimits.IntPtr(0),
	})
	if err != nil {
		t.Fatalf("AgentManagerShellHandover: %v", err)
	}
	verifyCmd := strings.Join(ho.Verify.Argv, " ")
	for _, want := range []string{"--os darwin", "--qos background", "--min-nice 0"} {
		if !strings.Contains(verifyCmd, want) {
			t.Errorf("verify command %q missing %q", verifyCmd, want)
		}
	}
}

func TestVerifyTerminalFakeProcessDataBothOSes(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	tmp := t.TempDir()
	goodCgroup := filepath.Join(tmp, "cgroup-good")
	badCgroup := filepath.Join(tmp, "cgroup-bad")
	if err := os.WriteFile(goodCgroup, []byte("0::/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/run-1.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badCgroup, []byte("0::/user.slice/user-1001.slice/user@1001.service/orca_ptys_daemon.slice/pty-1.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	okRes, err := resourcelimits.VerifyTerminal(ctx, resourcelimits.VerifyTerminalOptions{OS: "linux", CgroupPath: goodCgroup})
	if err != nil || !okRes.OK {
		t.Fatalf("Linux verify-terminal on agent-work.slice = (%+v, %v), want OK", okRes, err)
	}
	badRes, err := resourcelimits.VerifyTerminal(ctx, resourcelimits.VerifyTerminalOptions{OS: "linux", CgroupPath: badCgroup})
	if err != nil || badRes.OK {
		t.Fatalf("Linux verify-terminal on orca_ptys slice = (%+v, %v), want fail", badRes, err)
	}

	macRunner := funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		pid := spec.Argv[len(spec.Argv)-1]
		if spec.Argv[0] == "/usr/bin/taskinfo" {
			switch pid {
			case "5001":
				return platform.ExecResult{Stdout: "effective policy:\n\tqos clamp: utility\n"}, nil
			case "5002":
				return platform.ExecResult{Stdout: "effective policy:\n\tqos clamp: none\n"}, nil
			case "5003":
				return platform.ExecResult{Stdout: "effective policy:\n\tqos clamp: background\n"}, nil
			case "5004":
				return platform.ExecResult{Stdout: "effective policy:\n\tqos clamp: utility\n"}, nil
			}
		}
		if spec.Argv[0] == "/bin/ps" {
			switch pid {
			case "5001":
				return platform.ExecResult{Stdout: " 5\n"}, nil
			case "5002":
				return platform.ExecResult{Stdout: " 0\n"}, nil
			case "5003":
				return platform.ExecResult{Stdout: " 10\n"}, nil
			case "5004":
				return platform.ExecResult{Stdout: " 0\n"}, nil
			}
		}
		return platform.ExecResult{ExitCode: 1}, nil
	})

	for _, tc := range []struct {
		name    string
		pid     int
		wantQoS darwin.QoSClass
		minNice *int
		wantOK  bool
	}{
		{name: "utility nice 5 passes default", pid: 5001, wantOK: true},
		{name: "unset qos and nice 0 fails", pid: 5002, wantOK: false},
		{name: "stricter background nice 10 passes utility default", pid: 5003, wantOK: true},
		{name: "utility nice 0 fails default min-nice 5", pid: 5004, wantOK: false},
		{name: "utility nice 0 passes explicit min-nice 0", pid: 5004, minNice: resourcelimits.IntPtr(0), wantOK: true},
		{name: "default qos opt-out passes when nice >= 5 without qos clamp", pid: 5002, wantQoS: darwin.QoSDefault, minNice: resourcelimits.IntPtr(0), wantOK: true},
		{name: "default qos opt-out fails when nice < 5", pid: 5002, wantQoS: darwin.QoSDefault, minNice: resourcelimits.IntPtr(5), wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := resourcelimits.VerifyTerminal(ctx, resourcelimits.VerifyTerminalOptions{
				OS:       "darwin",
				PID:      tc.pid,
				WantQoS:  tc.wantQoS,
				MinNice:  tc.minNice,
				Runner:   macRunner,
				Taskinfo: "/usr/bin/taskinfo",
				PS:       "/bin/ps",
			})
			if err != nil {
				t.Fatalf("VerifyTerminal(%s): %v", tc.name, err)
			}
			if res.OK != tc.wantOK {
				t.Fatalf("VerifyTerminal(%s) OK=%v detail=%q, want %v", tc.name, res.OK, res.Detail, tc.wantOK)
			}
		})
	}

	// M1: VerifyTerminal must never pass on requested-only or requested+live-none
	// or indented effective-none outputs even when nice >= 5.
	for _, tc := range []struct {
		name    string
		stdout  string
		wantErr bool
	}{
		{
			name:    "requested utility with live none fails closed",
			stdout:  "Requested policy:\n  qos clamp: utility\nLive policy:\n  qos clamp: none\n",
			wantErr: true,
		},
		{
			name:    "requested-only utility fails closed",
			stdout:  "Requested policy:\n  qos clamp: utility\n",
			wantErr: true,
		},
		{
			name:    "indented requested utility with indented effective none fails ceiling",
			stdout:  "  Requested policy:\n    qos clamp: utility\n  Effective policy:\n    qos clamp: none\n",
			wantErr: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if spec.Argv[0] == "/usr/bin/taskinfo" {
					return platform.ExecResult{Stdout: tc.stdout}, nil
				}
				return platform.ExecResult{Stdout: " 5\n"}, nil
			})
			res, err := resourcelimits.VerifyTerminal(ctx, resourcelimits.VerifyTerminalOptions{
				OS:       "darwin",
				PID:      5099,
				WantQoS:  darwin.QoSUtility,
				MinNice:  resourcelimits.IntPtr(5),
				Runner:   runner,
				Taskinfo: "/usr/bin/taskinfo",
				PS:       "/bin/ps",
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("VerifyTerminal(%s) = (%+v, nil), want error", tc.name, res)
				}
				if res.OK {
					t.Fatalf("VerifyTerminal(%s) must not report OK on error", tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("VerifyTerminal(%s): unexpected err %v", tc.name, err)
			}
			if res.OK {
				t.Fatalf("VerifyTerminal(%s) unexpectedly passed: %+v", tc.name, res)
			}
		})
	}
}
