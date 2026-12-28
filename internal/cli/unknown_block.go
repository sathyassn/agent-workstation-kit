package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// otherBlock looks at a file of a person that a plan replaces, because the part
// keeps its block there. When the file holds a block with the marks of the part
// already, the plan would replace what is in it, so its contents are not what the
// kit writes. Then otherBlock says so, with the lines. It is empty when the file
// holds no such block. wasLeft says that an undo left the file, because somebody
// had changed it after the kit wrote it.
//
// The contents never go into the message: they can be a secret of the person.
func (part accountPart) otherBlock(path string, wasLeft bool) (string, error) {
	if part.blocks == nil {
		return "", nil
	}
	blocks, err := part.blocks()
	if err != nil {
		return "", err
	}
	b, ok := blocks[filepath.Base(path)]
	if !ok {
		return "", nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // a startup file of the account itself
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil // the apply compares the file with the plan once more
	}
	if err != nil {
		return "", fmt.Errorf("look for the block of %s: %w", part.id, err)
	}
	first, last := 0, 0 // counted from 1
	for i, line := range strings.Split(string(data), "\n") {
		if !slices.Contains(strings.Fields(line), string(b.ID)) {
			continue
		}
		if last = i + 1; first == 0 {
			first = last
		}
	}
	if first == 0 {
		return "", nil
	}
	why := ", and no journal of wskit knows it. It is not what wskit would write"
	if wasLeft {
		why = ". An earlier undo left this file, because it was changed after wskit wrote it. The block is not what wskit would write"
	}
	return fmt.Sprintf("%s holds a block with the marks of wskit in lines %d to %d%s, "+
		"so wskit does not replace it. Copy what you need from it to another place in the file, "+
		"delete these lines with both marks, and start again", path, first, last, why), nil
}
