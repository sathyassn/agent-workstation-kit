package lock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path/filepath"
)

// SupportCheck answers whether a kit version supports this platform. A
// non-nil error refuses the move and is its reason.
type SupportCheck func(version string) error

// Planner plans and applies a verified kit pin move.
type Planner struct {
	// Verifier checks the release signature. It is required.
	Verifier SignatureVerifier
	// Supported refuses a version this platform cannot run. Nil allows every
	// version.
	Supported SupportCheck

	// trace, when set, is told each step as it starts. Tests use it to prove
	// the order of the checks.
	trace func(step string)
	// beforeRename, when set, runs after the temporary kit.lock is written
	// and synced and before it is renamed into place. Tests use it to inject
	// a write failure.
	beforeRename func(tmpPath string) error
	// failWrite, when set, runs before each step of the kit.lock write, named
	// by the write* constants, and a non-nil result fails that step in its
	// place. Tests use it to inject a failure at each step, the folder sync
	// after the rename included.
	failWrite func(step string) error
}

// Request names the move to plan.
type Request struct {
	// FleetRoot is the private fleet checkout holding kit.lock and
	// policy/allowed_signers.
	FleetRoot string
	// ReleaseDir is a local folder that already holds SHA256SUMS,
	// SHA256SUMS.sig and the binary.
	ReleaseDir string
	// Version is the target version without the v prefix, such as
	// 1.0.0-alpha.2.
	Version string
	// Binary is the release binary to check, one of ReleaseBinaries.
	Binary string
}

// Plan is what Apply would change, after every check passed. Only Plan makes
// one; Apply refuses any other.
type Plan struct {
	FleetRoot    string
	ReleaseDir   string
	Binary       string
	From         string
	To           string
	BinarySHA256 string

	// checked is the copy of the fields above that Apply trusts.
	checked  planFields
	inputs   []inputDigest
	lockMode fs.FileMode
}

type planFields struct {
	fleetRoot, releaseDir, binary, from, to, binarySHA256 string
}

// inputDigest is one file the plan read, and its sha256 at plan time. When
// fleetRel is set, Apply rechecks it relative to the locked fleet root
// descriptor instead of re-resolving the fleet root pathname.
type inputDigest struct {
	path     string
	fleetRel string
	sum      [sha256.Size]byte
}

// Steps the planner traces, in the order it runs them.
const (
	stepReadLock        = "read-lock"
	stepCheckMove       = "check-move"
	stepCheckSupport    = "check-support"
	stepReadSigner      = "read-signer"
	stepReadRelease     = "read-release"
	stepVerify          = "verify-signature"
	stepParseSums       = "parse-sums"
	stepHashBinary      = "hash-binary"
	stepTakeMoveLock    = "take-move-lock"
	stepCheckUnchanged  = "check-unchanged"
	stepWriteLock       = "write-lock"
	stepReleaseMoveLock = "release-move-lock"
)

// Steps of the kit.lock write, in order. Every step before writeSyncFolder
// leaves kit.lock as it was when it fails.
const (
	writeTemp       = "write-temp"
	writeChmodTemp  = "chmod-temp"
	writeSyncTemp   = "sync-temp"
	writeCloseTemp  = "close-temp"
	writeRename     = "rename"
	writeSyncFolder = "sync-folder"
)

// doWrite runs one step of the kit.lock write, unless the failWrite seam
// fails it first.
func (p *Planner) doWrite(step string, run func() error) error {
	if p.failWrite != nil {
		if err := p.failWrite(step); err != nil {
			return err
		}
	}
	return run()
}

func (p *Planner) step(name string) {
	if p.trace != nil {
		p.trace(name)
	}
}

