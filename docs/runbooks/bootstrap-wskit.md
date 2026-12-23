# Install the pinned Go `wskit`

[Documentation home](../README.md)

Use the setup user's ordinary terminal on Linux (x86-64 or ARM64) or Apple silicon macOS.
On macOS, use a native terminal session. The script needs `curl`, an OpenSSH
`ssh-keygen` with signature verification, and `sha256sum` on Linux or `shasum` on macOS.

Take `scripts/bootstrap.sh` from a trusted kit checkout. Get the owner's
OpenSSH public release key through a trusted channel independent of the release
downloads and save it as `release-key.pub`.

From the kit checkout, preview the target and installation path:

```sh
./scripts/bootstrap.sh
```

After approving the preview, verify, install and run the pinned release:

```sh
./scripts/bootstrap.sh --apply ./release-key.pub
```

The script pins `v1.0.0-alpha.1`. It needs that release's published binaries,
`SHA256SUMS` and `SHA256SUMS.sig`. `SHA256SUMS` must use text-mode SHA-256
format with a single 64-character lowercase hex digest per bare asset filename
(no leading `*` or directory prefix), and `SHA256SUMS.sig` must be an OpenSSH
signature created under the `wskit-release-<tag>` namespace
(`wskit-release-v1.0.0-alpha.1` for the pinned release). The script verifies
that signature and the selected binary's SHA-256 before installing to
`$HOME/.local/bin/wskit`.
If that path already exists, the script proceeds only when it is a regular
executable with the same contents as the verified download.
The default invocation runs `wskit --help`. To run another command, add its
arguments after the key path.

Continue the existing workstation setup using the [Ubuntu](day-zero-linux.md)
or [macOS](day-zero-macos.md) day-zero guide.
