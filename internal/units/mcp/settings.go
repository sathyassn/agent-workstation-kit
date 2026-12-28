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
// attributes. A new file gets perm. before is the SHA-256 hex digest of the
// bytes read before editing, or empty when creating a missing file; nil data
// removes the file if it still matches before. If the live file no longer
// matches before, Replace stops with ErrPlanDrifted.
type Replace func(path string, before contract.Digest, data []byte, perm fs.FileMode) error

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

// extraKeys returns the sorted names of settings on server p outside the
// catalog entry.
func (*Settings) extraKeys(ctx context.Context, p place) ([]string, error) {
	if p.kind != placeServer {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", p.path, err)
	}
	data, value, err := readFile(p.path)
	if err != nil || value != valueThere {
		return nil, err
	}
	c, err := parseConfig(p.path, data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.path, err)
	}
	return c.extraKeys(p.id), nil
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
	if leftovers, err := findUnfinished(p.path); err != nil {
		return err
	} else if len(leftovers) > 0 {
		return fmt.Errorf("%w: %s", ErrPlanDrifted, unfinishedCopySentence(strings.Join(leftovers, ", "), p.path))
	}
	data, fileState, err := readFile(p.path)
	if err != nil {
		return err
	}
	var beforeDigest contract.Digest
	if fileState == valueThere {
		beforeDigest = digestOf(string(data))
	}
	now := fileState
	var c config
	if p.kind != placeFile && fileState == valueThere {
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
		return s.changeFile(p.path, beforeDigest, data, want)
	}
	if p.kind == placeServer && want == valueNone {
		if keys := c.extraKeys(p.id); len(keys) > 0 {
			return fmt.Errorf("%w: %s holds your own settings (%s)", ErrPlanDrifted, key, strings.Join(keys, ", "))
		}
	}
	if data, err = c.edit(p, want, s.cat); err != nil {
		return err
	}
	if err := s.replace(p.path, beforeDigest, data, filePerm); err != nil {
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

func (s *Settings) changeFile(path string, beforeDigest contract.Digest, data []byte, want string) error {
	if want == valueThere {
		if err := s.replace(path, "", emptyFile(path), filePerm); err != nil {
			return fmt.Errorf("make %s: %w", path, err)
		}
		return nil
	}
	if !holdsNothing(path, data) {
		return fmt.Errorf("%w: %s holds other settings", ErrPlanDrifted, path)
	}
	if err := s.replace(path, beforeDigest, nil, filePerm); err != nil {
		return fmt.Errorf("remove the empty settings file: %w", err)
	}
	return nil
}

func holdsNothing(path string, data []byte) bool {
	c, err := parseConfig(path, data)
	return err == nil && len(c.tree) == 0 && len(strings.Trim(string(data), "{}"+jsonSpace)) == 0
}

// unfinishedMark is in the name of the copy that a cut write leaves next to a file.
const (
	unfinishedMark     = ".wskit-tmp-"
	concurrentSaveMark = ".wskit-concurrent-save-"
)

func unfinishedCopySentence(tempPath, targetPath string) string {
	return fmt.Sprintf("an earlier write left %s next to %s; check whether it holds your own settings and move or remove it first", tempPath, targetPath)
}

// Leftovers reports temporary copies left next to the settings files of keys,
// mapping each leftover file path to the same plain explanation used by apply.
func (*Settings) Leftovers(ctx context.Context, keys []contract.StateKey) (map[string]string, error) {
	seen := map[string]bool{}
	out := map[string]string{}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("look for unfinished copies: %w", err)
		}
		p, err := parsePlace(key)
		if err != nil || p.kind == placeFolder || seen[p.path] {
			continue
		}
		seen[p.path] = true
		leftovers, err := findUnfinished(p.path)
		if err != nil {
			return nil, err
		}
		for _, tmp := range leftovers {
			out[tmp] = unfinishedCopySentence(tmp, p.path)
		}
	}
	return out, nil
}

// findUnfinished lists temporary copies that an earlier write left next to path.
// Because a cut right after an atomic swap or move-aside can leave the person's
// own save under such a name, wskit never deletes them automatically; the next
// run names them and stops so a person can inspect them.
func findUnfinished(path string) ([]string, error) {
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list the settings folder: %w", err)
	}
	base := "." + filepath.Base(path)
	var found []string
	for _, en := range entries {
		if !en.Type().IsRegular() {
			continue
		}
		if rest, ours := strings.CutPrefix(en.Name(), base+unfinishedMark); ours && rest != "" && strings.Trim(rest, "0123456789abcdef") == "" {
			found = append(found, filepath.Join(dir, en.Name()))
			continue
		}
		if rest, ours := strings.CutPrefix(en.Name(), base+concurrentSaveMark); ours && rest != "" {
			found = append(found, filepath.Join(dir, en.Name()))
		}
	}
	slices.Sort(found)
	return found, nil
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
	case want.Value != valueNone:
		return "", nil
	case p.kind == placeServer:
		if keys, err := s.extraKeys(ctx, p); err != nil {
			return "", err
		} else if len(keys) > 0 {
			return "it holds your own settings (" + strings.Join(keys, ", ") + "), so it stays", nil
		}
		return "", nil
	case p.kind != placeFile && p.kind != placeGroup:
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

