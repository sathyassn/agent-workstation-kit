package agentplacement

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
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
)

type shellKind int

const (
	shellZsh shellKind = iota
	shellBash
)

// hookBodies are all bodies that a version of the kit wrote, the present one
// first. An undo and an update take back or replace each of them.
func hookBodies(kind shellKind, wrapper string) []string {
	bodies := []string{hookBody(kind, wrapper), firstHookBody(kind, wrapper), secondHookBody(kind, wrapper), thirdHookBody(kind, wrapper),
		fourthHookBody(kind, wrapper)}
	if kind == shellBash {
		bodies = append(bodies, fifthHookBody(kind, wrapper))
	}
	return bodies
}

// wroteBlock reports whether a version of the kit wrote block. The line break at
// the end does not count: the last line of a file can be without it.
func wroteBlock(block []byte, kind shellKind, wrapper string, created bool) bool {
	end := []byte("\n")
	return slices.ContainsFunc(hookBodies(kind, wrapper), func(body string) bool {
		return bytes.Equal(bytes.TrimSuffix(block, end), bytes.TrimSuffix(render(body, created), end))
	})
}

// firstHookBody is what versions up to 1.0.0-alpha.1 wrote. It did not try the
// wrapper. It never changes.
func firstHookBody(kind shellKind, wrapper string) string {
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

// HookInPlace reports whether a startup file of the account holds a hook block.
func HookInPlace(ctx context.Context, home string) bool {
	for _, name := range append([]string{".zprofile", ".zshrc", ".bashrc"}, bashLogins[:]...) {
		data, err := readFile(ctx, filepath.Join(home, name))
		if err != nil {
			continue
		}
		if r, err := findBlock(data); err == nil && r.present() {
			return true
		}
	}
	return false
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
// outside it after apply. The live block must still be the one apply wrote: the
// backup with one of bodies in it has the digest applied. whole says that every run
// found the file as the run before it had left it; only then, and only when the file
// is still as the last run left it, is backup the whole answer. Otherwise somebody
// wrote lines between two runs, and only the block goes: then the live block must be
// exactly one that the kit writes, a missing block stays missing, and a block of an
// earlier installation in backup does not come back.
func revertBlock(cur, backup []byte, bodies []string, applied contract.Digest, whole bool) ([]byte, error) {
	if whole && digest(cur) == applied {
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
	if !live.present() && (!prior.present() || !whole) {
		return cur, nil // somebody took the block out already
	}
	asApplied := false
	for _, body := range bodies {
		if !whole && bytes.Equal(render(body, live.created), cur[live.start:live.end]) {
			asApplied = true
			break
		}
		expected, err := editBlock(backup, body, live.present())
		if err != nil {
			return nil, err
		}
		want, err := findBlock(expected)
		if err != nil {
			return nil, err
		}
		if digest(expected) == applied && bytes.Equal(expected[want.start:want.end], cur[live.start:live.end]) {
			asApplied = true
			break
		}
	}
	if !asApplied {
		return nil, fmt.Errorf("%w: the agent-placement block differs from the receipt", ErrDrift)
	}
	saved := backup[prior.start:prior.end]
	switch {
	// In a broken chain only the block that is there now goes out; an earlier
	// block from before the first run does not come back.
	case live.present() && prior.present() && whole:
		return splice(cur, live, saved), nil
	case live.present():
		out := splice(cur, live, nil)
		if live.created && len(out) == 0 {
			return nil, nil
		}
		return out, nil
	default:
		return append(bytes.Clone(saved), cur...), nil
	}
}
