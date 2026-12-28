# Agreement for building the remaining parts side by side

[Documentation home](../README.md) · [Roadmap](roadmap.md)

Six sessions, A to F, connect the remaining parts of the Kit at the same time.
This page says how one part is built, what is shared, and who builds what. Read
it whole before you start. Lines are those of 24 December 2026.

| Session | Parts, in this order |
|---|---|
| A | Safety timer, `ssh`, `vpn` |
| B | `firewall`, `mesh-vpn`, `remote-desktop` (Ubuntu) |
| C | `packages`, `packages-user`, `tools` |
| D | `machine-identity`, `accounts`, `agentctl`, `workloads` with Colima; helps with the one command |
| E | `git-identity`, `workspace`, `agent-settings`, `mcp`, `audit-agent`, `browser-tunnel` |
| F | `indexing`, `doctor`, `resource-limits` (Ubuntu), `snapshots` (Ubuntu), the one command |

## 1. How a part is connected

### A part of the machine

You write what the part wants. `internal/managed` makes the preview, the apply,
the second apply without a change, `verify`, `status`, the preview of the undo
and the undo from it.

1. In your unit package, keep the reading of the options and the rendering of the
   files. Delete its own `Plan`, `Apply`, `Verify`, `Revert` and `Status`.
2. Write `New` in the unit package. It returns `managed.New(managed.Options{…})`.
   `Want` (`internal/managed/managed.go:147`) reads the machine, changes nothing
   and returns files, settings, work and notes.
3. Fill `internal/cli/part_NAME.go`. It exists already and is in the list
   (`internal/cli/parts.go:24`), so you edit no shared file:

   ```go
   func snapshotsPart() machinePart {
   	p := managedPart{id: contract.UnitSnapshots, new: snapshots.New, keys: snapshots.Keys()}
   	return machinePart{id: p.id, keys: p.keys, root: p.connect()}
   }
   ```

   `check` of `managedPart` reports an option that is missing or not valid. The
   command then ends with status 2 before the part looks at the machine.
   `accounts: true` gives the part the names from `[accounts]` under `accounts.agent`,
   `accounts.admin` and `accounts.people`. Do not add options of your own for them.

4. Write `part_NAME_test.go` with a `journey` (`internal/cli/journey_test.go:27`).
   `run` goes from the preview to the undo through the real commands and compares
   the machine before and after: files, owners, rights, and each setting of the
   part. `runCutOff` cuts the apply and the undo after each change, with the same
   options. `platformtest.NewSettings` stands in for a provider,
   and `toolsOf` lets a made-up set of tools answer the commands of a part.
   `TestAPartOfFilesFromPreviewToUndo` in that file is the example.

| In `Want` | Meaning |
|---|---|
| `File` | A whole file of the Kit. If somebody else wrote a file there, the preview is blocked, also when the content is the wanted one and only the owner or the rights differ. |
| `File` with `Shared` | The system brings the file. The Kit replaces it, keeps the old one as a copy and names the copy in the preview. Without `Mode` and `Owner` the file keeps its own. |
| `File` with `Block` | Only the lines of the Kit, in a file that others write too. |
| `Setting` | A value of a `contract.StateProvider`, such as a sysctl or a service that is on. An empty `Value` and no value (`Unset`) are two things. |
| `Work` | Something that an undo does not take back, such as an installed package. `Commands` are part of the approval: the preview shows them, and nothing runs when they differ at the apply. `Stays` says to the person what is left. `Needed` is false when it is done already, so a second apply does nothing. |
| `Ways`, `UndoWays` | The ways in that the change can block; then it runs only under the safety timer. `UndoWays` are those over which a person confirms the undo, when they are others. The first apply with ways decides them. Both stay as long as something of an earlier apply can be undone, also after an apply without ways. |
| `Skip`, `Blocked` | Why the part does nothing here, and what a person must settle first. |
| `Notes` | Lines for the person who reads the preview. They are part of the approval, so nothing runs when they differ at the apply. Leave out what changes by itself, such as a time. |

An apply writes the files, does the work, writes the settings, and then runs
`CheckFiles` and `Reload`, also when only a setting changed. An undo writes the
settings and the files, and then runs both.

