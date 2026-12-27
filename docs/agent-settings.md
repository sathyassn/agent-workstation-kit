# Agent settings: who uses the login, and how the agent programs ask

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

`wskit agent-settings` sets up Claude Code, Codex, Grok and `agy` for one login,
on Linux and macOS. On an Ubuntu desktop it also sets two
[notification settings](02-linux-setup.md#desktop-notifications-and-crash-reporting).
Run it as the account itself, never as root.

It asks one question: **who uses this login?**

| Answer | What the programs do |
|---|---|
| `person` | They run in the mode in which they ask. `wskit` stores that mode for each program, and leaves a mode that it did not write. |
| `agents-only` | They run commands without a question first. An agent can change or delete everything that this login can reach. |

Without an answer, the login belongs to a person. The reason is in
[decision 0006](decisions/0006-commands-without-questions.md).

The setup of the programs came after 1.0.0-alpha.1. It is not tested on real
machines yet.

## Answer the question

```bash
wskit agent-settings apply                                        # asks, then shows what would change
wskit agent-settings apply --login-used-by agents-only            # shows it for one answer
wskit agent-settings apply --login-used-by agents-only --apply    # makes the changes
```

- In a terminal, `apply` asks when there is no answer yet. "A person" is
  selected first. `wskit setup --unit agent-settings` asks the same question.
- A run without a terminal, with `--json` or with `--plain` never asks. It uses
  `--login-used-by`, or this setting in the file that `--config` names:

  ```toml
  [agent_settings]
  login_used_by = "agents-only"   # or "person"
  ```

- The flag comes first, then the file, then the stored answer, then the
  question.
- `--apply` stores the answer in `login.toml` in the state folder of `wskit`, by
  default `~/.local/state/agent-workstation-kit`. Do not edit that file; use the
  command.
- A run without any answer treats the login as a person's and stores no answer.
  `wskit agent-settings status` then says that the question is open.

In doubt the login counts as a person's:

- **`login.toml` that no run of `wskit` recorded:** it is no answer. The output
  names it, and no run uses it. Move it away before you answer.
- **`login.toml` that somebody changed:** the commands stop and change nothing.
  Move it away and answer again.
- **`login.toml` that is gone after `agents-only`:** `status` names each mode for
  agents that is still active. The next `apply --apply` takes these modes back,
  also when nobody answers. If that run fails, its put-back does not bring them
  back: it names the files, and ends without success.
- **A run that was cut off:** `wskit` puts nothing back. `wskit resume` names the
  saved copies and the steps by hand, and changes nothing.
- **Known limit:** if `login.toml` is lost or damaged and a run with the answer
  `person` is cut off, these steps by hand can bring the modes for agents back
  without a valid answer; to settle it, move a damaged `login.toml` away and answer
  `person` again.
- **A settings file that stayed after a failed run:** `wskit` puts back what a
  failed run wrote, but not a file that changed meanwhile. If that run set the
  mode for agents, the answer `agents-only` stays too, also when the file no longer
  shows the mode, because `agy` can drop it from its file and keep it. The output
  and `status` name the file.
  `apply --login-used-by person --apply` then takes the mode back and stores
  `person`. A mode that `wskit` wrote for agents never counts as your choice.

## What each answer writes

The files are `~/.claude/settings.json`, `~/.codex/config.toml`,
`~/.grok/config.toml` and `~/.gemini/antigravity-cli/settings.json`. Other
folders, such as a second Claude Code profile or the Codex folder of an agent
manager, stay as they are.

An installed program that never started has no settings folder yet. `wskit` makes
it, private to the login, so that the first start already has the mode. It looks
for the command on `PATH`, in `~/.local/bin`, in `~/.grok/bin` and among the
commands of mise. It names a program that it does not find; install it and run
the command again.

### A program that wskit leaves alone

`wskit` changes nothing for a program, and sets up the others, when:

- its settings folder is a link or a file, or cannot be read;
- one of the settings that `wskit` reads or writes has another form than it
  knows, for example a text where a list belongs;
- its JSON file has the same key twice in one group, because writing the file
  would lose one of the two values.

The output then names the program, the place and the reason. `apply` ends with
exit code 3, because a person has to act, `status` says `applied=false`, and
`verify` fails. If the mode for agents that `wskit` wrote can still be there, it
does not store the answer `person` and changes nothing.

### The asking modes, only with `person`

`wskit` writes these where no mode is set:

| Program | Settings | Without them, the program |
|---|---|---|
| Claude Code | `permissions.defaultMode = "default"` | starts in `auto` since version 2.1.283 |
| Codex | `approval_policy = "on-request"` and `approvals_reviewer = "user"` | can send its questions to an automatic reviewer |
| Grok | `permission_mode = "ask"` in `[ui]` | starts in `auto` in the terminal |
| `agy` | `agentMode = ""`, the mode that `agy` calls Default | starts in `auto` since version 1.5.7, where the account has it |

- **Codex** changes files in the project folder without asking. It asks before it
  uses the network or other folders. To be asked before it changes a file too,
  start it with `codex --sandbox read-only`.
- **A mode that is already there:** `wskit` names it and leaves it, also when the
  program does not ask in it. The output says so. A mode counts as your own
  choice when `wskit` did not write it. The output shows only the names of modes
  that `wskit` knows, and never another value.
- **`agy`** can drop the empty value when it writes its file. `status` and
  `verify` then say that the asking mode is not set, and `apply` stores it again.
  Whether `agy` keeps the value at its first start is not tested yet.

### No-prompts defaults, only with `agents-only`

| Program | Settings |
|---|---|
| Claude Code | `permissions.defaultMode = "bypassPermissions"` and `skipDangerousModePermissionPrompt = true` |
| Codex | `approval_policy = "never"` and `default_permissions = ":workspace"` |
| Grok | `permission_mode = "auto"` in `[ui]` |
| `agy` | `agentMode = "auto"` |

These replace a mode that stood there before. A profile that the file of Codex
selects comes before these settings, and `wskit` leaves it. If that profile makes
Codex ask, the output says so. An empty profile name selects no profile.

### With both answers

| Program | Settings |
|---|---|
| Claude Code | `pluginConfigs["cc-plugin-agents-md@builtin"].options.instructionFiles = "claude-md-and-agents-md"`, so it reads `AGENTS.md` too |
| Codex | `default_permissions = ":workspace"`. With `person`, only if you set neither `default_permissions` nor `sandbox_mode` yourself |
| `agy` | One rule in `permissions.allow`: `command(regex:orca orchestration (worker-done\|check\|ask\|reply\|send)( .*)?)`. An agent can then report to its coordinator without a question |

### Choose another mode yourself

In your own login you can choose any mode, for each program on its own. Set it in
the program, or write it into the file of that program. `wskit` keeps it. To run
without questions, use the settings from the table "No-prompts defaults".

For `agy`, `accept-edits` changes files without asking, and `plan` only plans.

### Where the modes come from

Read on 24 December 2026, together with the help of the named version. The
programs change their defaults, so check again after a large update.

| Program | Version | Source |
|---|---|---|
| Claude Code | 2.1.358 | [Permission modes](https://code.claude.com/docs/en/permission-modes) |
| Codex | 0.179.0 | [Settings schema](https://github.com/openai/codex/blob/main/codex-rs/core/config.schema.json) and `codex --help` |
| Grok | 1.0.116 | [Permissions](https://docs.x.ai/build/features/permissions) and the guide that comes with Grok |
| `agy` | 1.6.4 | [Modes](https://antigravity.google/docs/cli/modes) and `agy changelog` |

## Change the answer

```bash
wskit agent-settings apply --login-used-by person --apply
```

- **From `agents-only` to `person`:** the modes from before go back, from the
  saved originals. If the file is still as `wskit` left it, the whole file goes
  back, and then gets the settings that both answers share. If the program or
  you changed the file since, only the modes go back and everything else stays.
  A mode that somebody chose after `wskit` had written its own stays. Where there
  was no mode before, the asking mode is written.
- **From `person` to `agents-only`:** the modes without questions are written.

Programs that are running keep their old mode until you start them again.

## A machine that was set up before

If `wskit agent-settings` changed something on this account before the question
existed, nothing changes by itself. `status` says that the question is open, and
`apply` leaves the settings of the agent programs as they are until you answer.
A mode without questions that already stands in a file counts as your own choice,
because `wskit` did not write it. With the answer `person` it stays.

If 1.0.0-alpha.1 changed the notification settings here, `wskit` cannot tell the
earlier state. An answer then changes nothing, and the message names the steps.

## Check and undo

| Command | What it does |
|---|---|
| `wskit agent-settings plan` | Shows what `apply` would change, with the mode of each program |
| `wskit agent-settings status` | Says who uses the login, or that the question is open, which program has its mode, and what is different now |
| `wskit agent-settings verify` | Checks the settings, and fails when a mode is missing, also before the first `apply`, before the question has an answer and on a machine without a desktop. It says `skipped` when there is no agent program and no GNOME desktop |
| `wskit agent-settings revert` | Shows the undo of everything, with the answer, and the command that does it |

- Without an agent program and without a GNOME desktop there is nothing to check, so
  `verify` says `skipped` and ends with status 0. `status` still says `applied=false`,
  because the kit has set nothing there.
- On a machine without a GNOME desktop, `wskit` neither reads nor changes the two
  notification settings, and sets up only the agent programs.
- If the desktop is gone when you undo, the files go back all the same. The two
  notification settings stay as they are, and the output says so. When the desktop is
  there again, start the undo once more.
- The undo also removes a settings folder that `wskit` made, if it is empty then.
  A folder in which a program or you left something stays, and the output names
  it. A folder that the journal does not prove to be from `wskit` stays too. After
  an interrupted run, an empty folder can stay.
- If you removed such a folder and made it again at the same path with the same
  permissions, `wskit` cannot tell the two apart. The undo then removes yours too,
  if it is empty.
- The agent programs write into their files themselves. If one did, `revert`
  changes nothing and names the file. To take only the modes without questions
  out, change the answer to `person`. With the answer `person`, take out by hand
  what the tables above list.

## Limits

- The kit relies on the answer. It does not check who signs in.
- The answer is for one login, not for the machine.
- The settings are for the user. `wskit` never writes a mode into a project. A
  project with its own `.claude/settings.json` can still set one.
- `wskit` refuses a file that is not valid JSON or TOML, or that has a setting
  written in a way that it cannot edit safely. Then it changes nothing.
- If another run of `wskit` ends while a command prepares its change, that command
  changes nothing and says so. Run it again.

## For developers

- The unit is `internal/units/agentsettings` (`EPC-009`), and the command is in
  `internal/cli/agent_settings.go` and `internal/cli/agent_login.go`.
- **Several profile folders (AC-1, AC-4):** the unit can write into more than one
  folder for each program. The command uses the default folders only.
- **Codex folder trust (AC-6):** `SyncCodexTrust` trusts only repositories whose
  owner is on the configured list. No command calls it yet.
- **Placeholders of the Claude sandbox on Linux (AC-8):**
  `ScanClaudePlaceholders` finds the empty read-only files with the 11 protected
  names in `.claude`. `RemoveClaudePlaceholders` removes them and refuses while a
  sandboxed process is active. No command calls them yet.
- **`agy` (AC-10):** it can drop a stored `agentMode` when it rewrites its file and
  then runs in `auto`. `verify` accepts that with `agents-only`, not with `person`.
