# Install the pinned Go `wskit`

[Documentation home](../README.md)

Use the setup user's ordinary terminal on Linux (x86-64 or ARM64) or Apple silicon macOS.
On macOS, use a native terminal session. The script needs `curl`, and
`sha256sum` on Linux or `shasum` on macOS. It needs no key.

Take `scripts/bootstrap.sh` from a trusted kit checkout. From that checkout,
preview the program and the installation path:

```sh
./scripts/bootstrap.sh
```

After approving the preview, download, check, install and run the pinned release:

```sh
./scripts/bootstrap.sh --apply
```

By default it runs `wskit --help` after the installation. To run another
command, add its arguments after `--apply`.

The script pins `v1.0.0-alpha.1`. GitHub builds the programs of that release
from its tag and publishes them with their checksums in `SHA256SUMS`. The script:

1. downloads `SHA256SUMS` and the program for this system over https;
2. compares the SHA-256 of the program with its entry in `SHA256SUMS`;
3. installs the program to `$HOME/.local/bin/wskit` only when both match.

It installs nothing when `SHA256SUMS` is missing, or has no entry or more than
one entry for the program. An entry is a 64-character lowercase SHA-256 and the
bare file name, with no leading `*` or folder.

**What the check covers:** it finds a damaged, incomplete or mixed-up download.
The checksums come from the same GitHub release as the program, so the check
does not protect against somebody who can change that release.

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
- The new program must match its checksum and run `wskit version` before the script
  changes anything. If it fails, the old program stays.
- A refused or stopped run leaves the home folder as it was. If the machine
  loses power or the script is killed, a folder named `.wskit.` with eight more
  characters can stay in `$HOME/.local/bin`. You can delete it. Run the script
  again; the old or the new program is in place, never a part of one.

To remove `wskit`, delete `wskit` and `.wskit-bootstrap` from
`$HOME/.local/bin`. This does not undo changes that `wskit` made.

## Next step

Continue the existing workstation setup using the [Ubuntu](day-zero-linux.md)
or [macOS](day-zero-macos.md) day-zero guide.
