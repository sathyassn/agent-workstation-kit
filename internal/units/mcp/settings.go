package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/workspace"
)

// ProviderName names the provider of the settings that the part changes.
const ProviderName contract.StateProviderName = "agent-config"

const filePerm fs.FileMode = 0o600

const snapshotVersion = 1

// Replace writes a whole file in one step and keeps its owner, rights and
// attributes. A new file gets perm.
type Replace func(path string, data []byte, perm fs.FileMode) error

// Settings are the single settings of the part in the files of the agent programs.
// The programs write these files themselves while they run. So the journal records
// each server and each switch on its own, and an undo takes only that out of the
// file as it is then.
type Settings struct {
	cat     *Catalog
	replace Replace
	folders *workspace.Folders

	mu sync.Mutex
	// seen are the settings that somebody read. Snapshot saves exactly those.
	seen map[contract.StateKey]bool
	// around is what a test does before and after a write, for example to cut a run
	// there. It is nil in the program.
	around func(write func() error) error
}

// Around lets a test do something before and after each write.
func (s *Settings) Around(do func(write func() error) error) { s.around = do }

var _ contract.StateProvider = (*Settings)(nil)

// NewSettings returns a provider that has not read anything yet.
func NewSettings(cat *Catalog, replace Replace) *Settings {
	return &Settings{cat: cat, replace: replace, folders: workspace.NewFolders(), seen: map[contract.StateKey]bool{}}
}

// Name returns ProviderName.
func (*Settings) Name() contract.StateProviderName { return ProviderName }

// label is the name of a setting in plans, receipts and messages.
func label(key contract.StateKey) string { return string(ProviderName) + ":" + string(key) }

// readFile returns the content of a settings file and the value of the file itself.
// A link, or a file of another account, is other than the kit can use.
func readFile(path string) (data []byte, value string, err error) {
	data, _, err = platform.ReadPlainFile(path)
	switch {
	case errors.Is(err, platform.ErrNotPlainFile) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR):
		return nil, valueOther, nil
	case err != nil:
		return nil, "", fmt.Errorf("read the settings file: %w", err)
	case data == nil:
		return nil, valueNone, nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, "", fmt.Errorf("look at the settings file: %w", err)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return nil, valueOther, nil
	}
	return data, valueThere, nil
}

// look returns the value of a setting, without noting it for Snapshot.
func (s *Settings) look(ctx context.Context, key contract.StateKey) (string, error) {
	p, err := parsePlace(key)
	if err != nil {
		return "", err
	}
	if p.kind == placeFolder {
		state, err := s.folders.Read(ctx, contract.StateKey(p.path))
		if err != nil {
			return "", fmt.Errorf("look at the settings folder: %w", err)
		}
		return state.Value, nil
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("read %s: %w", p.path, err)
	}
	data, value, err := readFile(p.path)
	if err != nil || p.kind == placeFile || value != valueThere {
		return value, err
	}
	c, err := parseConfig(p.path, data)
	if err != nil {
		return "", fmt.Errorf("%s: %w", p.path, err)
	}
	return c.value(p, s.cat), nil
}

// turnedOff says that a person turned a server off in its program. A file that cannot
// be read has no such answer; look reports it.
func (*Settings) turnedOff(p place) bool {
	data, value, err := readFile(p.path)
	if err != nil || value != valueThere {
		return false
	}
	c, err := parseConfig(p.path, data)
	return err == nil && c.turnedOff(p.id)
}

// Read returns the value of a setting, and Snapshot saves it from then on.
func (s *Settings) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	value, err := s.look(ctx, key)
	if err != nil {
		return contract.State{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[key] = true
	return contract.State{Value: value}, nil
}

// Write gives a setting another value.
func (s *Settings) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	return s.change(ctx, key, nil, want.Value)
}

// WriteFrom is Write for a setting that still has the value was. It compares the
// same bytes that it changes, so that nothing comes in between unseen.
func (s *Settings) WriteFrom(ctx context.Context, key contract.StateKey, was, next contract.State) error {
	return s.change(ctx, key, &was.Value, next.Value)
}