// Plan runs every check for moving req.FleetRoot's kit.lock to req.Version
// and returns what would change. It writes nothing. The signature is verified
// over the SHA256SUMS bytes before those bytes are parsed; the bytes are read
// once, so the file verified is the file parsed.
func (p *Planner) Plan(ctx context.Context, req Request) (*Plan, error) {
	if err := p.checkRequest(req); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}

	p.step(stepReadLock)
	lockPath := filepath.Join(req.FleetRoot, LockFileName)
	lockData, lockInfo, err := readRegular(lockPath, maxLockBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLockInvalid, err)
	}
	from, err := parseLock(lockData)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", lockPath, err)
	}

	p.step(stepCheckMove)
	if err := CheckMove(from, req.Version); err != nil {
		return nil, err
	}
	if _, err := lockLine(req.Version); err != nil {
		return nil, err
	}
	p.step(stepCheckSupport)
	if p.Supported != nil {
		if err := p.Supported(req.Version); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrUnsupported, req.Version, err)
		}
	}

	p.step(stepReadSigner)
	signersPath := filepath.Join(req.FleetRoot, filepath.FromSlash(SignersPath))
	signers, _, err := readRegular(signersPath, maxSignerBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSignerFile, err)
	}
	if err := checkSigners(signers); err != nil {
		return nil, fmt.Errorf("%s: %w", signersPath, err)
	}

	p.step(stepReadRelease)
	sigPath := filepath.Join(req.ReleaseDir, SignatureFileName)
	sig, _, err := readRegular(sigPath, maxSignatureBytes)
	if err != nil {
		return nil, fmt.Errorf("release signature: %w", err)
	}
	sumsPath := filepath.Join(req.ReleaseDir, SumsFileName)
	sums, _, err := readRegular(sumsPath, maxSumsBytes)
	if err != nil {
		return nil, fmt.Errorf("release checksums: %w", err)
	}

	p.step(stepVerify)
	tag := "v" + req.Version
	verifyErr := p.Verifier.Verify(ctx, VerifyRequest{
		AllowedSigners: signers,
		Identity:       SignerIdentity,
		Namespace:      NamespacePrefix + tag,
		Signature:      sig,
		Message:        sums,
	})
	if verifyErr != nil {
		return nil, fmt.Errorf("%w: %s for %s: %w", ErrSignature, SumsFileName, tag, verifyErr)
	}

	p.step(stepParseSums)
	listed, err := parseSums(sums)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sumsPath, err)
	}
	want, ok := listed[req.Binary]
	if !ok {
		return nil, fmt.Errorf("%w: %s does not list %s", ErrChecksums, sumsPath, req.Binary)
	}

	p.step(stepHashBinary)
	binPath := filepath.Join(req.ReleaseDir, req.Binary)
	got, err := hashRegular(binPath)
	if err != nil {
		return nil, fmt.Errorf("release binary: %w", err)
	}
	if got != want {
		return nil, fmt.Errorf("%w: %s has sha256 %x, SHA256SUMS lists %x", ErrChecksumMismatch, binPath, got, want)
	}

	fields := planFields{
		fleetRoot:    req.FleetRoot,
		releaseDir:   req.ReleaseDir,
		binary:       req.Binary,
		from:         from,
		to:           req.Version,
		binarySHA256: hex.EncodeToString(got[:]),
	}
	return &Plan{
		FleetRoot:    fields.fleetRoot,
		ReleaseDir:   fields.releaseDir,
		Binary:       fields.binary,
		From:         fields.from,
		To:           fields.to,
		BinarySHA256: fields.binarySHA256,
		checked:      fields,
		inputs: []inputDigest{
			{path: lockPath, fleetRel: LockFileName, sum: sha256.Sum256(lockData)},
			{path: signersPath, fleetRel: SignersPath, sum: sha256.Sum256(signers)},
			{path: sigPath, sum: sha256.Sum256(sig)},
			{path: sumsPath, sum: sha256.Sum256(sums)},
			{path: binPath, sum: got},
		},
		lockMode: lockInfo.Mode().Perm(),
	}, nil
}

func (p *Planner) checkRequest(req Request) error {
	switch {
	case p.Verifier == nil:
		return fmt.Errorf("%w: no signature verifier", ErrInvalidRequest)
	case req.FleetRoot == "":
		return fmt.Errorf("%w: no fleet root", ErrInvalidRequest)
	case req.ReleaseDir == "":
		return fmt.Errorf("%w: no release folder", ErrInvalidRequest)
	case !isReleaseBinary(req.Binary):
		return fmt.Errorf("%w: %q is not a release binary", ErrInvalidRequest, req.Binary)
	}
	return nil
}

