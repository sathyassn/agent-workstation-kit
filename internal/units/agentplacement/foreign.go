package agentplacement

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Foreign names what this request would replace or remove although no run in the
// journal of the kit wrote it, and although it is not what the kit writes. last is
// the last apply from the journal, or nil when the journal knows of none. In a
// startup file only the block counts: the rest belongs to the person. left are the
// files that the kit wrote and that an undo then left, because somebody had changed
// them. The journal knows those, so the text says that instead.
//
// The contents never go into the text: they can be a secret of the person.
func (u *Unit) Foreign(ctx context.Context, last *contract.Receipt, left []string) ([]string, error) {
	edits, err := u.edits(ctx)
	if err != nil {
		return nil, err
	}
	startup := u.startupKinds()
	var out []string
	for _, e := range edits {
		path := e.change.Target
		if knows(last, path) {
			continue
		}
		verb := "replace"
		switch e.change.Action {
		case contract.ActionReplace:
		case contract.ActionRemove:
			verb = "remove"
		default:
			continue
		}
		kind, isStartup := startup[path]
		wasLeft := slices.Contains(left, path)
		if !isStartup {
			text := "%s exists, and no journal of wskit knows it. It is not what wskit would write, " +
				"so wskit does not %s it. Move it away first, and keep what you need from it"
			if wasLeft {
				text = "an earlier undo left %s, because it was changed after wskit wrote it. " +
					"So wskit does not %s it. Move it away, keep what you need from it, and start again"
			}
			out = append(out, fmt.Sprintf(text, path, verb))
			continue
		}
		data, err := readFile(ctx, path)
		if err != nil {
			return nil, err
		}
		r, err := findBlock(data)
		if err != nil {
			return nil, err
		}
		end := []byte("\n") // the last line of a file can be without it
		block := bytes.TrimSuffix(data[r.start:r.end], end)
		if !r.present() || wroteBlock(block, kind, u.wrapper(), r.created) {
			continue
		}
		why := ", and no journal of wskit knows it. It is not what wskit would write"
		if wasLeft {
			why = ". An earlier undo left this file, because it was changed after wskit wrote it. The block is not what wskit would write"
		}
		first := 1 + bytes.Count(data[:r.start], end)
		out = append(out, fmt.Sprintf("%s holds a block with the marks of wskit in lines %d to %d%s, "+
			"so wskit does not replace it. Copy what you need from it to another place in the file, "+
			"delete these lines with both marks, and start again", path, first, first+bytes.Count(block, end), why))
	}
	return out, nil
}

// knows reports whether a run of the last apply wrote path.
func knows(last *contract.Receipt, path string) bool {
	return last != nil && slices.ContainsFunc(last.Changes, func(ch contract.AppliedChange) bool { return ch.Target == path })
}