A provider whose keys can be without a value has a method `Unset` too
(`platform.Unsetter`), and its `Read` then returns `platform.ErrStateNotSet`.
`platform.ErrStateKeyNotFound` stays for a key that it does not know.

**Accounts and groups** are settings too. `linux.NewAccounts` and
`darwin.NewAccounts` return the provider, and `platformtest.NewAccountTools` is a
made-up machine for tests.

- Keys: `platform.UserKey`, `GroupKey` and `MemberKey` with the value
  `platform.AccountPresent`, and `HomeKey` with the rights of the home folder. The
  names come from the options, so set `OwnsKey: platform.IsAccountKey`.
- `Account` and `Group` of the provider only read.
- A new account has no password and nobody can sign in with it.
- An undo removes an account only when its home holds nothing but the unchanged
  files that every new home gets. Otherwise the account stays, and the preview says
  why. While its programs run, the undo stops and names the step.
- A provider of yours whose keys cannot always go has a method `CanGo`
  (`platform.Remover`). The preview of the undo then says what stays.

`power` was built before this and does each step by hand. It shows where each
command ends: connection `internal/cli/power.go:133`; preview
`internal/units/power/unit.go:305`; apply `:338`; second apply `:315`; `verify`
`:381`; `status` `:451`; preview of the undo `:541`; undo `:621`. The shared path is
`internal/cli/root_parts.go:348` (preview), `:382` (preview of the undo), `:509`
(`verify`), and `cmd/wskit/root_engine.go:92` gives the engine the providers.

### A part of an account

Each part has its own journal, and the undo and its preview come from it. You
write no undo.

1. Fill `internal/cli/part_NAME.go`: `open`, `wholeFiles`, `blocks`, `stays`,
   `explain`. The example is `shell` (`internal/cli/part_shell.go:14`).
2. The commands are in `internal/cli/account_parts.go`: preview `:225`, apply
   `:236`, `verify` `:300`, undo `:326`, `status` `:339`.
3. Test it as `internal/cli/part_shell_test.go` and `part_shell_undo_test.go` do.

Only session E changes `account_parts.go`. Its branch with `git-identity` and
`workspace` joins first; one line in `accountParts` conflicts, and both sides stay.

### What the written units do wrong today

- **Their undo of a replaced file fails** with the real engine. It takes
  only files back that the part created. `managed` writes files as settings,
  so an earlier file comes back.
- **They keep the plan in memory.** Preview and approved apply are two programs.
- **They undo only the last apply.** `managed` keeps the first earlier state.
- **`machine-identity` puts names back outside the transaction.** Use its provider
  as a `Setting`.
- **`RenderTemplate`, `Service`, `UserGroup` and `Check` of `contract.Tx` do
  nothing in the engine.** Use files, settings, and `tx.Run` in a `Work`.

### Rules for every part

- An option is given once. `status`, `verify`, a second apply and the command that
  a message prints work without it. `managed` does this. For account parts,
  session E adds it, also for `agent-placement --topology`.
- "Gets back" is said only of a file that existed before. A file that the Kit
  created "is removed".
- A part that asks for an approval value asks in apply and in undo alike.
  Account parts ask only in the undo today; session E adds it to apply.
- **An undo that a person must begin:** give `RootPart.UndoStep` the exact words of
  the step. The preview then ends with them and with status 3, saves nothing and
  gives no approval value. After the step the same preview goes on. `indexing`
  needs this.
- **The project folders** are read in one place only: `projectFolders(opts, home)`
  in `internal/cli/part_workspace.go`, which joins with the branch of E. It returns
  the folders of the last apply of `workspace`. Session E makes it work for an
  administrator who asks for the home folder of another account; until then
  `indexing` tests with a list of its own.
- No secret goes into a file, a setting or an option of `managed`.
- Containers run with Podman on Ubuntu and with Colima on a Mac. Ubuntu 26.04 is the
  tested version; 24.04 follows.

## 2. The preview of the undo

It is built. Twelve written administrator parts lack it, and each gets it with the
steps above. `vpn` gets it when it is written. Account parts have it from their
journal. `indexing` has its own.

- The undo goes back to the state before the first apply, from the last change to
  the first. It can go on after an interruption.
- If somebody changed a file or a setting since, the undo changes nothing and
  names it. From an edited file with a `Block` it takes only the block out.