func (s *Settings) change(ctx context.Context, key contract.StateKey, was *string, want string) error {
	if s.around != nil {
		return s.around(func() error { return s.changeNow(ctx, key, was, want) })
	}
	return s.changeNow(ctx, key, was, want)
}

func (s *Settings) changeNow(ctx context.Context, key contract.StateKey, was *string, want string) error {
	p, err := parsePlace(key)
	if err != nil {
		return err
	}
	if p.kind == placeFolder {
		if err := s.folders.Write(ctx, contract.StateKey(p.path), contract.State{Value: want}); err != nil {
			return fmt.Errorf("change the settings folder: %w", err)
		}
		return nil
	}
	if err := removeUnfinished(p.path); err != nil {
		return err
	}
	data, now, err := readFile(p.path)
	if err != nil {
		return err
	}
	var c config
	if p.kind != placeFile && now == valueThere {
		if c, err = parseConfig(p.path, data); err != nil {
			return fmt.Errorf("%s: %w", p.path, err)
		}
		now = c.value(p, s.cat)
	}
	switch {
	case was != nil && now != *was, isOther(now) && now != want:
		return fmt.Errorf("%w: %s", ErrPlanDrifted, key)
	case now == want:
		return nil
	case p.kind != placeFile && c.path == "":
		return fmt.Errorf("%w: %s is gone", ErrPlanDrifted, p.path)
	case p.kind == placeFile:
		return s.changeFile(p.path, data, want)
	}
	if data, err = c.edit(p, want, s.cat); err != nil {
		return err
	}
	if err := s.replace(p.path, data, filePerm); err != nil {
		return fmt.Errorf("write %s: %w", p.path, err)
	}
	return nil
}

// emptyFile is a settings file in which nothing is set.
func emptyFile(path string) []byte {
	if groupOf(path) == tomlGroup {
		return []byte{}
	}
	return []byte("{}\n")
}

func (s *Settings) changeFile(path string, data []byte, want string) error {
	if want == valueThere {
		if err := s.replace(path, emptyFile(path), filePerm); err != nil {
			return fmt.Errorf("make %s: %w", path, err)
		}
		return nil
	}
	if !holdsNothing(path, data) {
		return fmt.Errorf("%w: %s holds other settings", ErrPlanDrifted, path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove the empty settings file: %w", err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open the settings folder to sync it: %w", err)
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("sync the settings folder: %w", err)
	}
	return nil
}

func holdsNothing(path string, data []byte) bool {
	c, err := parseConfig(path, data)
	return err == nil && len(c.tree) == 0 && len(strings.Trim(string(data), "{}"+jsonSpace)) == 0
}

// unfinishedMark is in the name of the copy that a cut write leaves next to a file.
const unfinishedMark = ".wskit-tmp-"

// removeUnfinished removes the copies that a cut write of the kit left next to a
// file. No other command of wskit writes at the same time.
func removeUnfinished(path string) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("list the settings folder: %w", err)
	}
	for _, en := range entries {
		rest, ours := strings.CutPrefix(en.Name(), "."+filepath.Base(path)+unfinishedMark)
		if !ours || !en.Type().IsRegular() || strings.Trim(rest, "0123456789abcdef") != "" {
			continue
		}
		if err := os.Remove(filepath.Join(filepath.Dir(path), en.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove an unfinished copy: %w", err)
		}
	}
	return nil
}

