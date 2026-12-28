# Set up a whole machine with `wskit setup`

[Documentation home](README.md) · [Parts of the kit](parts.md) · [Check a machine](doctor.md)

`wskit setup` goes through all parts of the kit in the right order. It needs two commands,
one for your account and one for the machine. You type each one again until it says that
every part that fits the machine is in place.

In this version `wskit` makes and changes no login, home folder, group or membership. For
separate accounts, an administrator sets them up by hand before setup, as
[accounts](accounts.md#set-up-the-accounts-by-hand) describes. The part `accounts` only
checks them. While something is missing, its preview lists it, and setup stops there.

## Start

First look at what it would do. This changes nothing:

```bash
wskit setup
```

Then apply. Some parts belong to an account and some to the whole machine. `wskit`
never calls `sudo` itself, so there are two commands:

```bash
wskit setup --apply
sudo /opt/agent-workstation-kit/bin/wskit setup --apply
```

| Command | Parts |
|---|---|
| The first one | Your account, such as `shell` and `git-identity` |
| The second one | The machine, such as `baseline` and `firewall` |

Each command ends with the next one to type. Start with either: a part that needs one from
the other side waits, and setup says so. When the kit uses separate accounts, each account
runs the first command for its own parts.

If the second program is not there yet, see
[Bootstrap `wskit`](runbooks/bootstrap-wskit.md).

## What it does with each part

Setup runs the commands of the part, such as `wskit shell apply`. It has no other way to
change something or to approve it.

- **Nothing to change:** Setup goes on.
- **A part of your account:** Setup applies it and prints the answer.
- **Your own file is in the way of a part of your account:** Setup does not replace it, in
  the first run and in every later one. It names the file and leaves the part open. Move
  the file away, and type the same command again.
- **A part of the machine:** Setup shows the preview and asks for the approval value that
  stands in it. Press Enter to leave the part as it is.
- **A part that fails, waits or is left open:** Only the parts that need it wait. The
  others go on.
- **A part that does not fit this machine:** Setup names the reason, such as a file system
  without snapshots, and goes on. The last lines name such a part again, because it is not
  in place: without `snapshots`, for example, there is no snapshot. Nothing is left for
  you to do, so the status is still 0. With `--json`, its `state` is `not-available`.
- **A part of the machine that has nothing to do here, seen from your account:** Setup of
  your account asks the part, without an administrator. `wskit setup` and `--json` show it
  as `not-available` with its reason; `wskit setup --apply` lists only the parts of your
  account. With one account for everything, for example, `accounts` has nothing to do, so
  `shell` does not wait for it, nor for what `accounts` needs, such as the name of the
  machine. If your account cannot read what a part of the machine recorded, for example
  after `accounts` was applied for separate accounts, add `--done other-accounts` once the
  administrator's parts are done.
- **A part that you asked for and the plan leaves out:** for example `tools` when your
  file removes `runtimes`. That holds for a part named with `--unit`, alone or in a list,
  and for a part of the stage or the preset that needs a removed part; a part that the
  file removes itself is not asked for. Setup names it with the reason, does nothing for
  it, never says that every part is in place, and ends with status 2. The same holds for
  `--unit agent-placement` or `--unit agent-settings` alone, before anything changes.
  Change `--unit` or the file. A part that this system does not have, such as
  `indexing` on Ubuntu, is shown as `not-available` with its reason and changes nothing;
  that is no refusal. When none of the parts that you named is on this machine, setup
  says so and does not say that everything is in place.

## Steps of a person

Some steps cannot be checked by a program. Setup asks about them only when an open part
comes after them:

| Name | Step |
|---|---|
| `recovery` | You have tested that you can repair the machine at its own screen. If your configuration asks for it, the disk is encrypted |
| `access` | The checks before a change to the remote access are complete |
| `s5-disarm` | You have checked the remote access in a second session and stopped the timer that undoes the change |
| `session` | You have opened the session of the agents, signed in, and answered the questions about privacy |
| `other-accounts` | The parts of the other accounts are in place |

In a terminal, type `yes`. Without a terminal, or with `--json` or `--plain`, setup stops
and prints the command that goes on, with `--done` and the name. Add `--done` only when
the step is really done:

```bash
wskit setup --done session --apply
```

Setup does not keep these answers.

## After a stop

Type the same command again. Setup keeps no file about its progress: it asks every part
how it is, and passes those that are in place. If a run was cut off, setup closes that one
first.

## After you undo a part

Some parts of the machine need others. When you undo one, or when its change fails and is
put back, the kit no longer knows whether the parts above it are still in order. Each of
them waits until you check it. For example, after an undo of `machine-identity` the preview
of `ssh` says:

> ssh waits, because machine-identity was undone after accounts was applied. Check accounts
> first: sudo /opt/agent-workstation-kit/bin/wskit accounts verify. Then start again.

- **Where you see it:** In the preview, in `status`, in `wskit setup` and in `wskit doctor`.
  When several parts wait, the text names them all, in the order in which you check them.
- **An apply that comes too early** changes nothing, says the same sentence and ends with
  status 3.
- **What the check does:** `verify` looks at the part and at what it needs from the others.
  When everything is in order, the part no longer waits, and the last line says so.
- **When it finds a difference:** The part goes on waiting. Start with its preview, such as
  `sudo /opt/agent-workstation-kit/bin/wskit accounts apply`: the apply sets the part again
  and checks all of it. When that check cannot see everything or still finds a difference,
  the new files stay, the part goes on waiting, and the apply ends with status 3 and names
  the `verify` command for later.
- **When the change needs your confirmation,** as with `ssh`, the part goes on waiting after
  the apply. Confirm the change, and then run `verify`.
- **When a part that it needs is gone:** The check names that part. Apply it first, or undo
  the part that waits. An undo never waits.
- **When the check cannot see everything,** for example because the private network is not
  up, it says so with status 3, and the part goes on waiting.

`verify` changes nothing on the machine. It only notes in the journal of the kit that the
part was checked, so it needs an administrator. The parts of an account do not wait for each
other in this way.

## Options

| Option | Meaning |
|---|---|
| `--config FILE` | Options for the parts. Give it each time: a part that finds other options changes to them |
| `--unit NAME,NAME` | Only these parts. With a single name, the command does the same as `wskit NAME apply` |
| `--stage NAME` | Only the parts of this stage |
| `--done NAME` | A step of a person is done; see above |
| `--json` | One answer for programs at the end. `applied` is true only when setup applied at least one part in this run |

With `--unit` or `--stage`, setup also goes through the parts that these need. The commands
that it prints at the end keep your choice, also the one for another account.

`--plan-file` works only with `--unit agent-placement`.

## Exit statuses

| Status | Meaning |
|---|---|
| 0 | Every part of this command that fits this machine is in place, or you have seen the preview |
| 1 | A part failed or could not be read |
| 2 | A wrong option |
| 3 | A person does something first. The last lines say what |
| 4 | A run was cut off and must be closed first |
| 5 | A command with `sudo` did not use the program in `/opt/agent-workstation-kit` |
| 6 | Somebody changed something that the kit had set. The kit did not replace it |
| 130 | You stopped it |

## Portable Mac

On a MacBook, setup begins with this line, in the preview and before the first change:

> Not tested on a real portable Mac yet.

It means that nobody has run the whole setup on a real MacBook. The tests use a made-up
Mac. What can differ is what only a portable Mac has: a battery, a lid that closes, and a
network that changes. Setup does not ask anything about it. Read the preview of each
part, and have a backup before you apply.

With `--json` the line stands in `notices`. With `--json --apply` it also comes before the
first change, as one line on standard error. With a single `--unit` the answer is the one
of that part, so the line comes only on standard error.

The line goes away when a portable Mac has passed the whole setup.