// Apply writes plan.To to kit.lock. It first takes the fleet root's move
// lock, then checks that kit.lock (its content and its permissions), the
// signer file and every release file the plan read are unchanged, then writes
// atomically: a temporary file in the fleet root, fsync, rename over kit.lock,
// and fsync of the folder. It releases the move lock on return.
//
// Apply does not wait for the move lock. While another Apply on this machine
// holds it, Apply fails with ErrMoveInProgress and writes nothing. A fleet
// root that is a link or not a folder fails with ErrInvalidRequest.
//
// A non-nil error has one of two outcomes:
//   - It does not match ErrNotDurable: Apply refused or failed at or before
//     the rename. kit.lock is as it was and the temporary file is removed.
//   - It matches ErrNotDurable: the rename succeeded, so kit.lock holds
//     plan.To, but the folder sync failed and the change may not survive a
//     crash. Read shows the new version; do not apply the plan again.
func (p *Planner) Apply(ctx context.Context, plan *Plan) error {
	if plan == nil || len(plan.inputs) == 0 {
		return fmt.Errorf("%w: the plan was not made by Plan", ErrInvalidRequest)
	}
	c := plan.checked
	if plan.FleetRoot != c.fleetRoot || plan.ReleaseDir != c.releaseDir || plan.Binary != c.binary ||
		plan.From != c.from || plan.To != c.to || plan.BinarySHA256 != c.binarySHA256 {
		return fmt.Errorf("%w: the plan was edited after Plan", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply: %w", err)
	}

	p.step(stepTakeMoveLock)
	ml, err := takeMoveLock(c.fleetRoot)
	if err != nil {
		return err
	}
	// Deferred calls run last-in first-out: the release step is traced while
	// the lock is still held, and the release runs even if the trace panics.
	defer ml.release()
	defer p.step(stepReleaseMoveLock)

	p.step(stepCheckUnchanged)
	if err := ml.verifyPath(); err != nil {
		return err
	}
	for _, in := range plan.inputs {
		var sum [sha256.Size]byte
		var perm fs.FileMode
		if in.fleetRel != "" {
			sum, perm, err = ml.hashRegular(in.fleetRel)
		} else {
			sum, err = hashRegular(in.path)
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrChangedSincePlan, err)
		}
		if sum != in.sum {
			return fmt.Errorf("%w: %s", ErrChangedSincePlan, in.path)
		}
		// The write gives the new kit.lock the mode Plan saw, so a mode
		// change since then would be undone without notice.
		if in.fleetRel == LockFileName && perm != plan.lockMode {
			return fmt.Errorf("%w: %s mode is %v, was %v", ErrChangedSincePlan, in.path, perm, plan.lockMode)
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	line, err := lockLine(c.to)
	if err != nil {
		return err
	}

	p.step(stepWriteLock)
	return p.writeLock(ml, line, plan.lockMode)
}

// writeLock replaces kit.lock in the locked fleet root with content atomically.
func (p *Planner) writeLock(ml *moveLock, content string, mode fs.FileMode) error {
	tmp, tmpName, err := ml.createTemp("." + LockFileName + ".tmp-")
	if err != nil {
		return fmt.Errorf("write %s: %w", LockFileName, err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = tmp.Close()
			_ = ml.unlink(tmpName)
		}
	}()

	if err := p.doWrite(writeTemp, func() error {
		if _, err := tmp.WriteString(content); err != nil {
			return fmt.Errorf("write %s: %w", tmpPath, err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := p.doWrite(writeChmodTemp, func() error { return tmp.Chmod(mode) }); err != nil {
		return fmt.Errorf("set mode on %s: %w", tmpPath, err)
	}
	if err := p.doWrite(writeSyncTemp, tmp.Sync); err != nil {
		return fmt.Errorf("sync %s: %w", tmpPath, err)
	}
	if err := p.doWrite(writeCloseTemp, tmp.Close); err != nil {
		return fmt.Errorf("close %s: %w", tmpPath, err)
	}
	if p.beforeRename != nil {
		if err := p.beforeRename(tmpPath); err != nil {
			return fmt.Errorf("write %s: %w", LockFileName, err)
		}
	}
	if err := ml.verifyPath(); err != nil {
		return err
	}
	if err := p.doWrite(writeRename, func() error {
		return ml.rename(tmpName, LockFileName)
	}); err != nil {
		return fmt.Errorf("replace %s: %w", LockFileName, err)
	}
	renamed = true
	if err := p.doWrite(writeSyncFolder, ml.sync); err != nil {
		return fmt.Errorf("%w: %s holds %q: %w", ErrNotDurable, filepath.Join(ml.dir, LockFileName), content, err)
	}
	return nil
}
