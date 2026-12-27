package engine

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// An undo returns a file exactly, or not at all. In a file that belongs to a
// person, where the kit only added one managed block, there is a second way: if
// the file changed since, the undo takes out the block alone. It does that only
// when the block is still what the kit wrote. Every other line stays as it is.

// wrote is what the journal proves about the last run that wrote a file.
type wrote struct {
	original string          // the content before the first run
	found    string          // the content that the last run found
	left     contract.Digest // the content that it left
}

// blockCut is a file without the block of the kit. first and last are the
// lines of the block, counted from 1. Both are 0 when no block was there.
type blockCut struct {
	rest        string
	first, last int
}

// cutBlock takes the block b out of live. The journal holds no copy of the
// block, but it proves one: the block of live, put into what the last run
// found, must give exactly what that run left.
//
// The body of b is what this version of the kit writes. It serves only to say
// more about a changed block. reason says why the block cannot be taken out.
func cutBlock(live string, w wrote, b contract.ManagedBlock) (cut blockCut, reason string) {
	if len(markerLines(strings.SplitAfter(w.original, "\n"), b.ID)) > 0 {
		return cut, "it is not as the kit left it, and it already held this block before the first run"
	}
	content, err := ensureBlock(w.found, b)
	sameVersion := err == nil && digest([]byte(content)) == w.left
	lines := strings.SplitAfter(live, "\n")
	named := markerLines(lines, b.ID)
	if len(named) == 0 {
		if at := strings.Index(live, b.Body); sameVersion && b.Body != "" && at >= 0 {
			return cut, fmt.Sprintf("the two lines that mark the block of the kit are gone, but its content is still there from line %d on",
				strings.Count(live[:at], "\n")+1)
		}
		return blockCut{rest: live}, ""
	}
	first, last := onlyLine(lines, b.Begin), onlyLine(lines, b.End)
	if first < 0 || last < first {
		return cut, fmt.Sprintf("the lines `%s` and `%s` are not there once each and in this order, so the kit cannot tell where its block is. Look at %s",
			b.Begin, b.End, lineNumbers(named))
	}
	body := lines[first+1 : last]
	b.Body, content = strings.Join(body, ""), b.Body
	if left, err := ensureBlock(w.found, b); err != nil || digest([]byte(left)) != w.left {
		reason = fmt.Sprintf("lines %d to %d, the block of the kit, are not as the kit wrote them", first+1, last+1)
		if sameVersion {
			reason += fmt.Sprintf("; the first difference is in line %d", first+2+samePrefix(body, strings.SplitAfter(content, "\n")))
		}
		return cut, reason
	}
	before, after := strings.Join(lines[:first], ""), strings.Join(lines[last+1:], "")
	if tail := w.original[strings.LastIndex(w.original, "\n")+1:]; after == "" && tail != "" && first > 0 && lines[first-1] == tail+"\n" {
		// The original did not end with a line break. The kit added it before
		// its block, so it goes with the block.
		before = strings.TrimSuffix(before, "\n")
	}
	return blockCut{rest: before + after, first: first + 1, last: last + 1}, ""
}

// onlyLine returns the index of the one line that is exactly want, or -1.
func onlyLine(lines []string, want string) int {
	at := -1
	for i, l := range lines {
		if strings.TrimSuffix(l, "\n") != want {
			continue
		}
		if at >= 0 {
			return -1
		}
		at = i
	}
	return at
}

// samePrefix counts the lines at the start that a and b have in common.
func samePrefix(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// lineNumbers names lines, given by index, as a person counts them.
func lineNumbers(indexes []int) string {
	if len(indexes) == 1 {
		return "line " + strconv.Itoa(indexes[0]+1)
	}
	var numbers []string
	for _, i := range indexes {
		numbers = append(numbers, strconv.Itoa(i+1))
	}
	return "lines " + strings.Join(numbers, ", ")
}

// blockOf returns the managed block that the kit keeps in the file at path.
func (e *Engine) blockOf(path string) (contract.ManagedBlock, bool) {
	b, ok := e.opts.Blocks[filepath.Base(path)]
	return b, ok
}

// takeOut plans an undo for the file of c that is not as the kit left it. It
// changes only the content: the mode, the owner and the attributes stay as they
// are now.
func (e *Engine) takeOut(t RecoveryTarget, s recoveryStep, c *chain, b contract.ManagedBlock) (RecoveryTarget, recoveryStep, error) {
	if err := validateBlock(b); err != nil {
		return t, s, err
	}
	switch s.live.Kind {
	case KindFile:
	case KindAbsent:
		return leave(t, "it is not there any more"), s, nil
	default:
		return leave(t, "it is a link now, or not a plain file of its own"), s, nil
	}
	data, err := readFileAt(e.real(t.Target))
	if err != nil {
		return t, s, fmt.Errorf("read %s: %w", t.Target, err)
	}
	if digest(data) != s.live.Digest {
		return leave(t, "it changed while the kit was working"), s, nil
	}
	cut, reason := cutBlock(string(data), wrote{original: string(c.data), found: string(c.found), left: c.end.Digest}, b)
	if reason != "" {
		t.BlockChanged = true
		return leave(t, reason), s, nil
	}
	// The saved version is of the whole file, and that is not what goes back.
	t.Saved, t.Command = "", ""
	if cut.last == 0 {
		t.Effect, t.Want, t.Reason = EffectKeep, t.Live, "the block of the kit is not in it any more"
		return t, s, nil
	}
	s.entry, s.data = s.live, []byte(cut.rest)
	s.entry.Digest = digest(s.data)
	t.Effect, t.Want = EffectTakeOut, stateDigest(s.entry)
	t.Reason = fmt.Sprintf("only lines %d to %d, the block of the kit; every other line stays as it is", cut.first, cut.last)
	return t, s, nil
}
