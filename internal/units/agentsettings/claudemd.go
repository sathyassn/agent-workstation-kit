package agentsettings

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	importBareAgentsMD     = "@AGENTS.md"
	importRelativeAgentsMD = "@./AGENTS.md"
	markerOwnerPerson      = "<!-- wskit:owner=person -->"
	markerPersonOwned      = "<!-- wskit:person-owned -->"
)

// ClaudeMDImportMatch identifies one standalone @AGENTS.md import line found
// outside fenced code blocks in a parent CLAUDE.md file.
type ClaudeMDImportMatch struct {
	// LineNumber is the 1-based line number in the file.
	LineNumber int
	// Line is the exact line text without its trailing newline or CRLF.
	Line string
}

// ClaudeMDEditPreview describes the planned removal of @AGENTS.md import
// line(s) from one managed parent CLAUDE.md file.
type ClaudeMDEditPreview struct {
	Path        string
	Removed     []ClaudeMDImportMatch
	Before      contract.Digest
	After       contract.Digest
	DiffPreview string
}

type rawLine struct {
	content string
	ending  string
}

func splitPreservingLineEndings(s string) []rawLine {
	if s == "" {
		return nil
	}
	var lines []rawLine
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i > start && s[i-1] == '\r' {
				lines = append(lines, rawLine{content: s[start : i-1], ending: "\r\n"})
			} else {
				lines = append(lines, rawLine{content: s[start:i], ending: "\n"})
			}
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, rawLine{content: s[start:], ending: ""})
	}
	return lines
}

type fenceState struct {
	active bool
	char   byte
	length int
}

// updateFence advances CommonMark fenced-code-block tracking for one line and
// reports whether this line lies inside (or delimits) a fenced code block.
func (f *fenceState) update(line string) bool {
	trimmed := trimUpToThreeSpaces(line)
	if !f.active {
		if ch, n, ok := parseFenceOpener(trimmed); ok {
			f.active = true
			f.char = ch
			f.length = n
			return true
		}
		return false
	}
	if isFenceCloser(trimmed, f.char, f.length) {
		f.active = false
		f.char = 0
		f.length = 0
	}
	return true
}

func trimUpToThreeSpaces(s string) string {
	n := 0
	for n < 3 && n < len(s) && s[n] == ' ' {
		n++
	}
	return s[n:]
}

func parseFenceOpener(s string) (char byte, length int, ok bool) {
	if len(s) < 3 {
		return 0, 0, false
	}
	ch := s[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick info strings cannot contain backticks per CommonMark.
	if ch == '`' && strings.ContainsRune(s[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceCloser(s string, ch byte, minLen int) bool {
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimRight(s[n:], " \t") == ""
}

func isAgentsMDImportLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed == importBareAgentsMD || trimmed == importRelativeAgentsMD
}

// FindAgentsMDImports scans data for standalone @AGENTS.md or @./AGENTS.md
// import lines outside fenced code blocks.
func FindAgentsMDImports(data []byte) []ClaudeMDImportMatch {
	lines := splitPreservingLineEndings(string(data))
	var fence fenceState
	var matches []ClaudeMDImportMatch
	for idx, ln := range lines {
		if fence.update(ln.content) {
			continue
		}
		if isAgentsMDImportLine(ln.content) {
			matches = append(matches, ClaudeMDImportMatch{
				LineNumber: idx + 1,
				Line:       ln.content,
			})
		}
	}
	return matches
}

// HasPersonOwnerMarker reports whether data contains an explicit person-owned
// HTML comment marker (<!-- wskit:owner=person --> or <!-- wskit:person-owned -->)
// outside fenced code blocks.
func HasPersonOwnerMarker(data []byte) bool {
	lines := splitPreservingLineEndings(string(data))
	var fence fenceState
	for _, ln := range lines {
		if fence.update(ln.content) {
			continue
		}
		norm := strings.ToLower(strings.TrimSpace(ln.content))
		if norm == markerOwnerPerson || norm == markerPersonOwned {
			return true
		}
	}
	return false
}

// RemoveAgentsMDImports removes standalone @AGENTS.md / @./AGENTS.md import
// lines outside fenced code blocks while keeping every other line and its
// original line ending byte-identical.
func RemoveAgentsMDImports(data []byte) (updated []byte, removed []ClaudeMDImportMatch) {
	lines := splitPreservingLineEndings(string(data))
	if len(lines) == 0 {
		return bytes.Clone(data), nil
	}
	var fence fenceState
	var buf strings.Builder
	buf.Grow(len(data))
	for idx, ln := range lines {
		if !fence.update(ln.content) && isAgentsMDImportLine(ln.content) {
			removed = append(removed, ClaudeMDImportMatch{
				LineNumber: idx + 1,
				Line:       ln.content,
			})
			continue
		}
		buf.WriteString(ln.content)
		buf.WriteString(ln.ending)
	}
	if len(removed) == 0 {
		return bytes.Clone(data), nil
	}
	return []byte(buf.String()), removed
}

// PreviewRemoveAgentsMDImports builds a line-level preview of removing
// standalone @AGENTS.md import line(s) from path without mutating anything.
func PreviewRemoveAgentsMDImports(path string, data []byte) (ClaudeMDEditPreview, []byte) {
	updated, removed := RemoveAgentsMDImports(data)
	if len(removed) == 0 {
		return ClaudeMDEditPreview{
			Path:   path,
			Before: digestBytes(data),
			After:  digestBytes(data),
		}, updated
	}
	diffLines := make([]string, 0, 2+2*len(removed))
	diffLines = append(diffLines,
		"--- "+path+" (before)",
		"+++ "+path+" (after)",
	)
	for _, m := range removed {
		diffLines = append(diffLines,
			fmt.Sprintf("@@ line %d @@", m.LineNumber),
			"-"+m.Line,
		)
	}
	return ClaudeMDEditPreview{
		Path:        path,
		Removed:     removed,
		Before:      digestBytes(data),
		After:       digestBytes(updated),
		DiffPreview: strings.Join(diffLines, "\n") + "\n",
	}, updated
}