// KeepReason says why an undo leaves something: a person changed it, or it holds
// more than the same undo takes out first.
func (s *Settings) KeepReason(ctx context.Context, key contract.StateKey, want contract.State, gone []contract.StateKey) (string, error) {
	p, err := parsePlace(key)
	if err != nil {
		return "", err
	}
	if p.kind == placeFolder {
		inFolder := make([]contract.StateKey, 0, len(gone))
		for _, k := range gone {
			inFolder = append(inFolder, contract.StateKey(strings.TrimSuffix(string(k), "/")))
		}
		reason, err := s.folders.KeepReason(ctx, contract.StateKey(p.path), want, inFolder)
		if err != nil {
			return "", fmt.Errorf("look into the settings folder: %w", err)
		}
		return reason, nil
	}
	now, err := s.look(ctx, key)
	if err != nil {
		return "", err
	}
	switch {
	case now == want.Value:
		return "", nil
	case isOther(now):
		return "it is not as wskit wrote it, so it stays", nil
	case want.Value != valueNone || (p.kind != placeFile && p.kind != placeGroup):
		return "", nil
	}
	// What the same undo takes out first does not count.
	data, _, err := readFile(p.path)
	if err != nil {
		return "", err
	}
	c, err := parseConfig(p.path, data)
	for _, k := range gone {
		inside, placeErr := parsePlace(k)
		if err != nil || placeErr != nil || inside.path != p.path {
			continue
		}
		var text []byte
		if text, err = c.edit(inside, valueNone, s.cat); err == nil {
			c, err = parseConfig(p.path, text)
		}
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", p.path, err)
	}
	if p.kind == placeFile && !holdsNothing(p.path, c.data) {
		return "it holds other settings, so it stays", nil
	}
	if servers, _ := c.tree[jsonGroup].(map[string]any); p.kind == placeGroup && len(servers) > 0 {
		return "it holds other servers, so it stays", nil
	}
	return "", nil
}

type settingsSnapshot struct {
	Version  int                          `json:"version"`
	Settings map[contract.StateKey]string `json:"settings"`
}

// Snapshot saves the value of every setting that was read. The value of something
// that the kit does not know is only a digest.
func (s *Settings) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	s.mu.Lock()
	keys := slices.Sorted(maps.Keys(s.seen))
	s.mu.Unlock()
	snap := settingsSnapshot{Version: snapshotVersion, Settings: make(map[contract.StateKey]string, len(keys))}
	for _, key := range keys {
		value, err := s.look(ctx, key)
		if err != nil {
			return contract.Snapshot{}, fmt.Errorf("save the settings: %w", err)
		}
		snap.Settings[key] = value
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("encode the settings: %w", err)
	}
	return contract.Snapshot{Provider: ProviderName, Data: data}, nil
}

// SavedValues reads the values that a snapshot of this provider holds.
func (*Settings) SavedValues(snapshot []byte) (map[contract.StateKey]string, error) {
	var saved settingsSnapshot
	dec := json.NewDecoder(bytes.NewReader(snapshot))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&saved); err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if saved.Version != snapshotVersion || saved.Settings == nil {
		return nil, fmt.Errorf("%w: version %d of the saved settings", platform.ErrCorruptSnapshot, saved.Version)
	}
	return saved.Settings, nil
}

// Restore gives every setting of snap its saved value again. What the kit does not
// know stays as it is.
func (s *Settings) Restore(ctx context.Context, snap contract.Snapshot) error {
	if snap.Provider != ProviderName {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q", platform.ErrSnapshotProviderMismatch, snap.Provider, ProviderName)
	}
	saved, err := s.SavedValues(snap.Data)
	if err != nil {
		return err
	}
	// Sorted, a file comes before what is in it, and "~/.x/" before both.
	keys := slices.Sorted(maps.Keys(saved))
	for _, key := range slices.Backward(keys) {
		if saved[key] != valueNone {
			continue
		}
		reason, err := s.KeepReason(ctx, key, contract.State{}, nil)
		if err != nil {
			return err
		}
		if reason == "" {
			if err := s.Write(ctx, key, contract.State{}); err != nil {
				return err
			}
		}
	}
	for _, key := range keys {
		if value := saved[key]; value != valueNone && !isOther(value) {
			if err := s.Write(ctx, key, contract.State{Value: value}); err != nil {
				return err
			}
		}
	}
	return nil
}

func quote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }

// throughCopy is a shell command that writes what filter makes of a file back into
// it. The copy is private, because the file can hold secrets.
func throughCopy(first, filter, path string) string {
	copied := path + ".wskit-new"
	return "(umask 077 && " + first + filter + " > " + quote(copied) + " && mv " + quote(copied) + " " + quote(path) + ")"
}

// makeFile is the start of a shell command that needs a JSON file. An undo that was
// cut can have removed it.
func makeFile(path string) string {
	return "mkdir -p " + quote(filepath.Dir(path)) + " && { [ -e " + quote(path) + " ] || echo '{}' > " + quote(path) + "; }"
}

