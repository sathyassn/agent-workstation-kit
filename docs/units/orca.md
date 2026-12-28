# Orca unit: install Orca on a Mac, start it at sign-in and check its terminals

[Documentation home](../README.md) · [macOS setup](../03-macos-setup.md) · [Agent placement unit](../agent-placement.md)

The `orca` unit (`EPC-013`, agent scope, depends on `agent-placement`) sets up
the Orca desktop app for one account on a Mac. It needs no administrator
rights. No preset selects it.

## What it does and what a person does

| Part | Who | How one sees it |
|---|---|---|
| Orca in the version the profile names | the command | `PASS orca-app`, `PASS orca-version` |
| Start at sign-in, at normal priority | the command | `PASS orca-start`; after the next sign-in `PASS orca-priority` |
| The terminal shell `agent-work-shell` in Orca's settings | a person | `PASS orca-terminal` |
| Pairing with another computer | a person | the other computer shows "Connected" |
| Questions macOS asks | a person | the printed step names the button |

Orca has no command for its terminal shell. The setting lives in Orca's own
data folder. The kit never reads, changes or copies that folder, the sign-in
or a pairing link.

## Settings

Write them into the file for `--config`:

```toml
purpose = "agent-host"

[orca]
version = "1.4.321"
sha256 = "THE VALUE FROM THE RELEASE PAGE"
start_at_login = true
```

| Setting | Default | Meaning |
|---|---|---|
| `orca.version` | none | The exact version. Without it the command installs nothing; it checks the Orca that is there and prints the steps |
| `orca.sha256` | none | The SHA-256 of the maker's `.zip` file for this Mac's processor type. Required with a version |
| `orca.start_at_login` | on for an agent account (`separate` topology), off on your own Mac (`single`) | Whether Orca starts at sign-in |

To find the SHA-256, open the version on the
[release page](https://github.com/stablyai/orca/releases) and copy the value
beside `Orca-VERSION-arm64-mac.zip` (Apple silicon) or `Orca-VERSION-mac.zip`
(Intel).

On your own Mac, Orca connects to the computers that run the agents. It need
not start by itself, and the command prints only the steps for that side.

## Commands

Run them as the account that uses Orca, in an ordinary terminal and without
`sudo`. An agent sandbox can hide the process list and the signature check;
the command then installs nothing, or reports `UNKNOWN`.

Give the same `--config` to every command except `revert`. Without it, the
command compares the account with the defaults for your own Mac.

| Command | What it does |
|---|---|
| `wskit orca plan --config FILE` | Shows the settings and the changes |
| `wskit orca apply --config FILE` | Shows the changes, the checks and the steps for a person |
| `wskit orca apply --config FILE --apply` | Downloads, checks and installs Orca, and writes the start entry |
| `wskit orca verify --config FILE` | Checks everything and prints what is left |
| `wskit orca revert` | Shows what would be removed |
| `wskit orca revert --apply` | Removes the start entry and the app the kit installed |

Exit codes: 0 done, 1 failed (such as a refused download), 2 refused, 3 a
person must act, 4 an earlier run was interrupted, 6 something on disk is not
as requested, or somebody edited the start entry. An edited start entry stays:
keep what you need from it, move it away and run the command again.

## How the app is installed

1. The `.zip` of the named version comes from the maker's release page into
   the kit's private state folder.
2. Its SHA-256 must be the one in the profile. A different file is deleted.
3. The unpacked app must carry the signature of Orca's maker and pass the check
   macOS makes before it opens an app. Its version must be the named one.
4. One rename moves it to `~/Applications/Orca.app`. If something with that name
   has appeared in the meantime, it stays and the command stops.

An interrupted download or check can be repeated with the same command. An
interruption in the short moment in which files are changed blocks the next
apply and revert with exit 4. `wskit resume --restore-only` then names the saved
copies and the steps to put them back by hand; see
[the runbook](../runbooks/converge-existing-host.md), step 4.

An Orca that is already in `~/Applications` or `/Applications` stays, also in
another version. The check then says which version is there. To change it, use
Orca's own update, or name the installed version in the profile.

## The start entry

`~/Library/LaunchAgents/wskit.orca.plist` opens Orca as a double click would.
Orca runs at normal priority; only its terminals run lower. When another start
entry already names Orca, the kit writes no second one and the check says
which entry it is. An entry made in System Settings under "Open at Login" is
not visible to the check.

## The terminal check

The check looks for the newest terminal that Orca opened and reads its nice
level and priority. Nice 5 or more and priority 20 or lower pass. With the
shell hook of `agent-placement` on, a terminal can also pass without the
setting in Orca. Older terminals keep their shell and are only counted.

## Undo

Revert removes the start entry and the app, when the kit installed it. It
refuses while Orca runs. Orca's settings, its sign-in and its pairings stay;
the command prints the steps for them.

`wskit revert --to baseline` does not undo Orca, because its record holds the
start entry and not the app. It stops and names `wskit orca revert`. Run that
first, then undo the rest.

## Not in this version

- Linux.
- `wskit setup --unit orca`. An exported plan does not carry the `[orca]`
  settings.
