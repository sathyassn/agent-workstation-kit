package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	lastPlanFile = "last-plan.json"
	// kitFolderName is the folder of the kit below the state folder of an account.
	kitFolderName = "agent-workstation-kit"
)

// planStateDir is the kit's state folder of the account, by the one rule of
// accountStateDir: XDG_STATE_HOME counts only while HOME is the account's home.
// It is empty when no folder can be named.
func planStateDir(opts Options) string {
	home, err := systemAccountHome(opts)
	if err != nil {
		home = ""
	}
	return planStateDirOf(opts, home)
}

// planStateDirOf is planStateDir for an account home that the caller looked up
// already ("" when the system gave none).
func planStateDirOf(opts Options, home string) string {
	dir, err := accountStateDir(opts, "", home, false)
	if err != nil {
		return ""
	}
	return dir
}

// envStateDir names the state folder from HOME and XDG_STATE_HOME alone. Only
// accountStateDir uses it, when the account's home is not known.
func envStateDir(opts Options) string {
	base := opts.Getenv(xdgStateHomeEnv)
	if base == "" {
		home := opts.Getenv(homeEnv)
		if !filepath.IsAbs(home) {
			return ""
		}
		base = filepath.Join(home, ".local", "state")
	}
	if !filepath.IsAbs(base) {
		return ""
	}
	return filepath.Join(base, kitFolderName)
}

func lastExport(opts Options) (string, error) {
	dir := planStateDir(opts)
	if dir == "" {
		return "", nil
	}
	dir, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve saved plan folder: %w", err)
	}
	if err := checkOutsideKit(dir); err != nil {
		return "", err
	}
	if err := platform.CheckTrustedAncestors(dir); err != nil {
		return "", fmt.Errorf("check saved plan ancestors: %w", err)
	}
	if err := platform.CheckPrivateDir(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("check saved plan folder: %w", err)
	}
	path := filepath.Join(dir, lastPlanFile)
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("inspect saved plan path: %w", err)
	case !info.Mode().IsRegular() || info.Mode().Perm() != 0o600:
		return "", errors.New("the saved plan path must be a private regular file")
	}
	data, err := os.ReadFile(path) //nolint:gosec // a private regular file in account state
	if err != nil {
		return "", fmt.Errorf("read saved plan path: %w", err)
	}
	var plan string
	if err := json.Unmarshal(data, &plan); err != nil {
		return "", fmt.Errorf("decode saved plan path: %w", err)
	}
	if !filepath.IsAbs(plan) {
		return "", errors.New("invalid saved plan path")
	}
	return plan, nil
}

// exportPointerStateDir returns the account's state folder for last-plan.json
// only when the system names the account's home. When the system cannot name
// it, no pointer is written and a one-sentence note explains why.
func exportPointerStateDir(opts Options) (dir, note string) {
	home, err := systemAccountHome(opts)
	if err != nil {
		return "", "Note: the system could not name the home of this account, so wskit exported the plan without writing last-plan.json."
	}
	return planStateDirOf(opts, home), ""
}

func exportPlan(opts Options, path string, p planner.Plan) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve export path: %w", err)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("resolve export folder: %w", err)
	}
	path = filepath.Join(dir, filepath.Base(path))
	if err := checkOutsideKit(dir); err != nil {
		return "", err
	}
	if err := platform.CheckTrustedAncestors(dir); err != nil {
		return "", fmt.Errorf("check plan export folder: %w", err)
	}
	state, note := exportPointerStateDir(opts)
	if state != "" {
		if state, err = resolveStateDir(state); err != nil {
			return "", err
		}
		if err := createStateDir(state); err != nil {
			return "", err
		}
	}
	if err := writePlanFile(path, p, false); err != nil {
		return "", fmt.Errorf("export plan: %w", err)
	}
	if state != "" {
		if err := writePlanFile(filepath.Join(state, lastPlanFile), path, true); err != nil {
			return "", fmt.Errorf("plan was exported, but recording its path failed: %w", err)
		}
	}
	return note, nil
}

// resolveStateDir returns the real path of a state folder that may not exist
// yet, and checks that nobody else can replace what is below it. It creates
// nothing.
func resolveStateDir(dir string) (string, error) {
	dir, ancestor, err := resolveNewDir(dir)
	if err != nil {
		return "", err
	}
	if err := checkOutsideKit(dir); err != nil {
		return "", err
	}
	if err := platform.CheckTrustedAncestors(ancestor); err != nil {
		return "", fmt.Errorf("check state folder ancestors: %w", err)
	}
	return dir, nil
}

// createStateDir creates the resolved state folder if it is missing.
func createStateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state folder: %w", err)
	}
	if err := platform.CheckPrivateDir(dir); err != nil {
		return fmt.Errorf("check state folder: %w", err)
	}
	return nil
}

// Resolve the existing prefix before creating folders, so a symlink cannot
// redirect creation into the kit checkout.
func resolveNewDir(dir string) (path, ancestor string, err error) {
	for current := dir; ; current = filepath.Dir(current) {
		ancestor, err := filepath.EvalSymlinks(current)
		if err == nil {
			rel, err := filepath.Rel(current, dir)
			if err != nil {
				return "", "", fmt.Errorf("resolve state folder suffix: %w", err)
			}
			return filepath.Join(ancestor, rel), ancestor, nil
		}
		if !errors.Is(err, fs.ErrNotExist) || current == filepath.Dir(current) {
			return "", "", fmt.Errorf("resolve state folder: %w", err)
		}
	}
}

func checkOutsideKit(dir string) error {
	for ; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "registry", "units.toml")); err == nil {
			if _, mainErr := os.Stat(filepath.Join(dir, "cmd", "wskit", "main.go")); mainErr == nil {
				return NewRefusal("private-plan-location", errors.New("plans and results must be outside the kit checkout"))
			}
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

// Publish only after writing a complete private file. A plan export never
// replaces an existing file; only the last-export pointer is replaced.
func writePlanFile(path string, data any, replace bool) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".wskit-plan-*")
	if err != nil {
		return fmt.Errorf("create temporary plan file: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	writeErr := writePlanJSON(file, data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("write private plan file: %w", err)
	}
	if replace {
		err = os.Rename(file.Name(), path)
	} else {
		err = os.Link(file.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("publish plan file: %w", err)
	}
	return nil
}

func writePlanJSON(file *os.File, value any) error {
	enc := json.NewEncoder(file)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fmt.Errorf("write json: %w", err)
	}
	return nil
}
