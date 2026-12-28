---
id: ADR-0007
title: The health check asks every part and changes nothing
date: 2026-12-24
status: proposed
superseded_by: null
architecture_impact: The doctor in section 10 of the setup architecture writes no report files in the first version.
---

[Previous decision](0006-commands-without-questions.md) · [Documentation home](../README.md) · [Next decision](0008-mac-search-through-the-privacy-list.md)

# ADR-0007: The health check asks every part and changes nothing

## Context

`wskit doctor` checks only for crash reports so far. The plan for the `doctor`
part also had an administrator step that writes a report into two folders, with
an approval and an undo. A person who wants to know how a machine is should not
need an approval, and a check that writes files is itself something to undo.

## Decision

`wskit doctor` reads and prints, as words or as JSON. It writes no file.

Every part already has a read of its own status and a check of its own, and the
health check uses these. It does not judge the inside of a part a second time. There
is one list of states, in `internal/health`, for the health check, the check of the
agent accounts and the one command:

| State | Meaning | Exit code when it is the most urgent one |
|---|---|---|
| `in-place` | As the kit left it | 0 |
| `not-applied` | The kit has not set it here | 0 |
| `not-available` | This system or version has no such part | 0 |
| `waits-for-person` | The kit did its work, and a step of a person is open | 3 |
| `waits-for-check` | As the kit left it, and a part that it depends on was undone since | 3 |
| `needs-administrator` | Only an administrator can check it | 3 |
| `needs-other-account` | Only the account of the part can check it | 3 |
| `failing` | A check fails, and nobody changed anything | 1 |
| `unknown` | Reading it failed, took too long or hit a fault | 1 |
| `changed` | Somebody changed what the kit wrote | 6 |

The list has a state for each different thing that a person can do next. An open step
looks like a change by somebody without its own state, and a part that this system
lacks looks like one that nobody applied yet.

- **One bad part:** Each part is read on its own, for at most 20 seconds. An error,
  a missing answer or a fault in one part becomes the state of that part. The
  others are still read.
- **Order of urgency:** A changed part comes before a failed read, and that before
  an open step. The text names the urgent parts first, each with its next step.
- **Administrator:** The command runs without administrator rights. What the account
  may not read is `needs-administrator`, with the command for the right account. One
  line names all these parts. This is never reported as healthy, so the exit code is
  then 3 and not 0. An administrator gets `needs-other-account` for the parts of an
  account, because each account checks its own.
- **Next step:** A changed part offers to look, to set it again or to take it back.
  Keeping the change needs no command. The check names only commands that exist.
- **Secrets:** A difference can quote a line of a file. Known forms of tokens and
  passwords are masked in both outputs, and control characters become blanks. A sign
  that nobody sees is shown as its number. One place does this for every text from
  outside.
- **Hints:** What needs a person only later, such as an end of support that comes
  near, is a hint. It changes neither the outcome nor the exit code.
- **Undo:** The check cannot see whether a person is in the middle of an undo. So an
  open step names the undo first.

The end of support of the system comes only from `registry/platforms.toml`, which
names the source of each date. Canonical names a month, so the warning starts 90
days before the first day of that month, and support counts as ended when the month
is over. Apple publishes no date. For a Mac the check says so and does not guess. A
system that is not in the file is a problem, because the kit does not support it.

## Consequences

- An agent and a person get the same answer from one command.
- On a machine with a separate agent account, the full picture needs one run for
  each account and one as administrator.
- Exit code 3 is normal for a person without administrator rights once the kit has
  set an administrator part.
- A read that ignores its time limit is left behind until the command ends.
- The older code of the `doctor` part, which writes report files, stays without a
  connection. So do its rules for remote desktop, grants, memory, name lookup and
  the restart plan: nothing collects their input yet, so the check does not claim
  them. The host audit script still covers the host.

## Sources

- [Canonical: Ubuntu release cycle](https://ubuntu.com/about/release-cycle)
- [Canonical: list of releases](https://ubuntu.com/project/docs/release-team/list-of-releases/)

## Architecture impact

The part about the doctor in section 10 of the
[setup architecture](../design/setup-architecture.md) changes together with the
command.
