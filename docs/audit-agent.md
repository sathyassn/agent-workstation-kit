# Audit-agent: the check of an account in which agents work

[Documentation home](README.md) · [Doctor](doctor.md) · [All parts](parts.md)

The part `audit-agent` checks one account in which coding agents work. It asks four
other parts of the account whether they are still as the kit left them, and names what
is wrong. When all are in place, it writes that into one file, the record. It works the
same on Ubuntu and on a Mac.

| Part that it asks | What has to be in place |
|---|---|
| [`shell`](shell.md) | The lines in `~/.zshrc` and the list of plugins |
| [`tools`](tools.md) | Every tool in the version of the kit, and Claude Code answers |
| [`agent-settings`](agent-settings.md) | How the agent programs ask, as the answer about the login says |
| [`mcp`](mcp.md) | The extra services for agents |

**It does not look at sign-ins.** Whether `gh`, `glab`, Codex or Claude Code is signed in
stays open, because the check would have to read credentials.

## Commands

Run them as the account in which the agents work, not as root.

| Command | What it does |
|---|---|
| `wskit audit-agent plan` | Asks the parts and shows what is wrong. It changes nothing. |
| `wskit audit-agent apply` | Shows the same. With `--apply` it asks once more and writes the record. |
| `wskit audit-agent verify` | Asks the parts again, and compares the record with the last apply. |
| `wskit audit-agent status` | Says whether everything is in place and whether an undo is possible. |
| `wskit audit-agent revert` | Shows the undo. With `--apply` and `--approve-plan` it does it. |
| `wskit audit-agent explain` | Says what the part is for. |

`wskit setup` comes to this part after the parts that it asks. [`wskit doctor`](doctor.md)
asks it like every other part once it is applied.

## When something is wrong

- **The preview names each part** that is not in place, what was found, and the command
  that leads on. `apply --apply` then exits with status 2 and changes nothing.
- **After an apply,** `verify` exits with status 1 and names the part that broke. The
  record stays as it is: it says what was true at the last apply, not what is true now.
- **Each part has at most 20 seconds.** After that the check says that it could not be
  read. That can be a busy computer: run the command again later.
- **Texts from files and tools** are put on one line, and known forms of secrets are
  masked.

`apply` also changes nothing in these cases:

| What is there | Status |
|---|---|
| A link or a folder in the place of the record | 2 |
| A record that `wskit` did not write, also with the same content | 2 |
| A record that an earlier undo left, because somebody had changed it | 2 |
| A record that somebody changed since the last apply | 6 |
| An interrupted run of this part | 4 |

After an edit of the record, `apply` without `--config` asks all four parts again, and
when one of them is not in place, also one that you had left out, it names that part and
exits with status 2 instead of 6.

## Options

Without options it asks all four parts. To leave one out, name the others in a file and
give it to `plan`, `apply` or `verify` with `--config`:

```toml
[audit_agent]
require_checks = ["agent-settings", "shell", "tools"]
```

- **Later commands** need no `--config`. They take the parts of the last apply from the
  record, as long as nobody changed it. To check all four again, name all four.
- **A part that your version of `wskit` does not have** is named as not checked and stops
  nothing. If you name it in the options, the check stops at it.
- **If `agent` under `[accounts]` in the same file names another account,** the check
  stops and says so.

## What it changes

It writes one file, `~/.local/state/agent-workstation-kit/audit-agent.json`, or the same
file below `XDG_STATE_HOME`. Only the account can read it. It holds the name of the
account, the system and the names of the parts. It has no time, so a second apply changes
nothing.

**The record is no proof for an administrator.** The account can write the file itself.
A step of an administrator has to ask the parts again.

## Undo

```sh
wskit audit-agent revert
wskit audit-agent revert --apply --approve-plan VALUE
```

The undo removes the record. The four parts stay as they are. If somebody changed the
record since, or a link or a folder stands in its place, the undo changes nothing and
names it. A second undo finds nothing to do.

## What comes after it

When this check passes, a person can mark the machine as [`stable`](stable-point.md). The
command for that asks the parts of this account again and does not use the record.
