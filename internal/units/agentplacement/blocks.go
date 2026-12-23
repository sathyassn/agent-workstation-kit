package agentplacement

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The shell hook is one marked block at the top of each shell startup file,
// so it runs before the rest of the file: nothing in the person's own lines
// (a tmux auto-start, a slow prompt framework) runs outside the ceiling first
// or twice. Everything outside the markers stays byte-identical.

const (
	blockBegin   = "# BEGIN wskit agent-placement"
	blockEnd     = "# END wskit agent-placement"
	createdBlock = " (created file)"
	// guardVar keeps a placed shell from placing itself again.
	guardVar = "WSKIT_AGENT_PLACED"
)

type shellKind int

const (
	shellZsh shellKind = iota
	shellBash
)

// hookBody is the block body for one shell. Both run only in an interactive
// shell, never when the guard is set, and skip the re-exec when the shell is
// already inside the ceiling. Login shells re-exec as login shells. The bash
// body stays POSIX so .profile still parses under sh, which skips it.
func hookBody(kind shellKind, wrapper string) string {
	w := shellQuote(wrapper)
	head := "# Starts interactive shells inside the agent-work ceiling.\n" +
		"# Revert the agent-placement unit to remove this block.\n"
	if kind == shellZsh {
		return head +
			"if [[ -o interactive && -z ${" + guardVar + ":-} && -x " + w + " ]]; then\n" +
			"  if " + w + " --inside; then\n" +
			"    export " + guardVar + "=1\n" +
			"  else\n" +
			"    _wskit_zsh=${ZSH_ARGZERO#-}\n" +
			"    [[ $_wskit_zsh == /* ]] || _wskit_zsh=${commands[$_wskit_zsh]:-zsh}\n" +
			"    if [[ -o login ]]; then\n" +
			"      exec " + w + " \"$_wskit_zsh\" -il\n" +
			"    fi\n" +
			"    exec " + w + " \"$_wskit_zsh\" -i\n" +
			"  fi\n" +
			"fi\n"
	}
	// GNU bash invoked as sh (such as macOS /bin/sh) sets BASH_VERSION and
	// does not enter POSIX mode until after reading .profile, so skip when
	// invoked as sh or already in POSIX mode.
	return head +
		"if [ -n \"${BASH_VERSION:-}\" ] && [ -z \"${POSIXLY_CORRECT+x}\" ] && [ -z \"${" + guardVar + ":-}\" ] && [ -x " + w + " ]; then\n" +
		"  case ${0#-} in\n" +
		"    sh|*/sh) ;;\n" +
		"    *)\n" +
		"      case $- in\n" +
		"        *i*)\n" +
		"          if ! shopt -qo posix 2>/dev/null; then\n" +
		"            if " + w + " --inside; then\n" +
		"              " + guardVar + "=1; export " + guardVar + "\n" +
		"            else\n" +
		// $BASH names the passwd shell for a login shell started as -bash,
		// so the running shell is found from $0.
		"              _wskit_bash=${0#-}\n" +
		"              case $_wskit_bash in\n" +
		"                /*) ;;\n" +
		"                *) _wskit_bash=$(command -v -- \"$_wskit_bash\" 2>/dev/null) ;;\n" +
		"              esac\n" +
		"              case $_wskit_bash in /*) ;; *) _wskit_bash=$BASH ;; esac\n" +
		"              if shopt -q login_shell; then\n" +
		"                exec " + w + " \"$_wskit_bash\" -il\n" +
		"              fi\n" +
		"              exec " + w + " \"$_wskit_bash\" -i\n" +
		"            fi\n" +
		"          fi\n" +
		"          ;;\n" +
		"      esac\n" +
		"      ;;\n" +
		"  esac\n" +
		"fi\n"
}

type region struct {
	start, end int
	created    bool
}

func (r region) present() bool { return r.end > r.start }

// findBlock locates the hook block. Duplicate or unmatched markers are
// refused rather than guessed at.
func findBlock(data []byte) (region, error) {
	var r region
	start, created := -1, false
	for offset := 0; offset < len(data); {
		line, _, found := bytes.Cut(data[offset:], []byte("\n"))
		next := offset + len(line)
		if found {
			next++
		}
		switch strings.TrimSuffix(string(line), "\r") {
		case blockBegin, blockBegin + createdBlock:
			if start >= 0 || r.present() {
				return region{}, fmt.Errorf("%w: duplicate agent-placement marker", ErrConfig)
			}
			start, created = offset, strings.HasSuffix(string(line), createdBlock)
		case blockEnd:
			if start < 0 {
				return region{}, fmt.Errorf("%w: unmatched agent-placement end marker", ErrConfig)
			}
			r, start = region{start: start, end: next, created: created}, -1
		}
		offset = next
	}
	if start >= 0 {
		return region{}, fmt.Errorf("%w: unmatched agent-placement begin marker", ErrConfig)
	}
	return r, nil
}

func splice(data []byte, r region, block []byte) []byte {
	out := make([]byte, 0, len(data)-(r.end-r.start)+len(block))
	out = append(out, data[:r.start]...)
	out = append(out, block...)
	return append(out, data[r.end:]...)
}

func render(body string, created bool) []byte {
	marker := blockBegin
	if created {
		marker += createdBlock
	}
	return []byte(marker + "\n" + body + blockEnd + "\n")
}

// editBlock puts the block at the top of data, or removes it. A file the kit
// created is removed again when only the block was in it.
func editBlock(data []byte, body string, enable bool) ([]byte, error) {
	r, err := findBlock(data)
	if err != nil {
		return nil, err
	}
	if !enable {
		if !r.present() {
			return data, nil
		}
		out := splice(data, r, nil)
		if r.created && len(out) == 0 {
			return nil, nil
		}
		return out, nil
	}
	if r.present() {
		return splice(data, r, render(body, r.created)), nil
	}
	return append(render(body, data == nil), data...), nil
}

// revertBlock restores the block as it was in backup while keeping edits made
// outside it after apply. The live block must still be the one apply wrote.
func revertBlock(cur, backup []byte, body string, applied contract.Digest) ([]byte, error) {
	if digest(cur) == applied {
		return backup, nil
	}
	prior, err := findBlock(backup)
	if err != nil {
		return nil, err
	}
	live, err := findBlock(cur)
	if err != nil {
		return nil, err
	}
	expected, err := editBlock(backup, body, live.present())
	if err != nil {
		return nil, err
	}
	want, err := findBlock(expected)
	if err != nil {
		return nil, err
	}
	if digest(expected) != applied || !bytes.Equal(expected[want.start:want.end], cur[live.start:live.end]) {
		return nil, fmt.Errorf("%w: the agent-placement block differs from the receipt", ErrDrift)
	}
	saved := backup[prior.start:prior.end]
	switch {
	case live.present() && prior.present():
		return splice(cur, live, saved), nil
	case live.present():
		out := splice(cur, live, nil)
		if live.created && len(out) == 0 {
			return nil, nil
		}
		return out, nil
	case prior.present():
		return append(bytes.Clone(saved), cur...), nil
	default:
		return cur, nil
	}
}
