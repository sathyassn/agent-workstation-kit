# Run a repository's own full test and keep the result

[Documentation home](README.md) · [Validation and operations](09-validation-and-operations.md)

A machine is ready when an agent does real work on it and the full test of a
repository passes. `wskit repository-test` runs that test and keeps a record.

## Run it

Run it as the account that works on the repository, not as root:

```bash
wskit repository-test run FOLDER --config machines/HOST.toml
wskit repository-test run FOLDER --config machines/HOST.toml --apply
```

1. The first command shows the repository, the commit, the test command, who
   named it, the time limit and where the result goes. It runs nothing and
   writes nothing.
2. The second command runs the test, shows its output and keeps the result.

`FOLDER` is the top folder of the repository.

| Exit status | Meaning |
|---|---|
| 0 | The test passed on a clean, unchanged commit |
| 1 | The test failed, reached the time limit, could not start or was stopped for lack of memory, or its result does not count. The label in the output says which |
| 2 | Nothing was run: a preview, a refused folder, or no known test command |
| 130 | You interrupted the test |

A preview ends with 2, so that a script that forgets `--apply` never takes it
for a passed test.

## Who names the test command

| Order | Source | Command |
|---|---|---|
| 1 | The machine profile given with `--config` | The entry for this repository in `tooling.repository_tests` |
| 2 | `.codeflow/test-config.json` in the repository, with at least one enabled target | `codeflow test --mode full` |

If neither names a command, `wskit` stops and shows an example. It never
guesses from a `Makefile` or another file.

```toml
[tooling.repository_tests]
"github.com/acme/widgets" = "make ci-check"

[tooling.repository_test_time_limits]
"github.com/acme/widgets" = "90m"
```

- The name on the left is the address of the `origin` remote without scheme,
  user, port and `.git`. The preview shows it.
- The command is split at spaces and started directly, without a shell. Quotes,
  variables, pipes and `&&` are refused. Put a longer command in a script or a
  make target of the repository.
- The command runs in the repository folder with your environment. Only
  variables that point git at another repository, such as `GIT_DIR`, are
  removed.
- There is no time limit unless the profile has one or you add
  `--time-limit 90m`. Yours wins. When the time is over, the test and the
  processes it started are stopped.

## When a result does not count

The record says `counts: false`, and the reason, when:

- the folder had changes or new files before the test;
- the commit changed during the test;
- the test changed or created files that git does not ignore;
- git was told not to report changes in some files;
- the output could not be saved completely.

`wskit` compares the folder before and after the test. It does not see a change
that was undone before the test ended, and it does not report files that git
ignores.

## When memory is short

On a Mac, two parts of the kit can stop a test because of its memory:
[`wskit resource-limits run`](units/heavy-jobs.md) and the
[runaway watch](runaway-watch.md). `wskit repository-test` looks into their logs.
When one of them stopped the test, or a program of it, the result is
`STOPPED FOR LACK OF MEMORY` and not `FAILED`, with the reason. In `record.json`
the outcome is `stopped-for-lack-of-memory`. Such a result says nothing about the
commit and never counts. Run the test again when more memory is free.

The test starts at once, also when memory is short. To make it wait for room,
name the runner in the profile:

```toml
[tooling.repository_tests]
"github.com/acme/widgets" = "wskit resource-limits run -- make ci-check"
```

- The time that it waits counts towards the time limit.
- When the time limit ends such a test and the test ignores the request to end,
  a part of it can go on running.
- The runner is recognised as the test command itself, or as the command that
  started `wskit repository-test`. A runner that a script starts somewhere inside
  the test is not recognised: the result is then `FAILED`.

## Look at the results

```bash
wskit repository-test results
wskit repository-test results FOLDER --last 3
```

They show the newest results first, ten unless you say otherwise. `NOT FINISHED`
means that the test is still running, or that `wskit` was stopped before the
test ended. Run the test again in that case.

Each run has its own folder below
`~/.local/state/agent-workstation-kit/repository-tests/` (or below
`XDG_STATE_HOME`), which only your account can read:

| File | Content |
|---|---|
| `record.json` | Repository, commit, tree, whether the folder was clean, command, start, length, exit code, whether the result counts, system version, processor type, cores and memory. It does not name the machine |
| `output.log` | Everything the test wrote, unchanged. If a test prints a secret, it is in this file |

`wskit` never deletes a result. To remove one, delete its folder.

With `--json`, the result is one JSON object on standard output. The output of
the test is then only saved, not shown.

## Limits of this version

- The test starts at once. It waits for memory only when the profile names the
  runner; see [When memory is short](#when-memory-is-short).
- The test runs with every right of your account. Run only repositories you
  trust.
