# The stable point

[Documentation home](README.md) · [Doctor](doctor.md) · [Audit-agent](audit-agent.md) · [All parts](parts.md)

When a machine is set up and everything on it answers, a person marks that state as
`stable`. The mark is a restore point: it says which changes of the parts for
administrators were in effect, and which check of the account of the agents passed.

**A person runs the command as administrator,** with the staged program. An agent never
runs it.

```sh
sudo /opt/agent-workstation-kit/bin/wskit restore-points mark-stable --config FILE
sudo /opt/agent-workstation-kit/bin/wskit restore-points mark-stable --config FILE --apply
```

The first command only shows what it found. The second one asks everything again and
then writes the point. It takes no approval value.

`FILE` names the account of the agents:

```toml
purpose = "agent-host"

[accounts]
setup = "ADMIN"
agent = "AGENT"
```

When one account does everything, name it as `setup` with `purpose = "developer"`.

## What has to be in place

| Who is asked | What has to be true |
|---|---|
| The machine, as [`wskit doctor`](doctor.md) asks it for an administrator | No part and no check has a fault, an open step or an unknown state, and no part waits for a check after an undo |
| The baseline | It is in place, because every point needs it |
| The account of the agents, with [`wskit audit-agent verify`](audit-agent.md) | It passes now, and the account has applied `audit-agent` |

- **The check of the account runs live.** The administrator's program starts it as that
  account, with a time limit of 2 minutes, without a terminal and without any setting of
  the administrator. A folder that the account sets with `XDG_STATE_HOME` in its own
  shell is not known there; then the check finds no apply.
- **The record of the account does not count.** The account can write that file itself.
- **No good answer means no mark.** A refused, missing, late or unreadable answer is a
  reason, and the command names it.
- **The answer is the word of that account.** Somebody who controls the account can make
  it answer well. The mark says that the check passed, and proves nothing more about the
  account.
- **No other command of the kit can change a part for administrators in between.** The
  approved command keeps every other one out before it asks, and until it has written.
- **The machine is asked twice.** After the good answer of the account, the command looks
  at the parts for administrators once more. So a change by hand during the answer is seen.

These stop nothing, and the command names them:

- parts that are not applied;
- parts of accounts that `audit-agent` does not ask, such as `git`;
- hints of the health check about later.

## Status

| Status | Meaning |
|---|---|
| 0 | The preview found everything in place, or the point is marked |
| 1 | The state or the identity of the machine could not be read |
| 2 | Something is not in place, and the text names all of it. Or the command line is wrong |
| 3 | It needs an administrator |
| 4 | A change of a part for administrators is open or waits for a confirmation |

## What it writes

It writes one point into the journal of the administrator, and the list of all points
into the folder that every account may read:

| System | List |
|---|---|
| Ubuntu | `/var/lib/agent-workstation-kit/public/restore-points.json` |
| Mac | `/Library/Application Support/agent-workstation-kit/public/restore-points.json` |

The list holds no secrets. It holds the names and run IDs of the parts, the name of the
account of the agents, and two checksums: one of the state of the machine and one of its
identity. `wskit restore-points` shows it to every account. Each mark adds a point, and
`stable` is the newest one.

- **The options of the parts are only in the journal,** because a name or an address can be
  among them. Only an administrator can read the journal.
- **The point and the list belong together.** If the list cannot be written, the command
  takes the new point back and ends with an error. If the command was cut off between the
  two, the next `wskit restore-points` of an administrator writes the list again:
  `sudo /opt/agent-workstation-kit/bin/wskit restore-points`. The next mark does it too.

## The list of the way back

`wskit revert --to stable` lists the way back to the newest mark. **It changes nothing:** a
person runs the steps. It needs an administrator, and an agent never runs it.

```sh
sudo /opt/agent-workstation-kit/bin/wskit revert --to stable
```

| Part for administrators | What the list says |
|---|---|
| First applied after the mark | Its undo command, in the right order. Each command shows its own preview and asks for its own approval, and the [safety timer](safety-timer.md) works as always |
| Applied again after the mark | It cannot go back to the point, because its undo leads to the time before its first apply. Keep it, or apply it with the options that it had at the mark |
| Taken out after the mark | It cannot go back to the point, because an undo brings no part in. Leave it out, or apply it with the options that it had at the mark |
| Not changed since the mark | Nothing |

For a part that was applied again or taken out, the list also shows the options that it had
at the mark, in the form of the file for `--config`. Put them into a file `FILE` with the
purpose and the accounts of the machine, and the command from the list can be typed as it
is. Without the file, the part would take the options of its last apply.

- **After an undo, a part that stays can wait for a check.**
  `sudo /opt/agent-workstation-kit/bin/wskit doctor` names it with the command for the
  check ([after an undo](setup.md#after-you-undo-a-part)). Until then, no new mark is
  made.
- **The parts of the accounts are not covered.** Each account sees its own parts with
  `wskit doctor` and undoes them itself.
- **No change starts while the list is made.** The command waits for another one that
  changes a part for administrators, and then asks whether a change is open.
- **The list reads the journal, and not the machine.** What somebody changed by hand is
  not on it; [`wskit doctor`](doctor.md) finds that.
- `--json` gives the same list. The command takes no `--apply`.

| Status | Meaning |
|---|---|
| 0 | No part for administrators was applied or taken out since the mark |
| 1 | The mark, the journal or the identity of the machine cannot be read. There is no list |
| 2 | The machine has no mark, or the mark is from another machine. There is no list. Or the command line is wrong |
| 3 | Something is on the list, and a person runs the steps. Or the command needs an administrator |
| 4 | A change of a part for administrators is open or waits for a confirmation |

## Not proven yet

The tests cannot show these three things, because only an administrator can start a
program as another account. They need a virtual machine:

- **The start as the other account.** That the check really runs as the account of the
  agents and has lost the rights and the groups of the administrator, on Ubuntu and on a
  Mac. The proof is what `id -G` says in a program that was started that way.
- **The groups of the account.** The check gets only the first group of the account. If a
  part needs another group, the check fails here although it passes in the account, and
  then no mark is made.
- **`XDG_STATE_HOME`.** An account that sets it in its own shell looks as if it had no
  apply, and then no mark is made.

## What is not there yet

- **A command that does the steps itself,** also for parts that were applied again. It is
  planned in [EPC-022](../project-management/epics/EPC-022.md).
- **Taking a mark away.** No command removes a point. A mark changes no part, so an old
  one does no harm.
- **The parts of the account.** The point names the apply of `audit-agent`, and not one
  apply for each part of the account.
