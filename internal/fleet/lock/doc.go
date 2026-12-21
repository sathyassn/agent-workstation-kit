// Package lock moves a private fleet's kit pin, kit.lock, only to a verified
// release.
//
// A release folder that already holds the release files is checked in the
// order the release guide (docs/maintenance/releasing.md) documents:
//
//  1. SHA256SUMS.sig must verify over SHA256SUMS with ssh-keygen -Y verify,
//     identity wskit-release and namespace wskit-release-v<version>, against
//     the signer the fleet pins in policy/allowed_signers;
//  2. only then is SHA256SUMS parsed, strictly, and the named binary's sha256
//     must match its line.
//
// The trusted signer comes only from the fleet. Nothing in the release folder
// other than SHA256SUMS, SHA256SUMS.sig and the named binary is read, so a key
// or signer file shipped with the release is ignored.
//
// Versions move only forward (see CheckMove), and an injected SupportCheck can
// refuse a version. Planner.Plan runs every check and changes nothing;
// Planner.Apply checks that nothing changed since the plan and then writes
// kit.lock atomically. Any refusal writes nothing.
//
// The download and the wskit fleet lock command are not part of this package.
package lock
