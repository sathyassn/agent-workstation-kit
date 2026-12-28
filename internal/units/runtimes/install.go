package runtimes

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// InstallTimeout ends an install of mise that never ends by itself. Until then mise and
// the person decide: a slow network is no error.
const InstallTimeout = time.Hour

const (
	// flagLocked lets mise install only what the lock file names.
	flagLocked = "--locked"
	// defaultQuiet is how long an install may receive nothing before a person is told.
	defaultQuiet = 10 * time.Second
	// sourceTimeout bounds the look at the source after an install failed.
	sourceTimeout = 10 * time.Second
)

// Watch connects an apply to what happens around it. Every field can be left out.
type Watch struct {
	// Stopped returns a channel that closes when the program is asked to stop.
	// release gives the signals back, unless one has arrived: a second one must not
	// end the program while the engine puts the files back.
	Stopped func() (stop <-chan struct{}, release func())
	// Received is how many bytes the installs have on the disk.
	Received func() int64
	// Quiet replaces defaultQuiet.
	Quiet time.Duration
}

// Watching sets the watch of u and returns u.
func (u *Unit) Watching(w Watch) *Unit {
	u.watch, u.stopper = w, Stopper{Asked: w.Stopped}
	return u
}

// UndoNotes are the lines for the preview of the undo. The undo leaves all of it, also
// when it was there before the first apply.
func UndoNotes(string) ([]string, error) {
	return []string{"These stay: mise itself, the versions of Node.js that it installed, and the folder ~/" + filepath.Dir(MiseConfigRelPath) +
		". `mise prune` removes the versions that nothing uses."}, nil
}

// StartsPrograms reports whether an apply of p starts mise or its installer. Every
// change that is not a file is such a start.
func (u *Unit) StartsPrograms(p contract.Plan) bool {
	return slices.ContainsFunc(p.Changes, func(ch contract.Change) bool {
		return ch.Action != contract.ActionNone && !filepath.IsAbs(ch.Target)
	})
}

// install lets mise install what, one version of a tool, or with flagLocked all that
// the lock file names. Unlike a package manager, mise only fills its own folder, so a
// stop or the timeout may end it.
func (u *Unit) install(ctx context.Context, tx contract.Tx, b planBundle, what string) error {
	argv, dir := []string{b.miseBin, miseInstall, what}, filepath.Dir(b.configPath)
	if what == flagLocked {
		// Only this file counts, and mise starts outside the home folder. With
		// --locked mise refuses every tool that the lock file does not name, also an
		// installed one, and the part tools names more in conf.d.
		argv, dir = append([]string{envProgram, "MISE_GLOBAL_CONFIG_FILE=" + b.configPath}, argv...), "/"
	}
	quiet := u.watch.Quiet
	if quiet <= 0 {
		quiet = defaultQuiet
	}
	var silence atomic.Int64
	var watcher sync.WaitGroup
	done := make(chan struct{})
	if u.watch.Received != nil {
		watcher.Go(func() { u.noteSilence(tx, quiet, done, &silence) })
	}
	res, err := tx.Run(ctx, contract.Command{
		Argv:    argv,
		EnvKeys: []string{envKeyHome, envKeyPath},
		Dir:     dir,
		Timeout: InstallTimeout,
	})
	close(done)
	watcher.Wait()
	command := "mise install " + what
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", command, err)
	case res.ExitCode == 0:
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("%w: %s exited %d", ErrInstallFailed, command, res.ExitCode)
	}
	return u.installFailed(ctx, b, fmt.Errorf("%w: %s exited %d", ErrInstallFailed, command, res.ExitCode), time.Duration(silence.Load()), quiet)
}

// noteSilence tells a person once that it sees no progress, and keeps in silence for
// how long it has seen none at the end. mise can be at work without a change on the
// disk, so this is no proof that nothing arrives.
func (u *Unit) noteSilence(tx contract.Tx, quiet time.Duration, done <-chan struct{}, silence *atomic.Int64) {
	tick := time.NewTicker(quiet / 5)
	defer tick.Stop()
	size, since, told := u.watch.Received(), time.Now(), false
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		if now := u.watch.Received(); now != size {
			size, since = now, time.Now()
		}
		silent := time.Since(since)
		silence.Store(int64(silent))
		if silent >= quiet && !told {
			told = true
			tx.Emit(contract.Event{
				Kind: contract.EventWarning, Step: contract.StepApply,
				Text: fmt.Sprintf("wskit has seen no progress of mise for %s. The network can be slow or gone. mise goes on. Ctrl-C stops it, and wskit then puts the files back.", quiet),
			})
		}
	}
}

// installFailed names the network when there is a sign that it is the cause.
func (u *Unit) installFailed(ctx context.Context, b planBundle, err error, silence, quiet time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	for _, pin := range sortedPins(b.pins.Pins) {
		if sourceErr := u.host.VerifyPinAvailability(ctx, pin); sourceErr != nil {
			return fmt.Errorf("%w. The likely cause is the network, because the source of %s cannot be read now: %w", err, pin.Name, sourceErr)
		}
	}
	if silence >= quiet {
		return fmt.Errorf("%w. The network may be the cause, because wskit saw no progress of mise for the last %s", err, silence.Round(time.Second))
	}
	return err
}

// progressDirs are the folders, below the home folder, that grow while mise installs.
// mise 2026.12.7 keeps a running download in its cache: the first one on Linux, the
// second one on macOS. Earlier versions used the folder downloads. The install gets
// only HOME and PATH, so mise has no other place for them.
var progressDirs = []string{
	".cache/mise/invocation-downloads",
	"Library/Caches/mise/invocation-downloads",
	".local/share/mise/downloads",
	".local/share/mise/installs",
}

// ReceivedBytes is the size of what mise downloaded and installed for the account.
// It changes while an install makes progress. What cannot be read counts as nothing.
func (h *OSHost) ReceivedBytes() int64 {
	var total int64
	for _, dir := range progressDirs {
		_ = filepath.WalkDir(filepath.Join(h.homeDir, dir), func(_ string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil //nolint:nilerr // files come and go while mise works
			}
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
			return nil
		})
	}
	return total
}
