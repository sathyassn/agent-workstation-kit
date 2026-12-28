package shell

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Managed block and configuration constants (EPC-008 AC-1, AC-2, AC-4).
const (
	ConfigKeyPrompt contract.ConfigKey = "shell.prompt"
	BlockID         contract.BlockID   = "wskit-shell"
)

// Managed block markers and shell file names.
const (
	BlockBegin = "# BEGIN wskit-shell"
	BlockEnd   = "# END wskit-shell"

	ZshrcFilename   = ".zshrc"
	PluginsFilename = ".zsh_plugins.txt"

	agentGuardCondition = `if [[ -o interactive && -z "${CLAUDECODE+x}" && -z "${AGENT_NONINTERACTIVE+x}" ]]; then`
)

// PromptMode selects the interactive prompt setup inside the guarded block.
type PromptMode string

// Allowed shell.prompt values.
const (
	PromptDefault  PromptMode = "default"
	PromptStarship PromptMode = "starship"
	PromptNone     PromptMode = "none"
)

// Valid reports whether m is a supported PromptMode.
func (m PromptMode) Valid() bool {
	return m == PromptDefault || m == PromptStarship || m == PromptNone
}

// ParsePromptMode validates shell.prompt (defaulting to PromptDefault when unset).
func ParsePromptMode(cfg map[contract.ConfigKey]string) (PromptMode, bool, error) {
	raw, ok := cfg[ConfigKeyPrompt]
	if !ok {
		return PromptDefault, false, nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, &ValidationError{
			Field:   ConfigKeyPrompt,
			Message: fmt.Sprintf("must not be empty when set (want %q, %q, or %q)", PromptDefault, PromptStarship, PromptNone),
		}
	}
	m := PromptMode(trimmed)
	if !m.Valid() {
		return "", false, &ValidationError{
			Field:   ConfigKeyPrompt,
			Message: fmt.Sprintf("invalid value %q (want %q, %q, or %q)", raw, PromptDefault, PromptStarship, PromptNone),
		}
	}
	return m, m != PromptDefault, nil
}

// The lines between these marks in dotfiles/zshrc.managed are about the history.
// They go only into a ~/.zshrc that wskit makes, never into one of a person.
const (
	historyBegin = "  # wskit: history begin\n"
	historyEnd   = "  # wskit: history end\n"
)

// earlierHistory is what the block of earlier versions set about the history, in
// every ~/.zshrc: another history file, and an option that removes entries. An
// update takes these lines out of the ~/.zshrc of a person. It never changes.
const earlierHistory = `  setopt HIST_IGNORE_ALL_DUPS
  setopt SHARE_HISTORY
  # Separate brokered terminal histories by initiating operator. This is an
  # operational aid, not a tamper-proof audit boundary; direct desktop terminals
  # intentionally use the "desktop" bucket.
  history_owner=${AGENT_OPERATOR:-desktop}
  history_owner=${history_owner//[^a-zA-Z0-9_.-]/_}
  HISTFILE="$HOME/.zsh_history.$history_owner"
  HISTSIZE=50000
  SAVEHIST=50000
  unset history_owner
`

// The history lines that a body has.
type historyLines int

const (
	historyNone    historyLines = iota // the block in the ~/.zshrc of a person
	historyOwn                         // a ~/.zshrc that wskit makes
	historyEarlier                     // the block of earlier versions
)

// RenderBlockBody is the block for the ~/.zshrc of a person: embedded
// dotfiles/zshrc.managed without its history lines, with the selected interactive
// prompt option inside the CLAUDECODE/interactive guard.
func RenderBlockBody(mode PromptMode) (string, error) {
	return renderBody(mode, historyNone)
}

// RenderTemplateBody is the block of a ~/.zshrc that wskit makes, with the history
// lines.
func RenderTemplateBody(mode PromptMode) (string, error) {
	return renderBody(mode, historyOwn)
}

