package power

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	recordVersion = 1

	// maxRecordSize is far above the size of a real record.
	maxRecordSize = 64 * 1024
)

// earlierValue is one setting as it was before the kit first changed it.
type earlierValue struct {
	Earlier string `json:"earlier"`
	Set     string `json:"set"`
}

// record is the file that undo reads. The kit writes it before it changes a
// setting, and the first earlier value of a setting is never replaced.
type record struct {
	Version int                                `json:"version"`
	Values  map[contract.StateKey]earlierValue `json:"values"`
}

func (r record) with(key contract.StateKey, v earlierValue) record {
	next := record{Version: recordVersion, Values: maps.Clone(r.Values)}
	if next.Values == nil {
		next.Values = map[contract.StateKey]earlierValue{}
	}
	if old, ok := next.Values[key]; ok {
		v.Earlier = old.Earlier
	}
	next.Values[key] = v
	return next
}

func encodeRecord(r record) ([]byte, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode the record of earlier power values: %w", err)
	}
	return append(data, '\n'), nil
}

func decodeRecord(data []byte) (record, error) {
	var r record
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return record{}, fmt.Errorf("%w: %w", ErrRecordInvalid, err)
	}
	if r.Version != recordVersion || len(r.Values) == 0 {
		return record{}, fmt.Errorf("%w: unknown version or no values", ErrRecordInvalid)
	}
	for key, v := range r.Values {
		for _, value := range []string{v.Earlier, v.Set} {
			// PowerCommand refuses an unknown key and an invalid value.
			if _, err := darwin.PowerCommand(key, value); err != nil {
				return record{}, fmt.Errorf("%w: %w", ErrRecordInvalid, err)
			}
		}
	}
	return r, nil
}

// readRecord returns the record and its bytes. Nil bytes mean that the kit
// has not changed a power setting on this Mac.
func (u *Unit) readRecord() (record, []byte, error) {
	path := u.RecordPath()
	name := path
	if u.opts.Root != "" {
		name = filepath.Join(u.opts.Root, path)
	}
	info, err := os.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return record{}, nil, nil
	case errors.Is(err, fs.ErrPermission):
		return record{}, nil, fmt.Errorf("%w: %s", ErrNeedsAdministrator, path)
	case err != nil:
		return record{}, nil, fmt.Errorf("read %s: %w", path, err)
	case !info.Mode().IsRegular() || info.Size() > maxRecordSize:
		return record{}, nil, fmt.Errorf("%w: %s is not a normal file of the expected size", ErrRecordInvalid, path)
	}
	data, err := os.ReadFile(name) //nolint:gosec // fixed path of the kit's own record
	if errors.Is(err, fs.ErrPermission) {
		return record{}, nil, fmt.Errorf("%w: %s", ErrNeedsAdministrator, path)
	}
	if err != nil {
		return record{}, nil, fmt.Errorf("read %s: %w", path, err)
	}
	r, err := decodeRecord(data)
	if err != nil {
		return record{}, nil, fmt.Errorf("read %s: %w", path, err)
	}
	return r, data, nil
}
