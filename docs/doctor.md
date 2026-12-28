# Doctor unit: the health check

[Documentation home](README.md) · [Parts of the kit](parts.md) · [Decision 0007](decisions/0007-health-check-reads-only.md)

`wskit doctor` asks every part of the kit how it is, and checks two things of the
machine itself. It changes nothing and writes no file.

```bash
wskit doctor
sudo /opt/agent-workstation-kit/bin/wskit doctor
```

- The first command checks the parts of your account. It names the parts that only
  an administrator can check.
- The second one checks the parts for the whole machine. It names the parts that
  belong to an account, because each account checks its own.
- `wskit doctor verify` is the same check. `--json` prints the same answers as one
  JSON object.

## How a part can be

| State in `--json` | Meaning | What to do |
|---|---|---|
| `in-place` | As the kit left it | Nothing |
| `not-applied` | The kit has not set it here | Nothing, or apply it |
| `waits-for-person` | The kit did its work, and a step of a person is open | Finish an undo that you began; otherwise do the step that the check names |
| `waits-for-check` | The part is as the kit left it, and a part that it depends on was undone since | Run the named check ([after an undo](setup.md#after-you-undo-a-part)) |
| `changed` | Somebody changed what the kit wrote | See the difference; set it again, take the part back, or keep the change |
| `failing` | Nobody changed anything, and a check of the part fails | Look at the named check |
| `needs-administrator` | Only an administrator can check it | Run the second command above |
| `needs-other-account` | Only the account of the part can check it | Run `wskit doctor` as that account |
| `not-available` | This system or this version has no such part | Nothing |
| `unknown` | The part could not be read | Look at the reason |

A part that cannot be read never ends the check. Each part has at most 20 seconds.
Every text that comes from a file or a tool is cleaned before it is printed, also in
`--json`: known forms of secrets are masked, and control characters become blanks. A
sign that nobody sees is shown as its number, such as `\u200d`, because it can be part
of the name of a folder.

## Checks of the machine

| Check | What it does |
|---|---|
| `doctor.system_support` | Warns 90 days before the vendor ends the support of the system. The dates are in `registry/platforms.toml`. Apple publishes no date, and the check says so |
| `doctor.var_crash` | Names crash reports in `/var/crash` on Ubuntu |

Their states are `ok`, `warning`, `failed`, `not_readable`, `not_known` and
`skipped`. A skipped check says nothing about the machine.

A `warning` is a hint about later. With nothing else the text says `good, 1 hint`, the
status is 0, and the outcome in `--json` is `ok`. `--json` lists each one in `hints`.

## Exit status

The most urgent answer decides.

| Status | Meaning |
|---|---|
| 0 | Nothing to do now. There can be a hint |
| 3 | A step of a person is open, or another account must check the rest |
| 1 | A check fails, or something could not be read |
| 6 | At least one part is not as the kit left it |

Without administrator rights the status is 3 as soon as one part can be checked by
an administrator only.

## What it does not check

- **An interrupted run:** The next preview of any part names a run that was cut off,
  and how to close it. The check cannot see that an undo is under way. So wherever a
  step of a person is open, it names the undo first.
- **The inside of an account part:** `verify` of the part checks more, for example
  `wskit shell verify`.
- **The whole machine:** The check asks the parts of the kit only. For an audit, a
  person runs the script from before:

```bash
sudo /bin/bash /opt/agent-workstation-kit/scripts/validate-host.sh AGENT_ACCOUNT
```

## Undo

There is nothing to undo, because the check changes nothing. `wskit doctor apply` and
`wskit doctor revert` say that and exit with status 2.

## Code that no command uses

`internal/units/doctor/unit.go` holds an older plan for this unit: reports as files,
a policy for the machine and a plan for restarts. No command calls it.
