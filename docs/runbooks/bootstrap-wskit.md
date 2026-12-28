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

The terminal you have open may not find `wskit` yet, because
`$HOME/.local/bin` is not in its `PATH`. Then the script says so at the end and
shows the command for that terminal, with the full path of your home folder:

```sh
export PATH="$HOME/.local/bin:$PATH"
```

On Ubuntu the standard `~/.profile` adds the folder at the next login, because it
exists then. If a new terminal does not find `wskit` either, add the line to
`~/.profile` (bash) or `~/.zprofile` (zsh). The exit status of the script is the
one of the `wskit` command that it ran.

The script pins `v1.0.0-rc.1`. GitHub builds the programs of that release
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

## Install it for administrator steps

The [parts for the whole machine](../parts.md), such as
[`baseline`](../units/baseline.md), run as root. As root, `wskit` runs only from
`/opt/agent-workstation-kit/bin/wskit`. Neither `wskit` nor `bootstrap.sh` puts
the program there, replaces it or removes it. An administrator does that with the
system commands below. It needs a version newer than `1.0.0-alpha.1`, which does not
have these parts.

| Path | Owner | Mode |
|---|---|---|
| `/opt/agent-workstation-kit` and its folder `bin` | root | `0755` |
| `/opt/agent-workstation-kit/bin/wskit` | root | `0755` |

`wskit` checks this each time it runs as root, also for `/` and `/opt`. Each of
them must belong to root and must not be writable by group or others. None may be a
link, and on a Mac none may have an access control list (ACL).

**If this machine also gets the setup scripts in `/opt/agent-workstation-kit`,**
stage those first ([Ubuntu](day-zero-linux.md), [macOS](stage-approved-macos-snapshots.md)).
Those steps stop if the folder already exists.

### Put it in place

1. Install the program for the setup user, as described above. In the commands
   below, replace `SOURCE` with its full path. It ends in `/.local/bin/wskit`.
2. Show the checksums of the release. Replace `TAG` with the tag that
   `./scripts/bootstrap.sh` shows in its preview, from your trusted checkout:

   ```sh
   curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
     https://github.com/sathyassn/agent-workstation-kit/releases/download/TAG/SHA256SUMS
   ```

   `SHA256` below is the value in the row of your system: `wskit-linux-amd64`,
   `wskit-linux-arm64` or `wskit-darwin-arm64`. Take it from this list and not
   from a file of the setup user, because that account can change its own files.
3. Copy the program under a temporary name, and compare the copy.

   On Ubuntu:

   ```sh
   sudo install -d -o root -g root -m 0755 /opt/agent-workstation-kit /opt/agent-workstation-kit/bin
   sudo install -o root -g root -m 0755 SOURCE /opt/agent-workstation-kit/bin/wskit.new
   printf '%s  %s\n' SHA256 /opt/agent-workstation-kit/bin/wskit.new | sha256sum --check --strict -
   ```

   On a Mac:

   ```sh
   sudo install -d -o root -g wheel -m 0755 /opt/agent-workstation-kit /opt/agent-workstation-kit/bin
   sudo install -o root -g wheel -m 0755 SOURCE /opt/agent-workstation-kit/bin/wskit.new
   printf '%s  %s\n' SHA256 /opt/agent-workstation-kit/bin/wskit.new | shasum -a 256 --check --strict -
   ```

   Go on only if the last command prints `OK`. Otherwise delete the copy with
   `sudo rm /opt/agent-workstation-kit/bin/wskit.new` and stop.
4. Give the copy its final name:

   ```sh
   sudo mv -f /opt/agent-workstation-kit/bin/wskit.new /opt/agent-workstation-kit/bin/wskit
   ```

### Check the result

```sh
ls -ld / /opt /opt/agent-workstation-kit /opt/agent-workstation-kit/bin /opt/agent-workstation-kit/bin/wskit
sudo /opt/agent-workstation-kit/bin/wskit version
```

- The first command must show `root` as the owner of every line, and a `w` only
  for the owner. On a Mac, use `ls -lde`: it also shows access control lists, and
  there must be none.
- The second command must print the tag. `wskit` checks the owner and the mode
  before it does anything as root. If they are wrong, it changes nothing, names
  the path and exits with status 5.

### Replace it or take it away

- **At an update:** install the newer version for the setup user, then do steps 2
  to 4 and the check again. The last step replaces the old program at once. These
  commands do not compare versions, so check the tag. Changes that `wskit` made,
  and its record of them, are in other folders and stay.
- **To take it away:** undo [`power`](../units/power.md#undo) first and then
  [`baseline`](../units/baseline.md#commands), if you want their changes gone. The
  undo needs this program. Then run:

  ```sh
  sudo rm /opt/agent-workstation-kit/bin/wskit
  sudo rmdir /opt/agent-workstation-kit/bin
  ```

  Leave `/opt/agent-workstation-kit` if the setup scripts are in it. If it is
  empty, remove it with `sudo rmdir /opt/agent-workstation-kit`.

### If it is missing

| What you run | What happens |
|---|---|
| `sudo /opt/agent-workstation-kit/bin/wskit ...` | `wskit` does not start. The error comes from `sudo`, which does not find the program. |
| `wskit baseline apply`, `wskit power apply` or their `revert`, without `sudo` | Exit status 3. It changes nothing and prints the command with the path above. It does not check whether the program is there. |
| `sudo` with `wskit` in another folder | Exit status 5, for every command. It changes nothing, and names the path above and the one that ran. |

`wskit baseline plan` and `wskit baseline verify` need the program there too.
`wskit power plan` and `wskit power verify` work without it. `wskit baseline status`
does too until a first `baseline apply` has made the folders of the kit. After that,
only an administrator can see both files.

## Next step

Continue the existing workstation setup using the [Ubuntu](day-zero-linux.md)
or [macOS](day-zero-macos.md) day-zero guide.
