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
3. runs `wskit version` from the download and compares the answer with the pinned tag;
4. installs the program to `$HOME/.local/bin/wskit` only when both match;
5. checks that this path is then a regular file with the same SHA-256. If not, it
   stops with an error that says what is there.

It installs nothing when `SHA256SUMS` is missing, or has no entry or more than
one entry for the program. The whole row must be a 64-character lowercase
SHA-256, two spaces and the bare file name, with nothing before or after them.
The script checks only this row, so it accepts a `SHA256SUMS` that is cut off
after it.

**What the checks cover:** they find a damaged, incomplete or mixed-up download.
The checksums come from the same GitHub release as the program, so the checks
do not protect against somebody who can change that release.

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
  which lists the SHA-256 and the tag of each one. It adds the new program just
  before it puts it in place. Without that file it treats an existing `wskit` as
  somebody else's.
- To let the script install over a file it kept, move that file away first.
- The new program must match its checksum and report the pinned version before the
  script changes `wskit` or its list. If it fails, the old program stays.
- Only one run at a time can change the files. While it does, the folder
  `$HOME/.local/bin/.wskit-bootstrap.lock` exists. A second run downloads and
  checks its files first. If it then finds that folder, it stops, names it and
  does not wait. Run it again when the first one has finished.

## After a run that did not finish

| What happened | What it can leave in `$HOME/.local/bin` | What to do |
|---|---|---|
| The script refused before it changed its list | Nothing new | Follow its message |
| It could not put the program in place, or found something else there afterwards | What was there, or what somebody else put there. The list can already name the new program. If a folder is there, the program was moved into it under a random name, so no other file in it is replaced unless one has exactly that name. The script takes the program out again, or the message names its path. | Move away what the message names, then run the script again |
| You stopped it, for example with Ctrl-C | The old program (or none, if there was none) or the new one. The list can already name the new program while the old one is still there. | Run the script again |
| It was killed | The same, and also `.wskit-bootstrap.lock` and a folder named `.wskit.` with eight more characters | Make sure that no other run is active, delete both folders, then run the script again |

After a power cut or a system crash, the script cannot promise the state of these
files. Delete the two folders if they are there and run the script again. If it
says that it did not install `wskit`, move `wskit` away and run it once more.

To remove `wskit`, delete `wskit` and `.wskit-bootstrap` from
`$HOME/.local/bin`. This does not undo changes that `wskit` made.

## Next step

Continue the existing workstation setup using the [Ubuntu](day-zero-linux.md)
or [macOS](day-zero-macos.md) day-zero guide.