- After an interruption the next command takes back only what the run wrote. What a
  person changed in the meantime stays. The command names it and stops, until the
  person has moved the file away or set the value back.
- A file with an access list or other attributes is not replaced, because a new file
  would lose them. The preview names them. No link in a folder on the way to a file
  is followed. On a Mac, `/etc`, `/var` and `/tmp` are read as `/private/etc` and so on.
- The record and the copies are in
  `/var/lib/agent-workstation-kit/parts/NAME/`, on a Mac in
  `/private/var/db/agent-workstation-kit/parts/NAME/`.

## 3. The safety timer

The parts never call the timer. They say two things, and the shared path does the
rest (`internal/guard/guard.go`):

- **`Want.Ways`**: the ways in that the change can block, `guard.PrivateNetworkSSH`,
  `guard.RemoteDesktop`, `guard.Console`. Without incoming access the list is empty
  and no timer runs. The undo has the same ways.
- **`CheckFiles` and `Reload`**: commands such as `/usr/sbin/sshd -t` and a reload
  of the service. They run after an apply, after an undo, after a restore by the
  engine and after a take-back. They can run again after a cut, so each must be
  harmless the second time.

```text
preview -> approval -> timer starts -> files, check, reload -> waits for a person
                                                                |
              confirmed over a NEW connection with the code <---+---> time is over
                                |                                       |
                              stays                    files back -> Settle: check, reload
```

- `managed` refuses an apply or undo with ways that no timer guards.
- **For tests:** `guardtest.Timer` stands in. `Apply` guards, `Confirm` keeps the
  change, `Expire` takes it back and then settles, `Off` is a timer that did not
  start. `TestAChangeThatCanShutYouOutNeedsTheTimer` shows it.
- **Session A builds:** the adapter from `internal/safetytimer` to `guard.Guard`;
  the take-back for administrators, which that branch refuses today; the job of
  the system; the reader of open connections; the call in the shared path around
  apply and undo; `Settle` after a take-back. Then `rootParts`
  (`cmd/wskit/root_engine.go:158`) passes the timer instead of `nil`, and the
  parts of B appear. Until then they say that they wait for the timer.

## 4. Files that everybody would touch

| Shared before | Your own place now |
|---|---|
| List of parts | `internal/cli/part_NAME.go` |
| Options in `--config` | `keys` in that file: `ssh.port` is `port` in `[ssh]`; lists become text with commas |
| Table of the parts | `registry/parts/NAME.toml`; [the page](../parts.md) is generated |
| Changelog | `changelog.d/NAME.md` |
| Page of the part | `docs/NAME.md`, which exists for most parts |
| System functions | One file per function, see point 6 |

- **Generated files:** the manual, the tables and `docs/parts.md`. On a conflict,
  take either side and run `make generate`. `help.golden` changes only with a new
  command or flag; the joiner writes it.
- **Only the joiner changes** `registry/units.toml`, `registry/presets.toml`,
  `registry/capabilities.toml`, `registry/sources.toml`, `README.md`, `AGENTS.md`,
  `docs/README.md`. Send the joiner your line.
- **Shared code has one owner:** `internal/managed` and `internal/cli/managed_part.go`
  session D, `internal/guard` and `internal/cli/root_parts.go` session A,
  `internal/cli/account_parts.go` session E, `internal/health` session F. Others
  ask the owner.

## 5. Health check, check of agent accounts, one command

All three ask each part the same (`internal/health/health.go`): `ID`, `Status`,
`VerifyCurrent`. `health.Ask` answers with `not-applied`, `in-place`, `changed`,
`failing`, `needs-administrator` or `unknown`, and what was found. A `managed.Unit`
has all three methods. Session E adds one adapter for account parts. `baseline`,
`power` and `indexing` get theirs from session F. In `managed.Options`, `Check` is
the place for what files do not show, such as a service that must run.

**`wskit setup`** (session F, with D):

- **Order:** the phases of the planner (`planner.Build`), which come from the
  catalog.
- **Preview of the whole:** without `--apply` it lists every part with its state
  and its changes, and every step of a person. It changes nothing.
- **What is done:** a part whose plan has no change. There is no file of its own
  about the progress, so the same command goes on after an interruption. An open
  run of a part is closed first, with the way that part has already.