func exactKitLines(file config, e entry, next string, withCondition bool) string {
	var lines string
	cond := func(val string) string {
		if !withCondition {
			return ""
		}
		return next + "(only if it still reads " + val + "; otherwise it is yours, leave it)"
	}
	if groupOf(file.path) == tomlGroup {
		for _, one := range file.tomlSettings(e) {
			lines += next + "  " + one[0] + " = " + one[1] + cond(one[1])
		}
		return lines
	}
	for _, one := range file.settings(e) {
		val := string(encodeJSON(one.value))
		lines += next + "  " + string(encodeJSON(one.name)) + ": " + val + cond(val)
	}
	return lines
}

// ByHand says in plain words how a person gives a settings file or folder the
// value want, naming the file, the entry, and the exact values that belong to
// wskit so everything else stays untouched. No shell command is printed for
// MCP settings or folders because an external command cannot protect concurrent
// saves or a person's edited values.
func (s *Settings) ByHand(key contract.StateKey, want contract.State) string {
	p, e, ok := s.backTo(key, want)
	if !ok {
		return ""
	}
	const next = "\n      "
	isTOML := groupOf(p.path) == tomlGroup
	inEditor := "change " + p.path + " in an editor:" + next
	switch {
	case p.kind == placeFolder && want.Value == valueNone:
		return "remove the folder " + p.path + " only if it is empty."
	case p.kind == placeFolder:
		return "create the folder " + p.path + " if it is not there."
	case p.kind == placeFile && want.Value == valueNone:
		if isTOML {
			return "remove " + p.path + " only if nothing is in it any more. If it holds other settings, it stays."
		}
		return "remove " + p.path + " only if it is empty ({}). If it holds other settings, it stays."
	case p.kind == placeFile:
		if isTOML {
			return "make " + p.path + " as an empty file if it is not there."
		}
		return "make " + p.path + " containing {} if it is not there."
	case p.kind == placeGroup && want.Value == valueNone:
		return inEditor + "Take out \"" + jsonGroup + "\" only if it is empty ({})." +
			next + "Everything else in the file stays."
	case p.kind == placeGroup:
		return inEditor + "Add \"" + jsonGroup + "\": {} if it is missing." +
			next + "Everything else in the file stays."
	case p.kind == placeConnectors && want.Value == valueNone:
		return inEditor + "Take out \"" + connectorsOff + "\": true (only if it still reads true; otherwise it is yours, leave it)." +
			next + "Everything else in the file stays."
	case p.kind == placeConnectors:
		return inEditor + "If \"" + connectorsOff + "\" is already there and is not true, leave it as it is. Only if it is gone, add \"" + connectorsOff + "\": true." +
			next + "Everything else in the file stays."
	case p.kind != placeServer:
		return ""
	}
	file := config{path: p.path}
	if want.Value == valueNone {
		server, found := s.cat.Lookup(p.id)
		var lines string
		if found {
			lines = exactKitLines(file, server.entry(), next, true)
		}
		if isTOML {
			table := "[" + tomlGroup + "." + p.id
			return inEditor + "In " + table + "], the settings of wskit are:" + lines +
				next + "Remove " + table + "] whole only when all its values are wskit's values above and nothing of yours remains (such as enabled or a time limit) and no " + table + ". table remains." +
				next + "If you changed any of them, leave the whole entry as it is so you do not break your own settings." +
				next + "Leave every other table (such as that of the next server) as it is."
		}
		entryName := jsonGroup + "." + p.id
		return inEditor + "In " + entryName + ", the settings of wskit are:" + lines +
			next + "Remove " + entryName + " whole only when all its values are wskit's values above and nothing of yours remains (such as timeout, disabled, or disabledTools)." +
			next + "If you changed any of them, leave the whole entry as it is so you do not break your own settings." +
			next + "Leave every other server as it is."
	}
	lines := exactKitLines(file, e, next, false)
	if isTOML {
		table := "[" + tomlGroup + "." + p.id + "]"
		return inEditor + "If " + table + " is already there and is not exactly wskit's entry below, leave it whole; add nothing to it." +
			next + "Only if " + table + " is gone, add it with these lines of wskit (if the file is not there, make it first):" + lines +
			next + "Everything else stays: any other settings of your own, its tool tables, and every other table, such as that of the next server." +
			next + "When the run is closed, check the result with `wskit mcp verify`."
	}
	entryName := jsonGroup + "." + p.id
	return inEditor + "If " + entryName + " is already there and is not exactly wskit's entry below, leave it whole; add nothing to it." +
		next + "Only if " + entryName + " is gone, add it under \"" + jsonGroup + "\" with these lines of wskit:" + lines +
		next + "Everything else stays: your own settings and every other server." +
		next + "When the run is closed, check the result with `wskit mcp verify`."
}

// FileOf names the settings file or folder of key, so that the recovery gives no step
// through a link there. It is empty for a key that names neither.
func (*Settings) FileOf(key contract.StateKey) string {
	p, err := parsePlace(key)
	if err != nil {
		return ""
	}
	return p.path
}

// SetCommand returns no shell command: every MCP settings file and folder is
// described in plain words by ByHand so no printed command can overwrite a
// person's concurrent save or edited values.
func (*Settings) SetCommand(contract.StateKey, contract.State) string {
	return ""
}
