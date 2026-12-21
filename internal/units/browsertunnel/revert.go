package browsertunnel

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Revert restores the receipt's earlier host entries and managed blocks.
// Later edits outside the marked regions are carried into the restored files.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if r.Unit != u.ID() || r.Outcome != contract.OutcomeVerified || r.RunID == "" {
		return fmt.Errorf("%w: revert requires a verified browser-tunnel receipt", ErrConfig)
	}
	files, ok := tx.(contract.FileTx)
	if !ok {
		return ErrTx
	}
	var edits []fileEdit
	for _, ch := range slices.Backward(r.Changes) {
		var block managedBlock
		switch ch.Target {
		case u.hostFile:
		case u.sshConfig:
			block = includeBlock()
		case u.zshenv:
			if u.os != linuxOS {
				return fmt.Errorf("%w: the hook can only be reverted on Linux", ErrConfig)
			}
			block = hookBlock()
		default:
			// The engine can record a dropped protected xattr on a managed file.
			const xattrSeparator = "#xattr:"
			if sep := strings.LastIndex(ch.Target, xattrSeparator); sep >= 0 {
				path, attr := ch.Target[:sep], ch.Target[sep+len(xattrSeparator):]
				if attr != "" && !strings.ContainsRune(attr, '/') &&
					(path == u.hostFile || path == u.sshConfig || (path == u.zshenv && u.os == linuxOS)) {
					continue
				}
			}
			return fmt.Errorf("%w: receipt has an unknown file %q", ErrConfig, ch.Target)
		}
		backup, err := files.ReadBackup(ctx, r.RunID, ch.Target)
		if err != nil {
			return fmt.Errorf("revert %q: %w", ch.Target, err)
		}
		if digest(backup) != ch.Before {
			return fmt.Errorf("%w: backup for %q differs from the receipt", ErrDrift, ch.Target)
		}
		edit, err := planEdit(ctx, ch.Target, func(cur []byte) ([]byte, error) {
			if digest(cur) == ch.After {
				return backup, nil
			}
			if block.name == "" {
				return nil, fmt.Errorf("%w: managed SSH host file differs from the receipt", ErrDrift)
			}
			return block.revert(cur, backup, ch.After)
		})
		if err != nil {
			return err
		}
		edits = append(edits, edit)
	}
	return applyEdits(ctx, tx, edits)
}

func (b managedBlock) revert(cur, backup []byte, applied contract.Digest) ([]byte, error) {
	prior, err := b.find(backup)
	if err != nil {
		return nil, err
	}
	live, err := b.find(cur)
	if err != nil {
		return nil, err
	}
	// Recover the applied region from the before image and the recorded after
	// digest. Compare regions so foreign edits after apply can survive undo.
	expected, err := b.edit(backup, live.present())
	if err != nil {
		return nil, err
	}
	want, err := b.find(expected)
	if err != nil {
		return nil, err
	}
	if digest(expected) != applied || !bytes.Equal(want.content(expected), live.content(cur)) {
		return nil, fmt.Errorf("%w: %s block differs from the receipt", ErrDrift, b.name)
	}
	if prior.present() && b.top && prior.start != 0 {
		return nil, fmt.Errorf("%w: the former %s position is ambiguous", ErrDrift, b.name)
	}
	if prior.present() && !live.present() {
		if !b.top && prior.end != len(backup) {
			return nil, fmt.Errorf("%w: the former %s position is ambiguous", ErrDrift, b.name)
		}
		// Apply removed the block. Restore its original body and adapt the
		// separator to the current end of the foreign file.
		saved := prior.content(backup)
		_, savedBody, _ := bytes.Cut(bytes.TrimPrefix(saved, []byte("\n")), []byte("\n"))
		if b.top {
			top := append([]byte(b.begin()+"\n"), savedBody...)
			if len(cur) > 0 && top[len(top)-1] != '\n' {
				top = append(top, '\n')
			}
			return append(top, cur...), nil
		}
		marker := b.begin()
		if len(cur) > 0 && cur[len(cur)-1] != '\n' {
			marker = "\n" + marker + joinedLine
		}
		return append(append(slices.Clone(cur), []byte(marker+"\n")...), savedBody...), nil
	}
	if !prior.present() {
		return live.remove(cur), nil
	}
	saved := prior.content(backup)
	if live.end < len(cur) && saved[len(saved)-1] != '\n' {
		saved = append(slices.Clone(saved), '\n')
	}
	return live.replace(cur, saved), nil
}