// KnownBodies are the bodies that wskit writes or wrote for mode.
func KnownBodies(mode PromptMode) ([]string, error) {
	var bodies []string
	for _, h := range []historyLines{historyNone, historyOwn, historyEarlier} {
		body, err := renderBody(mode, h)
		if err != nil {
			return nil, err
		}
		bodies = append(bodies, body)
	}
	return bodies, nil
}

func renderBody(mode PromptMode, history historyLines) (string, error) {
	if !mode.Valid() {
		return "", &ValidationError{Field: ConfigKeyPrompt, Message: fmt.Sprintf("invalid prompt mode %q", mode)}
	}
	raw, err := fs.ReadFile(wskit.DotfilesFS(), "dotfiles/zshrc.managed")
	if err != nil {
		return "", fmt.Errorf("read embedded dotfiles/zshrc.managed: %w", err)
	}
	head, rest, ok := strings.Cut(string(raw), historyBegin)
	own, tail, ok2 := strings.Cut(rest, historyEnd)
	if !ok || !ok2 {
		return "", fmt.Errorf("%w: embedded dotfiles/zshrc.managed misses its history marks", ErrInvalidConfig)
	}
	switch history {
	case historyNone:
		raw = []byte(head + strings.TrimPrefix(tail, "\n"))
	case historyOwn:
		raw = []byte(head + own + tail)
	case historyEarlier:
		raw = []byte(head + earlierHistory + tail)
	}
	body := strings.TrimRight(string(raw), "\n")
	if !strings.Contains(body, agentGuardCondition) {
		return "", fmt.Errorf("%w: embedded dotfiles/zshrc.managed missing CLAUDECODE guard", ErrInvalidConfig)
	}
	switch mode {
	case PromptStarship:
		const starshipSnippet = "\n  if command -v starship >/dev/null 2>&1; then\n    eval \"$(starship init zsh)\"\n  fi\nfi"
		idx := strings.LastIndex(body, "\nfi")
		if idx < 0 {
			return "", fmt.Errorf("%w: embedded dotfiles/zshrc.managed missing closing fi", ErrInvalidConfig)
		}
		body = body[:idx] + starshipSnippet + body[idx+len("\nfi"):]
	case PromptDefault, PromptNone:
	}
	return body + "\n", nil
}

// ManagedBlock builds the contract.ManagedBlock for mode, for the ~/.zshrc of a
// person.
func ManagedBlock(mode PromptMode) (contract.ManagedBlock, error) {
	return managedBlock(mode, historyNone)
}

func managedBlock(mode PromptMode, history historyLines) (contract.ManagedBlock, error) {
	body, err := renderBody(mode, history)
	if err != nil {
		return contract.ManagedBlock{}, err
	}
	return contract.ManagedBlock{
		ID:    BlockID,
		Begin: BlockBegin,
		End:   BlockEnd,
		Body:  body,
	}, nil
}

// onlyOurBlock reports whether content is nothing but the block of a ~/.zshrc that
// wskit makes, or the block of earlier versions, in any prompt mode: a ~/.zshrc
// that wskit made and nobody changed. A file with only the block for the ~/.zshrc
// of a person was empty before, and keeps that block.
func onlyOurBlock(content string) (bool, error) {
	body, found, err := ExtractManagedBlock(content)
	if err != nil || !found {
		return false, nil //nolint:nilerr // marks that Plan refuses are no file of wskit
	}
	whole := BlockBegin + "\n" + body + BlockEnd
	if content != whole && content != whole+"\n" {
		return false, nil
	}
	for _, mode := range []PromptMode{PromptDefault, PromptStarship, PromptNone} {
		for _, h := range []historyLines{historyOwn, historyEarlier} {
			own, err := renderBody(mode, h)
			if err != nil {
				return false, err
			}
			if body == own {
				return true, nil
			}
		}
	}
	return false, nil
}

