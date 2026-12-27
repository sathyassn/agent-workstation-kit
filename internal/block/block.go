// Package block edits managed blocks in the text of a file. A managed block is
// the lines from its Begin marker to its End marker. Each marker is one whole
// line that holds the block ID as a word, so Remove finds the block from its ID
// alone. Everything outside the markers stays byte-identical.
package block

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ErrMarkers reports managed-block markers that are missing, repeated or out of
// order.
var ErrMarkers = errors.New("managed block markers are invalid")

// Validate checks the markers and the body of b.
func Validate(b contract.ManagedBlock) error {
	id := string(b.ID)
	for _, m := range []string{b.Begin, b.End} {
		if m == "" || strings.ContainsAny(m, "\r\n") || !slices.Contains(strings.Fields(m), id) {
			return fmt.Errorf("%w: marker %q must be one line holding the word %q", ErrMarkers, m, id)
		}
	}
	if id == "" || b.Begin == b.End {
		return fmt.Errorf("%w: block %q needs an ID and distinct markers", ErrMarkers, id)
	}
	for _, line := range strings.Split(b.Body, "\n") {
		if slices.Contains(strings.Fields(line), id) {
			return fmt.Errorf("%w: body of block %q repeats its ID", ErrMarkers, id)
		}
	}
	return nil
}

// MarkerLines returns the indexes of lines that hold id as a word.
func MarkerLines(lines []string, id contract.BlockID) []int {
	var idx []int
	for i, l := range lines {
		if slices.Contains(strings.Fields(l), string(id)) {
			idx = append(idx, i)
		}
	}
	return idx
}

// Text returns b as it stands in a file.
func Text(b contract.ManagedBlock) string {
	body := b.Body
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return b.Begin + "\n" + body + b.End + "\n"
}

// Ensure returns content with block b in place: replaced if present, appended if
// not.
func Ensure(content string, b contract.ManagedBlock) (string, error) {
	if err := Validate(b); err != nil {
		return "", err
	}
	block := Text(b)
	lines := strings.SplitAfter(content, "\n")
	switch idx := MarkerLines(lines, b.ID); len(idx) {
	case 0:
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		return content + block, nil
	case 2:
		if strings.TrimRight(lines[idx[0]], "\r\n") != b.Begin || strings.TrimRight(lines[idx[1]], "\r\n") != b.End {
			return "", fmt.Errorf("%w: block %q markers differ from the requested ones", ErrMarkers, b.ID)
		}
		end := lines[idx[1]]
		if !strings.HasSuffix(end, "\n") {
			block = strings.TrimSuffix(block, "\n")
		}
		return strings.Join(lines[:idx[0]], "") + block + strings.Join(lines[idx[1]+1:], ""), nil
	default:
		return "", fmt.Errorf("%w: block %q has %d marker lines", ErrMarkers, b.ID, len(idx))
	}
}

// Remove returns content without block id. A missing block is no change.
func Remove(content string, id contract.BlockID) (string, error) {
	lines := strings.SplitAfter(content, "\n")
	switch idx := MarkerLines(lines, id); len(idx) {
	case 0:
		return content, nil
	case 2:
		return strings.Join(lines[:idx[0]], "") + strings.Join(lines[idx[1]+1:], ""), nil
	default:
		return "", fmt.Errorf("%w: block %q has %d marker lines", ErrMarkers, id, len(idx))
	}
}

// Find returns the block id as it stands in content, or empty text when it is
// not there.
func Find(content string, id contract.BlockID) (string, error) {
	lines := strings.SplitAfter(content, "\n")
	switch idx := MarkerLines(lines, id); len(idx) {
	case 0:
		return "", nil
	case 2:
		return strings.Join(lines[idx[0]:idx[1]+1], ""), nil
	default:
		return "", fmt.Errorf("%w: block %q has %d marker lines", ErrMarkers, id, len(idx))
	}
}
