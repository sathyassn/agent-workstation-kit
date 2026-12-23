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
The default invocation runs `wskit --help`. To run another command, add its
arguments after the key path.

## Install a newer version

Take the `scripts/bootstrap.sh` of the newer kit release and run it in the same
way. What it does depends on the file at `$HOME/.local/bin/wskit`:

| File there | What the script does |
|---|---|
| None | Installs the program |
| The same program | Changes nothing and runs it |
| An older version that this script installed | Replaces it in one step |
| A newer version that this script installed | Keeps it and stops |
| A file that somebody else put there or changed, a link or a folder | Keeps it and stops |

- The script knows its own programs from `$HOME/.local/bin/.wskit-bootstrap`,
  which lists the SHA-256 and the tag of each one it installed. Without that
  file it treats an existing `wskit` as somebody else's.
- To let the script install over a file it kept, move that file away first.
- The new program must verify and must run `wskit version` before the script
  changes anything. If it fails, the old program stays.
- A refused or stopped run leaves the home folder as it was. If the machine
  loses power or the script is killed, a folder named `.wskit.` with eight more
  characters can stay in `$HOME/.local/bin`. You can delete it. Run the script
  again; the old or the new program is in place, never a part of one.

To remove `wskit`, first undo its changes with `wskit revert --to baseline`,
then delete `wskit` and `.wskit-bootstrap` from `$HOME/.local/bin`.

## Next step

Continue the existing workstation setup using the [Ubuntu](day-zero-linux.md)
or [macOS](day-zero-macos.md) day-zero guide.
