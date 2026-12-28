package managed

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
)

const (
	recordVersion  = 1
	commandTimeout = 2 * time.Minute
)

// keptFile is a file as it was before the kit, and what the kit wrote. The
// content from before is in the copy beside the record.
type keptFile struct {
	Path    string `json:"path"`
	Existed bool   `json:"existed"`
	// Before and Set are the digests of the whole file with its mode and owner.
	Before contract.Digest `json:"before,omitempty"`
	Mode   fs.FileMode     `json:"mode,omitempty"`
	Owner  contract.Owner  `json:"owner"`
	Set    contract.Digest `json:"set"`
	// Block is the block that the kit put in. Everything else in the file belongs
	// to others.
	Block *contract.ManagedBlock `json:"block,omitempty"`
	// Changed says that a later apply found the file not as the apply before it had
	// left it: somebody wrote lines beside the block. The copy from before then
	// lacks them, so an undo takes out only the block.
	Changed bool `json:"changed,omitempty"`
}

// keptSetting is a setting as it was before the kit, and what the kit set.
type keptSetting struct {
	Provider contract.StateProviderName `json:"provider"`
	Key      contract.StateKey          `json:"key"`
	Label    string                     `json:"label"`
	// null is no value, and "" is an empty one.
	Earlier value `json:"earlier"`
	Set     value `json:"set"`
}

func (s keptSetting) target() string { return string(s.Provider) + ":" + string(s.Key) }

// keptWork is a piece of work, and whether the kit did it or found it done.
type keptWork struct {
	Target string `json:"target"`
	ByKit  bool   `json:"by_kit"`
	Stays  string `json:"stays,omitempty"`
}

// record is what an undo needs. The entries are in the order of the changes.
type record struct {
	Version  int             `json:"version"`
	Unit     contract.UnitID `json:"unit"`
	Inputs   contract.Inputs `json:"inputs"`
	Files    []keptFile      `json:"files"`
	Settings []keptSetting   `json:"settings"`
	Work     []keptWork      `json:"work"`
	// Ways are the ways in that the applies could block whose changes are still in
	// the record. UndoWays are those over which a person confirms the undo, when they
	// are others.
	Ways     []guard.Way `json:"ways,omitempty"`
	UndoWays []guard.Way `json:"undo_ways,omitempty"`
	// Sum is the digest of the record without it. An entry that is missing or was
	// changed does not fit it, so a damaged record is not taken for a small one.
	Sum contract.Digest `json:"sum"`
}

func (r record) sum() (contract.Digest, error) {
	r.Sum = ""
	data, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("encode the record of the earlier state: %w", err)
	}
	return digest(data), nil
}

func (r record) clone() record {
	r.Files, r.Settings, r.Work = orEmpty(r.Files), orEmpty(r.Settings), orEmpty(r.Work)
	return r
}

func (r record) undoWays() []guard.Way {
	if len(r.UndoWays) > 0 {
		return r.UndoWays
	}
	return r.Ways
}

// stays are the lines about the work that an undo leaves.
func (r record) stays() []string {
	var out []string
	for _, w := range r.Work {
		if w.ByKit && w.Stays != "" {
			out = append(out, w.Stays)
		}
	}
	return out
}

// hasSomeOf reports whether r still has a file or a setting of earlier, so that an
// undo takes back something of an earlier apply.
func (r record) hasSomeOf(earlier record) bool {
	return slices.ContainsFunc(earlier.Files, func(f keptFile) bool { return r.file(f.Path) >= 0 }) ||
		slices.ContainsFunc(earlier.Settings, func(s keptSetting) bool { return r.setting(s.target()) >= 0 })
}

func (r record) file(path string) int {
	return slices.IndexFunc(r.Files, func(f keptFile) bool { return f.Path == path })
}

func (r record) setting(target string) int {
	return slices.IndexFunc(r.Settings, func(s keptSetting) bool { return s.target() == target })
}

func (u *Unit) encode(r record) (live, error) {
	r.Version, r.Unit = recordVersion, u.ID()
	// Facts of the system are read again each time. In the record they would make
	// every update of the system a change of the part.
	r.Inputs.Files, r.Inputs.Platform = nil, contract.PlatformFacts{}
	var err error
	if r.Sum, err = r.sum(); err != nil {
		return live{}, err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return live{}, fmt.Errorf("encode the record of the earlier state: %w", err)
	}
	return private(append(data, '\n')), nil
}

// private is a file that only the account of the part reads.
func private(data []byte) live {
	return live{exists: true, data: data, mode: privateMode, owner: processOwner()}
}

// readRecord returns the record and its file. A file that is not there means that
// the kit has not applied the part.
func (u *Unit) readRecord() (record, live, error) {
	now, err := u.files.look(u.RecordPath())
	switch {
	case err != nil:
		return record{}, live{}, err
	case now.problem != "":
		return record{}, live{}, fmt.Errorf("%w: %s %s", ErrRecord, u.RecordPath(), now.problem)
	case !now.exists:
		return record{}, live{}, nil
	}
	var r record
	dec := json.NewDecoder(bytes.NewReader(now.data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return record{}, live{}, fmt.Errorf("%w: %s: %w", ErrRecord, u.RecordPath(), err)
	}
	if r.Version != recordVersion || r.Unit != u.ID() {
		return record{}, live{}, fmt.Errorf("%w: %s has another version or belongs to another part", ErrRecord, u.RecordPath())
	}
	if sum, err := r.sum(); err != nil || r.Sum != sum {
		return record{}, live{}, errors.Join(fmt.Errorf("%w: %s is damaged: entries are missing or were changed", ErrRecord, u.RecordPath()), err)
	}
	// The record names what an undo writes. Nothing outside the part may follow
	// from it.
	for _, f := range r.Files {
		if !slices.Contains(u.o.Paths, f.Path) {
			return record{}, live{}, fmt.Errorf("%w: %s names %s, which is not a file of the part", ErrRecord, u.RecordPath(), f.Path)
		}
	}
	for _, s := range r.Settings {
		if _, err := u.provider(s.Provider); err != nil || !u.owns(s.Key) {
			return record{}, live{}, fmt.Errorf("%w: %s names %s, which is not a setting of the part", ErrRecord, u.RecordPath(), s.target())
		}
	}
	return r, now, nil
}

func (u *Unit) provider(name contract.StateProviderName) (*store, error) {
	for _, s := range u.settings {
		if s.Name() == name {
			return s, nil
		}
	}
	return nil, fmt.Errorf("%w: %s has no provider %q", ErrPart, u.ID(), name)
}

func digest(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}
