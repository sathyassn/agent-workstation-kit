# Heavy jobs on a Mac: wait when memory is short

[Documentation home](../README.md) · [Security and resource controls](../07-security-and-resources.md) · [macOS setup](../03-macos-setup.md)

macOS has no memory limit for a group of programs. When several agents each
start a full test at the same moment, the Mac can stand still. Put this command
in front of a heavy job, and the job starts only when there is room:

```bash
wskit resource-limits run -- make ci-check
```

Everything after `--` is the job. Its output and its exit code are passed on
unchanged.

## What happens at each memory level

macOS reports how short memory is as one of three levels.

| Level | A new heavy job | A heavy job that runs |
|---|---|---|
| normal | starts, if a place is free | runs |
| warn | waits | runs |
| critical | waits | the newest one is stopped |

- A job that waits says so and says why. The job that has waited longest goes
  first.
- A stopped job is asked to end (`SIGTERM`). Whatever is left of it after 10
  seconds is ended by force (`SIGKILL`), its children included.
- After a stop, the next job is stopped only when memory is still critically
  short 15 seconds later.
- Each `wskit resource-limits run` only ever stops the job it started itself.
  It never touches programs that were started in another way, but they do
  count towards the memory level.

## Together with the runaway watch

The [runaway watch](../runaway-watch.md) also stops programs when the whole Mac
is short of memory. It leaves heavy jobs to this command at first:

- For the first 60 seconds of a shortage it stops no program of a heavy job.
- If the shortage lasts longer, it can stop programs of heavy jobs too.
- If the runner of a job has ended, hangs, or cannot read the memory level, the
  watch does not wait.
- Its other limits always count for heavy jobs, for example its limit for the
  memory of one program (6 GiB on a worker by default).

When the watch stops a program of the job, the runner does not know it: the job
ends with its own exit code, not with 79. `wskit runaway-watch status` names the
program and the reason.

## Exit codes

| Code | Meaning | What to do |
|---|---|---|
| 75 | The job never started: there was no room within its wait limit | Run it again later, or allow a longer wait |
| 79 | The job was stopped because memory was critically short. It did not fail by itself | Run the same command again; it waits until there is room |
| 130 | The caller cancelled the job while it waited | Nothing; the job never started |
| 126, 127 | The program could not be started, or was not found | Correct the command |
| any other | The job's own exit code; 128 plus the signal number when a signal ended it | As without the runner |

A job can use these numbers for itself. The runner therefore also says in words,
on standard error, when it stopped a job or did not start it.

## Options

| Option | Default | Meaning |
|---|---|---|
| `--wait` | `30m` | How long the job may wait, for example `--wait 45m`. `--wait 0` does not wait at all |
| `--name` | the program's name | The name that other callers and the log see |
| `--quiet` | off | Do not say that the job waits. A stop is always reported |
| `--verbose` | off | Also say how many heavy jobs may run, and why |

## How many heavy jobs run at the same time

```bash
wskit resource-limits jobs
```

shows the memory level, the number with its reason, and the jobs that run and
wait. By default the number comes from the machine:

- by memory: the memory minus the reserve, divided by 8 GiB for each job. The
  reserve is 8 GiB plus 2% of the memory;
- by cores: the cores minus the reserved ones, divided by 4 for each job.

The smaller result counts, and it is at least 1. A Mac with 10 cores runs one
heavy job with 24 GiB and two with 32 GiB. The 8 GiB and the 4 cores for each job
are assumptions, not measurements.

To set the number yourself, use the machine profile:

```toml
[resources]
heavy_jobs = 2
```

`resources.reserve_fixed_gib`, `resources.os_memory_reserve_percent` and
`resources.reserve_cores` change the derived number too. The command reads the
profile from `--config FILE`. For one account you can also set the variable
`WSKIT_RESOURCES_HEAVY_JOBS`. To go back to the derived number, remove the
setting; the next heavy job uses it.

## Where the state is kept

There is no background service. The runners of one account share the folder
`~/.local/state/agent-workstation-kit/heavy-jobs` (or the same path below
`XDG_STATE_HOME`). Each runner holds a lock on its own file there. When a runner
ends in any way, also by a crash, macOS drops the lock, and the job no longer
counts.

`stopped-jobs.log` in that folder has a line for the start and the end of every
stop. The folder holds the names of jobs, never their arguments. You can delete
the folder when no heavy job runs.

## Limits

- **An agent sandbox can hide the memory level.** The runner then says so. It
  still limits the number of jobs, but it cannot stop its own job at the critical
  level. A sandbox that does not allow writing to the state folder keeps the job
  from starting (exit code 1).
- **Every account counts for itself.** The memory level is the same for the
  whole Mac, but the number of jobs is not shared between accounts.
- **A killed runner leaves its job behind.** When the runner itself is ended by
  force (`SIGKILL`), its job runs on, is no longer counted and is not stopped.
  Every other signal is passed on to the job.
- **A child that detaches completely can be missed.** The runner finds children
  in the job's process group and all their descendants. A child that left the
  group and whose parent had already ended before the stop is not found.
- **No input from the terminal.** The job gets an empty input instead. Input
  from a file or a pipe works.

## Linux

The same command works on Linux and starts the job at once. The memory group for
agent work holds the limit there; see
[security and resource controls](../07-security-and-resources.md).

A heavy job that starts another heavy job does not wait for itself: the inner
one starts at once and shares the place of the outer one.
