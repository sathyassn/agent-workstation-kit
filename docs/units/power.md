# Power unit: a Mac that stays awake and starts again

[Documentation home](../README.md) · [macOS setup](../03-macos-setup.md) · [After a power cut](../runbooks/after-power-cut.md)

The `power` unit (`EPC-010`, root scope, depends on `baseline`) changes two
macOS settings on a Mac that stands in one place and runs services all the
time. It also has a read-only check of whether the Mac comes back after a power
cut.

| Setting on wall power | Value | `pmset` name |
|---|---|---|
| Sleep after a time without use | `0`, never | `sleep` |
| Start again after a power failure | `1`, on | `autorestart` |

The display setting, battery settings and UPS settings stay as they are.

## Commands

| Command | What it does | Administrator |
|---|---|---|
| `wskit power plan` | Shows the current and the new values, and the same change by hand | No |
| `wskit power apply` | Previews the change, saves the plan and shows the approval value | Yes |
| `wskit power verify` | Checks both settings | No |
| `wskit power status` | Says whether the kit changed a setting, and whether somebody changed it since | Once the kit has changed a setting |
| `wskit power revert` | Previews the undo, saves its plan and shows the approval value | Yes |
| `wskit power comeback` | Checks whether the Mac comes back after a power cut | For the question about the disk |
| `wskit power explain` | Explains the unit and names its sources | No |

Without administrator rights, `wskit power apply` and `wskit power revert`
change nothing and exit with status 3. They print the command that an
administrator runs.

A person can also make the change by hand with the two commands that
`wskit power plan` prints. Write down the two commands under "To go back by
hand" first: the kit does not record values that it did not change.

## When it acts

It acts only when all of these are true:

- The machine is a Mac.
- `always_on_services` is on. A fixed workstation has it on by default.
- The Mac is not portable. A Mac with a battery is skipped, also when
  `always_on_services` is set to true.

Otherwise `wskit power plan` shows `power skipped.` and the reason.
`wskit power apply` names the reason and changes nothing. It exits with status 2
when the configuration or the kind of machine rules the unit out.

A setting that this Mac does not report is named and left alone. The kit does
not guess a value.

## Apply

An administrator first puts the program at the path below; see
[Install it for administrator steps](../runbooks/bootstrap-wskit.md#install-it-for-administrator-steps).

Apply the [baseline](baseline.md) before power. Without it, the preview works and
the second command below exits with status 2.

The first command shows the change and an approval value. The second one makes
the change. Replace `VALUE` with the approval value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit power apply
sudo /opt/agent-workstation-kit/bin/wskit power apply --apply --approve-plan VALUE
```

[What an approval value allows](baseline.md#what-an-approval-value-allows) says
when `wskit` refuses a value.

The unit first writes the earlier values to
`/private/var/db/agent-workstation-kit/power/earlier-values.json`. Then it sets
each value and reads it back, because `pmset` can end without an error and
change nothing. A run that fails puts the earlier values back.

A second run changes nothing. If somebody changed a value in between, the preview
shows it, and the approved run sets it again and keeps the first earlier value in
the record. If a value changes after the preview, the run changes nothing.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit power revert
sudo /opt/agent-workstation-kit/bin/wskit power revert --apply --approve-plan VALUE
```

Undo puts back the exact earlier values and then removes the record. It first
compares every setting. If one is neither the value the kit set nor the earlier
value, somebody else changed it: undo changes nothing, names the setting and
its values, and shows the command with which a person can go on.

The baseline cannot be undone while power is applied. Undo power first.

## After an interruption

A power cut or a restart can end an apply or an undo in the middle. Until that
run is closed, `wskit` refuses every other change of an administrator part with
status 4, and names the part and the command that goes on.

- **An undo was interrupted:** Run the same command again with the same value. It
  puts back what is left and closes the run. `power revert` shows the command.
- **An apply was interrupted:** Run `power apply` or `power revert` as a preview.
  It says that the apply was interrupted, and shows its own approval value. With
  this value the command puts back what the apply changed, closes it and does
  nothing else. If the apply had finished its work, the command only closes it.
  Then start again with the preview. A value from an earlier preview is refused.
- **Somebody changed a setting in between:** The command changes nothing. It names
  the present value and the value from before the kit, and shows the command that
  sets the earlier value. Run that one, and then the same command of `wskit`
  again. You can set your own value after that.
- **The command is interrupted too:** Run it again with the same value.

`power plan` runs without administrator rights and cannot read this journal, so
it does not mention an interruption.

## Check the return after a power cut

`wskit power comeback` changes nothing and answers five questions with `YES`,
`NO` or `NOT KNOWN`:

1. Does the Mac start by itself after a power failure?
2. Is disk encryption on?
3. Can at least one named person unlock the disk? This needs `sudo`, and the
   names under `accounts.people` in the configuration.
4. Is Remote Login on?
5. Has a person confirmed one cold start? The person writes the date as
   `cold_start_confirmed` under `[power]` in the configuration.

It prints counts and no account names, and no network details. Every report
says that a person must unlock the disk and sign in after each power cut.

| Exit | Meaning |
|---|---|
| 0 | Every answer is yes |
| 1 | At least one answer is no |
| 3 | No answer is no, and at least one is not known |

The steps for people are in [After a power cut](../runbooks/after-power-cut.md).

## Not proven yet

The automated tests use a made-up Mac and stand-ins for `pmset`, `fdesetup` and
`launchctl`. A run as administrator on a real Mac that stands in one place is
still needed before a final release.