// hasEarlierBlock reports whether content holds the block of earlier versions, which
// kept the history in ~/.zsh_history.desktop or one file for each operator.
func hasEarlierBlock(content string) (bool, error) {
	body, found, err := ExtractManagedBlock(content)
	if err != nil || !found {
		return false, nil //nolint:nilerr // marks that Plan refuses are no block of wskit
	}
	for _, mode := range []PromptMode{PromptDefault, PromptStarship, PromptNone} {
		earlier, err := renderBody(mode, historyEarlier)
		if err != nil {
			return false, err
		}
		if body == earlier {
			return true, nil
		}
	}
	return false, nil
}

// isKnownBody reports whether body is one that wskit writes or wrote, in any
// prompt mode.
func isKnownBody(body string) (bool, error) {
	for _, mode := range []PromptMode{PromptDefault, PromptStarship, PromptNone} {
		bodies, err := KnownBodies(mode)
		if err != nil {
			return false, err
		}
		if slices.Contains(bodies, body) {
			return true, nil
		}
	}
	return false, nil
}

// LoadPluginsFile reads embedded dotfiles/zsh_plugins.txt.
func LoadPluginsFile() ([]byte, error) {
	data, err := fs.ReadFile(wskit.DotfilesFS(), "dotfiles/zsh_plugins.txt")
	if err != nil {
		return nil, fmt.Errorf("read embedded dotfiles/zsh_plugins.txt: %w", err)
	}
	return data, nil
}

// ApplyManagedBlock computes the exact resulting .zshrc bytes when block is
// ensured in existing (matching internal/engine/block.go semantics).
func ApplyManagedBlock(existing string, b contract.ManagedBlock) (string, error) {
	body := b.Body
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	block := b.Begin + "\n" + body + b.End + "\n"
	lines := strings.SplitAfter(existing, "\n")
	idx := findMarkerLines(lines, b.ID)
	switch len(idx) {
	case 0:
		if existing != "" && !strings.HasSuffix(existing, "\n") {
			existing += "\n"
		}
		return existing + block, nil
	case 2:
		if strings.TrimRight(lines[idx[0]], "\r\n") != b.Begin || strings.TrimRight(lines[idx[1]], "\r\n") != b.End {
			return "", fmt.Errorf("%w: markers do not match %q / %q", ErrInvalidMarkers, b.Begin, b.End)
		}
		endLine := lines[idx[1]]
		if !strings.HasSuffix(endLine, "\n") {
			block = strings.TrimSuffix(block, "\n")
		}
		return strings.Join(lines[:idx[0]], "") + block + strings.Join(lines[idx[1]+1:], ""), nil
	default:
		return "", fmt.Errorf("%w: found %d marker lines for %s", ErrInvalidMarkers, len(idx), b.ID)
	}
}

// ExtractManagedBlock returns the body between BlockBegin and BlockEnd.
func ExtractManagedBlock(content string) (body string, found bool, err error) {
	lines := strings.SplitAfter(content, "\n")
	idx := findMarkerLines(lines, BlockID)
	switch len(idx) {
	case 0:
		return "", false, nil
	case 2:
		if strings.TrimRight(lines[idx[0]], "\r\n") != BlockBegin || strings.TrimRight(lines[idx[1]], "\r\n") != BlockEnd {
			return "", false, fmt.Errorf("%w: unexpected marker text", ErrInvalidMarkers)
		}
		return strings.Join(lines[idx[0]+1:idx[1]], ""), true, nil
	default:
		return "", false, fmt.Errorf("%w: found %d marker lines for %s", ErrInvalidMarkers, len(idx), BlockID)
	}
}

// HasAgentShellGuard reports whether blockBody contains the interactive +
// CLAUDECODE agent-shell guard (EPC-008 AC-2).
func HasAgentShellGuard(blockBody string) bool {
	return strings.Contains(blockBody, agentGuardCondition)
}

func findMarkerLines(lines []string, id contract.BlockID) []int {
	var idx []int
	word := string(id)
	for i, l := range lines {
		if slices.Contains(strings.Fields(l), word) {
			idx = append(idx, i)
		}
	}
	return idx
}
