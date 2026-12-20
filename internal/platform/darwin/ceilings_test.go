package darwin_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestQoSJobRunnerBuildArgv(t *testing.T) {
	t.Parallel()

	t.Run("default utility QoS wraps command with taskpolicy", func(t *testing.T) {
		t.Parallel()
		r := &darwin.QoSJobRunner{QoS: darwin.QoSUtility}
		argv, err := r.BuildArgv([]string{"/usr/bin/make", "test"})
		if err != nil {
			t.Fatalf("BuildArgv: %v", err)
		}
		want := []string{darwin.TaskpolicyBin, "-c", "utility", "--", "/usr/bin/make", "test"}
		if !slices.Equal(argv, want) {
			t.Fatalf("argv = %v, want %v", argv, want)
		}
	})

	t.Run("background QoS supported", func(t *testing.T) {
		t.Parallel()
		r := &darwin.QoSJobRunner{QoS: darwin.QoSBackground}
		argv, err := r.BuildArgv([]string{"/usr/bin/make", "test"})
		if err != nil {
			t.Fatalf("BuildArgv: %v", err)
		}
		want := []string{darwin.TaskpolicyBin, "-c", "background", "--", "/usr/bin/make", "test"}
		if !slices.Equal(argv, want) {
			t.Fatalf("argv = %v, want %v", argv, want)
		}
	})

	t.Run("opted out runs command directly", func(t *testing.T) {
		t.Parallel()
		r := &darwin.QoSJobRunner{QoS: darwin.QoSUtility, Disabled: true}
		argv, err := r.BuildArgv([]string{"/usr/bin/make", "test"})
		if err != nil {
			t.Fatalf("BuildArgv: %v", err)
		}
		want := []string{"/usr/bin/make", "test"}
		if !slices.Equal(argv, want) {
			t.Fatalf("argv = %v, want %v", argv, want)
		}
	})

	t.Run("invalid QoS is refused", func(t *testing.T) {
		t.Parallel()
		r := &darwin.QoSJobRunner{QoS: darwin.QoSClass("realtime")}
		_, err := r.BuildArgv([]string{"/usr/bin/true"})
		if !errors.Is(err, darwin.ErrInvalidQoS) {
			t.Fatalf("error = %v, want ErrInvalidQoS", err)
		}
	})
}

func TestM2AndH1QoSJobRunnerRunAllModes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		qos      darwin.QoSClass
		disabled bool
		wantArgv []string
		wantErr  error
	}{
		{
			name:     "default empty QoS uses utility clamp",
			qos:      "",
			wantArgv: []string{darwin.TaskpolicyBin, "-c", "utility", "--", "/usr/bin/make", "test"},
		},
		{
			name:     "utility clamp",
			qos:      darwin.QoSUtility,
			wantArgv: []string{darwin.TaskpolicyBin, "-c", "utility", "--", "/usr/bin/make", "test"},
		},
		{
			name:     "background clamp",
			qos:      darwin.QoSBackground,
			wantArgv: []string{darwin.TaskpolicyBin, "-c", "background", "--", "/usr/bin/make", "test"},
		},
		{
			name:     "default scheduling runs without taskpolicy -c default",
			qos:      darwin.QoSDefault,
			wantArgv: []string{"/usr/bin/make", "test"},
		},
		{
			name:     "opt-out runs command directly",
			qos:      darwin.QoSUtility,
			disabled: true,
			wantArgv: []string{"/usr/bin/make", "test"},
		},
		{
			name:    "invalid QoS refused without running",
			qos:     darwin.QoSClass("realtime"),
			wantErr: darwin.ErrInvalidQoS,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
				return platform.ExecResult{Stdout: "ok"}, nil
			})
			jr := &darwin.QoSJobRunner{
				Runner:   runner,
				QoS:      tc.qos,
				Disabled: tc.disabled,
			}
			_, err := jr.Run(context.Background(), []string{"/usr/bin/make", "test"}, []string{"PATH=/usr/bin"}, "")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Run err = %v, want %v", err, tc.wantErr)
				}
				if len(runner.Calls()) != 0 {
					t.Fatalf("expected 0 runner calls on error, got %v", runner.Calls())
				}
				return
			}
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			calls := runner.Calls()
			if len(calls) != 1 || !slices.Equal(calls[0], tc.wantArgv) {
				t.Fatalf("calls = %v, want [%v]", calls, tc.wantArgv)
			}
		})
	}
}

func TestUserLaunchdRestartAllowlistedOnlyWhenTriggered(t *testing.T) {
	t.Parallel()

	allowlist := []string{
		"com.apple.Dock.agent",
		"com.apple.notificationcenterui.agent",
		"com.apple.TextInputMenuAgent",
	}

	t.Run("triggered and allowlisted runs launchctl kickstart -k gui/<uid>/<label>", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		ld := &darwin.UserLaunchd{Runner: runner, UID: 501}
		if err := ld.RestartAllowlistedAgent(context.Background(), "com.apple.Dock.agent", allowlist, true); err != nil {
			t.Fatalf("RestartAllowlistedAgent: %v", err)
		}
		calls := runner.Calls()
		if len(calls) != 1 {
			t.Fatalf("calls = %v, want 1", calls)
		}
		want := []string{"/bin/launchctl", "kickstart", "-k", "gui/501/com.apple.Dock.agent"}
		if !slices.Equal(calls[0], want) {
			t.Fatalf("argv = %v, want %v", calls[0], want)
		}
	})

	t.Run("untriggered is refused without calling launchctl", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		ld := &darwin.UserLaunchd{Runner: runner, UID: 501}
		err := ld.RestartAllowlistedAgent(context.Background(), "com.apple.Dock.agent", allowlist, false)
		if !errors.Is(err, darwin.ErrRestartNotTriggered) {
			t.Fatalf("error = %v, want ErrRestartNotTriggered", err)
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("expected 0 calls, got %v", runner.Calls())
		}
	})

	t.Run("unlisted user agent is refused", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		ld := &darwin.UserLaunchd{Runner: runner, UID: 501}
		err := ld.RestartAllowlistedAgent(context.Background(), "com.example.unknown.agent", allowlist, true)
		if !errors.Is(err, darwin.ErrAgentNotAllowlisted) {
			t.Fatalf("error = %v, want ErrAgentNotAllowlisted", err)
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("expected 0 calls, got %v", runner.Calls())
		}
	})

	t.Run("system launchd daemon is refused", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		ld := &darwin.UserLaunchd{Runner: runner, UID: 501}
		for _, target := range []string{"system/com.apple.mDNSResponder", "com.apple.mDNSResponder", "com.openssh.sshd"} {
			err := ld.RestartAllowlistedAgent(context.Background(), target, []string{target}, true)
			if !errors.Is(err, darwin.ErrSystemDaemonRefused) {
				t.Fatalf("target %q: error = %v, want ErrSystemDaemonRefused", target, err)
			}
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("expected 0 calls, got %v", runner.Calls())
		}
	})
}
