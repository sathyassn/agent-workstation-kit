# Resource limits unit: agent work cannot take the whole machine

[Documentation home](../README.md) · [Parts of the kit](../parts.md) · [Security and resources](../07-security-and-resources.md)

The `resource-limits` unit (root scope, depends on `baseline`) puts one limit around
all agent work of one account on Ubuntu. The system, the desktop and SSH stay usable
when agents need more than the machine has.

The part sets the limit. The part `agent-placement` starts the agents inside it.
Without `agent-placement`, agents run beside the limit, and the check names them.

## What it changes

| What | Value without options | Where |
|---|---|---|
| Memory for agent work | All memory minus a reserve: 8 GiB with a desktop, 2 GiB without, plus 2% | `/etc/systemd/user/agent-work.slice` |
| Slowing down before that limit | A tenth below it, at most 8 GiB below it | The same file |
| Processor | All cores minus 2 to 4, and less weight than the desktop when both want them | The same file, and `/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf` |
| Tasks | 128 for each GiB of memory, between 4096 and 16384 | The same file as the memory |
| Swap for agent work | A quarter of the swap, at most 8 GiB | The same file |
| Ending work before the memory runs out | `systemd-oomd` is on, and acts on agent work only | Two files `99-agent-workstation-kit.conf` below `/etc/systemd/system/` |
| Swap use of the system (`vm.swappiness`) | 10 with swap on the disk, 100 with zram, unchanged without swap | `/etc/sysctl.d/60-agent-workstation-swap.conf` and the running system |
| Compressed swap in the memory (zram) | A quarter of the memory on a notebook, otherwise unchanged | `/etc/systemd/zram-generator.conf.d/50-agent-workstation-kit.conf` |
| `/tmp` | On the disk instead of in the memory | `tmp.mount` is masked |

- **`/tmp` from `/etc/fstab`:** The kit leaves the line of a person alone. It moves the
  temporary files and caches of the agent account to its home folder instead, with
  `/etc/profile.d/60-agent-workstation-tmp-cache.sh`. Login shells of `sh` and
  `bash` read that file; `zsh` does not.
- **Without `systemd-oomd`:** The preview says so. The kernel then ends agent work at
  the limit.
- **Free space:** The preview and the check name each disk with less than 10% free
  space, with commands that clean up. This is a warning and never a failure.

`/tmp` and zram change with the next restart. Everything else works at once, also in a
session that is open. Programs that run already stay where they are until they start
again.

## Options

They stand under `[resources]` in the file for `--config`. The part remembers them, so
nobody repeats them.

| Option | Meaning |
|---|---|
| `reserve_fixed_gib` or `os_memory_reserve_percent` | What stays for the system |
| `memory_max_gib` or `memory_max_percent` | The limit itself |
| `memory_high_gib` or `memory_high_percent` | From where agent work is slowed down |
| `allow_small_reserve` | `true` accepts a limit that leaves less than the reserve |
| `reserve_cores`, `cpu_weight` | Cores that stay free; weight against the desktop (100) |
| `oomd`, `oomd_pressure_percent` | `off` leaves `systemd-oomd` alone; the pressure from which it acts, 60 |
| `swap_max_gib` or `swap_max_percent` | Swap for agent work; `0` for none |
| `swappiness` | `auto`, `keep` or a number from 0 to 200 |
| `zram_percent` | Part of the memory; `0` leaves zram alone |
| `tmp` | `auto`, `disk`, `redirect-caches` or `keep` |
| `tmp_cache_dir` | The folder for `redirect-caches` |
| `disk_free_floor_percent` or `disk_free_floor_gib` | From where the check warns; `0` percent never warns |

The account comes from `[accounts]`: `agent` with a separate account for agents,
`setup` with one account for everything. Without the file it is the account that
called `sudo`.

```toml
[accounts]
setup = "lab"

[resources]
memory_max_gib = 24
tmp = "keep"
```

## Apply

```bash
sudo /opt/agent-workstation-kit/bin/wskit resource-limits apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit resource-limits apply --apply --approve-plan VALUE
```

The first command shows the limits for this machine, why they have this size, each
file and setting, and the approval value.

The preview names what a person settles first, and then nothing can be approved:

- The account does not exist, or the machine has too little memory.
- A file of the account below `~/.config/systemd/user` or `user.control` would win over
  the limits.
- A file with one of the names above exists, and the kit did not write it. The scripts
  of version 0.2 wrote some of them. Keep what you need, and move the file away.

## Check

`wskit resource-limits verify` compares the limits in effect with the wanted ones, as
soon as the account has a session. It also names agent programs beside the limit,
little free space, and what waits for a restart.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit resource-limits revert
sudo /opt/agent-workstation-kit/bin/wskit resource-limits revert --apply --approve-plan VALUE
```

- The files of the kit are removed, and `systemd-oomd`, `vm.swappiness` and `tmp.mount`
  go back to their state from before the first apply.
- The limits end at once. `/tmp` and zram go back with the next restart.
- Empty folders that the kit made stay.
- If somebody changed one of the files or settings, the undo changes nothing and names
  it.