- **Approval:** each administrator part shows its own preview at its turn and
  needs its own value. In a terminal the command asks for it; without one it stops
  with status 3 and prints the command.
- **Steps of a person:** it stops at a sign-in, a console check, a restart or
  another account, says who does what, and ends with status 3. If a check for the
  step exists, it goes on by itself the next time. Otherwise it asks again.
- **Size: 4 hours.** 1 hour for about 600 lines and 900 lines of tests, since
  planner, health and undo exist. 1 hour for test runs and repairs. 2 hours for one
  whole run on a new Ubuntu and one on a new virtual Mac, each interrupted at several
  steps. Those runs take the time, not the writing.

## 6. Access to the real system

These are missing or exist only as hooks in tests. The builder writes each once,
as a `contract.StateProvider` where it is a value, with a fake in
`internal/platform/platformtest`.

| Function | Built by, in `internal/platform/` | Used by |
|---|---|---|
| systemd: on, off, masked, running, reload | A, `linux/services.go`, 26 Dec | timer, `ssh`, `firewall`, `remote-desktop`, `workloads`, `resource-limits`, `packages` |
| launchd: the same | A, `darwin/services.go`, 26 Dec | timer, `ssh`, `vpn`, `mesh-vpn` |
| Open connections and their way in | A, `linux/sessions.go`, `darwin/sessions.go`, 26 Dec | timer |
| apt: installed, version, pin, install | C, `linux/apt.go`, 26 Dec | `packages`, `remote-desktop`, `mesh-vpn`, `workloads` |
| Homebrew: installed, install | C, `darwin/brew.go`, 27 Dec | `packages-user`, `tools`, `workloads` |
| Accounts and groups | D, `linux/accounts.go`, `darwin/accounts.go`, 27 Dec | `accounts`, `agentctl`, `workloads`, `audit-agent` |
| UFW, local networks, Avahi | B, `linux/firewall.go`, 27 Dec | `firewall` |
| Application firewall of the Mac | B, `darwin/firewall.go`, 27 Dec | `firewall` |
| Tailscale state | B, `meshvpn` unit, 28 Dec | `mesh-vpn`, `firewall`, `doctor` |
| NoMachine server | B, `remotedesktop` unit, 29 Dec | `remote-desktop` |
| Colima | D, `workloads` unit, 29 Dec | `workloads` |
| Snapshot tools | F, `snapshots` unit, 29 Dec | `snapshots` |
| Reports of `doctor` about the system | F, `doctor` unit, 27 Dec | `doctor` |

There already: names of the machine, sysctl, unit masks, memory limits, GNOME
settings, power and search index of the Mac (`internal/platform/linux`,
`internal/platform/darwin`). If you need a function before its day, use a fake
with the same methods and join after it.

## 7. Order of the days

| Evening | Joins, in this order |
|---|---|
| 24 Dec | This agreement, then the branch of E |
| 25 Dec | `git-identity`, `workspace`, `agent-settings` |
| 26 Dec | Timer with services, `packages`, `machine-identity`, `indexing` |
| 27 Dec | `packages-user`, `accounts`, `firewall`, `ssh`, `doctor` |
| 28 Dec | `tools`, `agentctl`, `mesh-vpn`, `mcp`, `resource-limits` |
| 29 Dec | `remote-desktop`, `workloads`, `snapshots`, `audit-agent` |
| 30 Dec | `vpn`, `browser-tunnel` |
| 31 Dec | The one command |

Before each evening, merge the joined version into your branch. Each part brings:

1. Tests that fail without it: the `journey` with `run` and `runCutOff`, or for an
   account part the tests of point 1.
2. Its page: what it changes, options, undo, what the undo leaves.
3. Its row in `registry/parts/`. What no test could show stands in `not_proven`.
4. Its changelog file.
5. A run in a virtual machine: state of the machine, apply, second apply without a
   change, cut and go on, undo, state again. The two states must be the same,
   except for what `Stays` names. Folders that the Kit made stay too.

A virtual machine cannot prove sleep, a power cut, disk encryption, Colima on a Mac,
a VPN sign-in, or the speed of a remote desktop. Those points stay in `not_proven`
until a real machine shows them.