// backTo is the place of a setting and the server that it holds with the value want.
// ok is false when the kit cannot say how a person gives it that value.
func (s *Settings) backTo(key contract.StateKey, want contract.State) (p place, e entry, ok bool) {
	p, err := parsePlace(key)
	if err != nil || isOther(want.Value) {
		return p, e, false
	}
	if p.kind != placeServer || want.Value == valueNone {
		return p, e, true
	}
	server, _ := s.cat.Lookup(p.id)
	e, ok = server.known(want.Value)
	return p, e, ok
}

// ByHand says how a person gives a setting in a TOML file the value want in an
// editor. It is empty for every other file. No command can do it with the tools of
// the system: only a reader of TOML knows where a text or a table ends.
func (s *Settings) ByHand(key contract.StateKey, want contract.State) string {
	p, e, ok := s.backTo(key, want)
	if !ok || p.kind == placeFolder || groupOf(p.path) != tomlGroup {
		return ""
	}
	const next = "\n      "
	table := "[" + tomlGroup + "." + p.id
	inEditor := "change " + p.path + " in an editor:" + next
	switch {
	case p.kind == placeFile && want.Value == valueNone:
		return "remove " + p.path + " if nothing is in it any more. If it holds other settings, it stays."
	case p.kind == placeFile:
		return "make " + p.path + " as an empty file if it is not there."
	case p.kind != placeServer:
		return ""
	case want.Value == valueNone:
		return inEditor + "Take out the table " + table + "] with everything in it, and each table whose name starts with " + table + ". as well." +
			next + "Every other table stays, such as that of the next server."
	}
	lines, out := "", managed()
	for _, one := range (config{path: p.path}).tomlSettings(e) {
		lines += next + "  " + one[0] + " = " + one[1]
		out = slices.DeleteFunc(out, func(name string) bool { return name == one[0] })
	}
	return inEditor + "Write these lines directly below the line " + table + "], in place of those that set the same names there:" + lines +
		next + "Take these settings out of that table, if they are there: " + strings.Join(out, ", ") + "." +
		next + "Everything else stays: the other settings of that table, such as enabled or a time limit, its tool tables, and every other table, such as that of the next server." +
		next + "If the table is not there, add it at the end of the file. If the file is not there, make it first." +
		next + "When the run is closed, check the result with `wskit mcp verify`."
}

// SetCommand is the shell command with which a person gives a setting the value
// want. It is empty when there is none, as for a TOML file: see ByHand. A server that
// is there keeps what a person added to it, and a server that goes takes that along,
// as in an undo: a program can refuse a server that has neither a command nor an
// address.
func (s *Settings) SetCommand(key contract.StateKey, want contract.State) string {
	p, e, ok := s.backTo(key, want)
	if !ok || (p.kind != placeFolder && groupOf(p.path) == tomlGroup) {
		return ""
	}
	file, first := config{path: p.path}, ""
	if want.Value != valueNone {
		first = makeFile(p.path) + " && "
	}
	switch {
	case p.kind == placeFolder:
		return s.folders.SetCommand(contract.StateKey(p.path), want)
	case p.kind == placeFile && want.Value == valueNone:
		// The program can have written into the file since. Then it stays.
		return "jq -e '. == {}' " + quote(p.path) + " > /dev/null && rm " + quote(p.path)
	case p.kind == placeFile:
		return "(umask 077 && " + makeFile(p.path) + ")"
	}
	setting, value := "."+connectorsOff, valueOn
	switch p.kind {
	case placeGroup:
		// The servers that are there stay.
		setting, value = "."+jsonGroup, "(."+jsonGroup+" // {})"
	case placeServer:
		setting = "." + jsonGroup + "[" + string(encodeJSON(p.id)) + "]"
		settings := map[string]any{}
		for _, one := range file.settings(e) {
			settings[one.name] = one.value
		}
		value = "((" + setting + " // {}) | del(." + strings.Join(managed(), ", .") + ") + " + string(encodeJSON(settings)) + ")"
	}
	program := setting + " = " + value
	if want.Value == valueNone {
		program = "del(" + setting + ")"
	}
	return throughCopy(first, "jq "+quote(program)+" "+quote(p.path), p.path)
}
