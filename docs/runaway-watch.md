# Runaway watch: stop a runaway program and see what was stopped

[Documentation home](README.md) · [Security and resource controls](07-security-and-resources.md)

The `runaway-watch` unit (`EPC-010`, TSK-1021) installs a small program on a
Mac that runs all day in the account agents use. It stops a program that uses
too much memory, processor time or disk, warns when the disk gets full, and
writes down what it did. macOS has no memory limit for a group of programs, so
without the watch one runaway program can make the whole Mac unusable.

It needs no administrator rights. Run the commands in the agents' account, in
its desktop session.

## Commands

| Command | What it does |
|---|---|
| `wskit runaway-watch plan` | Shows every limit with its reason, the programs it can stop, the programs it leaves alone, and what an install would change |
| `wskit runaway-watch apply --apply` | Installs and starts the watch, or updates it. Without `--apply` it only previews |
| `wskit runaway-watch status` | Says whether the watch runs, how much disk space is free, and what it stopped, when and why |
| `wskit runaway-watch verify` | The same check for a script: exit 0 when all is well, 6 when not. With `--json` it lists the log entries too |
| `wskit runaway-watch revert --apply` | Stops and removes the watch. Without `--apply` it only previews |
| `wskit runaway-watch explain` | Says what the unit is for and how to do the same by hand |

- **Second run:** it changes nothing when the watch is installed and running.
- **Failed run:** the earlier state is put back.
- **Interrupted run:** `apply` and `revert` then change nothing and exit with 4.
  `wskit resume --restore-only` names the saved copies and the steps to put them
  back by hand; see [the runbook](runbooks/converge-existing-host.md), step 4.
- **Edited files:** when somebody changed the start file or the program after the
  install, `apply` and `revert` leave it as it is and exit with 6. Keep what you
  need from it, move it away and run the command again.
- **Undo of the whole account:** `wskit revert --to baseline` removes the watch
  too, while its files are as the kit left them.

## Limits

These four have defaults. A configuration file passed with `--config FILE` can
set other values:

```toml
[runaway_watch]
role = "worker"             # or "desktop", for a Mac where a person also works
program_memory_gib = 6      # default: 6 for a worker, 4 for a desktop
free_memory_floor_gib = 2   # default: from the Mac's memory; 0 turns it off
free_disk_floor_gib = 25    # default: 25
```

| Limit | What happens |
|---|---|
| `program_memory_gib` | A program that uses more memory than this, twice in a row, is stopped |
| `free_memory_floor_gib` | With less free memory, the largest watched program of 1 GiB or more is stopped, one every 30 seconds at most |
| `free_disk_floor_gib` | With less free disk space, the watch writes a warning, at most once an hour. It stops nothing for this reason |

Pass the same `--config` file to every command. Without it, `verify` compares
the installed watch with the defaults and reports a difference.

The default for `free_memory_floor_gib` is one eighth of the Mac's memory, at
most 4 GiB:

| Memory of the Mac | Default floor |
|---|---|
| 8 GB | 1 GiB |
| 16 GB | 2 GiB |
| 32 GB and more | 4 GiB |
| could not be read | 4 GiB, and the preview says so |

A floor that you set to a fifth of the Mac's memory or more is reached easily,
and ordinary builds may then be stopped. The preview warns about it.

`wskit` does not read these limits from a machine profile yet (planned:
EPC-025).

The watch also has fixed rules for heavy swapping, a program that keeps a
processor busy for 20 minutes, a program that keeps starting copies of itself,
and a program that writes to the disk very fast. `plan` lists them with their
numbers.

**The watch never deletes a file.**

## Heavy jobs

A job started with `wskit resource-limits run` has its own protection: that
command stops the newest heavy job when memory is critically short
([heavy jobs](units/heavy-jobs.md)). So that the two do not stop two jobs for one
shortage, the watch waits:

| Situation | What the watch does |
|---|---|
| The whole Mac is short of memory, for less than 60 seconds | It leaves programs of heavy jobs alone. It can stop the largest program outside every heavy job |
| The shortage lasts 60 seconds or longer | It can stop programs of heavy jobs too |
| The command that looks after the job has ended, hangs, or cannot read the memory level | It treats the job like any other program, at once |

- The 60 seconds count from the moment the watch would have acted. They start
  again after a moment without a shortage.
- Only the two rules for the whole Mac wait: too little free memory, and heavy
  swapping. Every other limit counts for heavy jobs from the start, such as
  `program_memory_gib`.
- macOS gives swap space back slowly. The rule for heavy swapping can therefore
  still see a shortage 60 seconds after the runner has already stopped a job, and
  then stops one more program.

When the watch stops a program for its memory, `status` and the log name memory
as the reason. If the program belonged to a heavy job, `status` says so too, and
how long the shortage had lasted.

## Programs it stops and leaves alone

It can stop only build, test and tool programs from a fixed list, such as
`node`, `python3`, `cargo` and `git`, and shells that another program started.
Stopped means: the program is asked to end, and ended by force after 3 seconds.

It always leaves alone:

- every program of another account;
- every program that is not in the list;
- Orca, everything inside the Orca app, and the agents themselves;
- the Mac's own desktop programs.

`plan` prints both lists. They come from the watch program itself.

## Files

All of them are in the account's home folder.

| File | Purpose | After `revert --apply` |
|---|---|---|
| `~/.local/share/agent-workstation-kit/runaway-watch/agent-runaway-watchdog-DIGEST.py` | The program, `scripts/agent-runaway-watchdog.py` from this version of the kit | removed |
| `~/Library/LaunchAgents/wskit.runaway-watch.plist` | Tells macOS to start the program after each sign-in | removed |
| `~/Library/Logs/agent-workstation-kit/kills.jsonl` | One line for each stopped program and each warning | kept |
| `~/Library/Logs/agent-workstation-kit/watch-status.json` | Shows that the watch is alive | kept |
| `~/.local/share/agent-workstation-kit/runaway-watch/watch-errors.log` | Error messages of the program | kept |

## Steps for a person

`apply --apply` stops with exit 3 and changes nothing when:

- the account has no desktop session: sign in with it at the Mac's screen or
  through Screen Sharing;
- somebody switched the watch off: the message has the command that allows it
  again;
- no Python is found: install the kit's packages, or run
  `xcode-select --install`.

It refuses with exit 2 when a file with the watch's name exists that the kit
did not write. Look at that file and move it away.

## Limits of this version

- **After a restart** the watch starts only once the account has signed in at
  the Mac's screen.
- **Warnings** appear in the log and in `status`. Nobody gets a message.
- **Other disks:** the watch looks at the Mac's own disk only.
- **The log** is never shortened. `status` reads its last mebibyte. Each append
  takes a short exclusive lock around write and rollback; if the lock is held
  longer than a short time, nothing is written and stderr says so. A short write
  is cut back only when the file still ends right where that run's write ended.
- **Linux:** the command refuses with exit 2. There, the program and its
  service file `config/systemd/user/agent-runaway-watchdog.service` exist, and
  nothing installs them yet.
