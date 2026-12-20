package platformtest

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	absGSettingsBin      = "/usr/bin/gsettings"
	gsCmdGet             = "get"
	gsCmdSet             = "set"
	gsCmdWritable        = "writable"
	gsCmdListSchemas     = "list-schemas"
	gsCmdListRelocatable = "list-relocatable-schemas"
	gsSchemaBase         = "org.gnome.desktop.notifications"
	gsSchemaApp          = "org.gnome.desktop.notifications.application"
	gsSchemaAppSpec      = "org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/"
	gsKeyLockScreen      = "show-in-lock-screen"
	gsKeyEnable          = "enable"
	errNoSuchSchema      = "No such schema\n"
	errNoSuchSchemaOrKey = "No such schema or key\n"
	errKeyNotWritable    = "The key is not writable\n"
	gsBoolTrueLine       = "true\n"
	gsBoolFalseLine      = "false\n"
)

// GSettingsState holds the fake GNOME desktop notification state emulated by
// GSettingsRunner.
type GSettingsState struct {
	ShowInLockScreen         string
	SettingsDaemonEnable     string
	HasBaseSchema            bool
	HasAppSchema             bool
	LockShowInLockScreen     bool
	LockSettingsDaemonEnable bool
	FailSetSettingsDaemon    bool
}

// GSettingsRunner is an in-memory fake platform.CommandRunner emulating
// /usr/bin/gsettings for GNOME notification unit and contract tests.
type GSettingsRunner struct {
	mu    sync.Mutex
	state GSettingsState
	calls [][]string
}

var _ platform.CommandRunner = (*GSettingsRunner)(nil)

// NewGSettingsRunner creates a fake GSettingsRunner seeded with initial.
func NewGSettingsRunner(initial GSettingsState) *GSettingsRunner {
	return &GSettingsRunner{state: initial}
}

// State returns a copy of the runner's current GSettingsState.
func (r *GSettingsRunner) State() GSettingsState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// Calls returns a copy of every argv slice passed to Run.
func (r *GSettingsRunner) Calls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.calls))
	for i, c := range r.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func checkGSettingsEnv(env []string) error {
	if err := platform.CheckToolEnv(env); err != nil {
		return fmt.Errorf("%w: %w", ErrUnexpectedInvocation, err)
	}
	var hasPath, hasLang bool
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("%w: malformed env entry %q", ErrUnexpectedInvocation, kv)
		}
		switch k {
		case envKeyPath:
			hasPath = true
		case envKeyLang:
			hasLang = true
		case "HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS":
		default:
			return fmt.Errorf("%w: unexpected gsettings env key %q", ErrUnexpectedInvocation, k)
		}
	}
	if !hasPath || !hasLang {
		return fmt.Errorf("%w: gsettings env %v must set PATH and LANG", ErrUnexpectedInvocation, env)
	}
	return nil
}

// Run emulates /usr/bin/gsettings list-schemas, list-relocatable-schemas, get
// and set invocations.
func (r *GSettingsRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, fmt.Errorf("fake gsettings runner: %w", err)
	}
	if len(spec.Argv) < 2 {
		return platform.ExecResult{ExitCode: 2, Stderr: errTooFewArgs}, nil
	}
	if spec.Argv[0] != absGSettingsBin {
		return platform.ExecResult{}, fmt.Errorf("%w: binary %q must be %q",
			ErrUnexpectedInvocation, spec.Argv[0], absGSettingsBin)
	}
	if err := checkGSettingsEnv(spec.Env); err != nil {
		return platform.ExecResult{}, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), spec.Argv...))

	args := spec.Argv[1:]
	switch args[0] {
	case gsCmdListSchemas:
		if r.state.HasBaseSchema {
			return platform.ExecResult{Stdout: gsSchemaBase + "\n"}, nil
		}
		return platform.ExecResult{Stdout: ""}, nil
	case gsCmdListRelocatable:
		if r.state.HasAppSchema {
			return platform.ExecResult{Stdout: gsSchemaApp + "\n"}, nil
		}
		return platform.ExecResult{Stdout: ""}, nil
	case gsCmdGet:
		if len(args) != 3 {
			return platform.ExecResult{ExitCode: 1, Stderr: "usage: gsettings get SCHEMA KEY\n"}, nil
		}
		return r.getLocked(args[1], args[2]), nil
	case gsCmdWritable:
		if len(args) != 3 {
			return platform.ExecResult{ExitCode: 1, Stderr: "usage: gsettings writable SCHEMA KEY\n"}, nil
		}
		return r.writableLocked(args[1], args[2]), nil
	case gsCmdSet:
		if len(args) != 4 {
			return platform.ExecResult{ExitCode: 1, Stderr: "usage: gsettings set SCHEMA KEY VALUE\n"}, nil
		}
		return r.setLocked(args[1], args[2], args[3]), nil
	default:
		return platform.ExecResult{ExitCode: 1, Stderr: "unsupported gsettings subcommand\n"}, nil
	}
}

func (r *GSettingsRunner) getLocked(schema, key string) platform.ExecResult {
	switch {
	case schema == gsSchemaBase && key == gsKeyLockScreen:
		if !r.state.HasBaseSchema {
			return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchema}
		}
		return platform.ExecResult{Stdout: r.state.ShowInLockScreen + "\n"}
	case schema == gsSchemaAppSpec && key == gsKeyEnable:
		if !r.state.HasAppSchema {
			return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchema}
		}
		return platform.ExecResult{Stdout: r.state.SettingsDaemonEnable + "\n"}
	default:
		return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchemaOrKey}
	}
}

func (r *GSettingsRunner) writableLocked(schema, key string) platform.ExecResult {
	switch {
	case schema == gsSchemaBase && key == gsKeyLockScreen:
		if !r.state.HasBaseSchema {
			return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchema}
		}
		if r.state.LockShowInLockScreen {
			return platform.ExecResult{Stdout: gsBoolFalseLine}
		}
		return platform.ExecResult{Stdout: gsBoolTrueLine}
	case schema == gsSchemaAppSpec && key == gsKeyEnable:
		if !r.state.HasAppSchema {
			return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchema}
		}
		if r.state.LockSettingsDaemonEnable {
			return platform.ExecResult{Stdout: gsBoolFalseLine}
		}
		return platform.ExecResult{Stdout: gsBoolTrueLine}
	default:
		return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchemaOrKey}
	}
}

func (r *GSettingsRunner) setLocked(schema, key, value string) platform.ExecResult {
	if err := platform.ValidateGSettingsBool(value); err != nil {
		return platform.ExecResult{ExitCode: 1, Stderr: "invalid boolean value\n"}
	}
	switch {
	case schema == gsSchemaBase && key == gsKeyLockScreen:
		if !r.state.HasBaseSchema {
			return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchema}
		}
		if r.state.LockShowInLockScreen {
			return platform.ExecResult{ExitCode: 1, Stderr: errKeyNotWritable}
		}
		r.state.ShowInLockScreen = value
		return platform.ExecResult{}
	case schema == gsSchemaAppSpec && key == gsKeyEnable:
		if !r.state.HasAppSchema {
			return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchema}
		}
		if r.state.LockSettingsDaemonEnable || r.state.FailSetSettingsDaemon {
			return platform.ExecResult{ExitCode: 1, Stderr: errKeyNotWritable}
		}
		r.state.SettingsDaemonEnable = value
		return platform.ExecResult{}
	default:
		return platform.ExecResult{ExitCode: 1, Stderr: errNoSuchSchemaOrKey}
	}
}
