# agentctl: work in the account of the agents

[Documentation home](README.md) · [Accounts](accounts.md) ·
[Accounts and access](04-accounts-and-access.md)

The part `agentctl` (`EPC-019`) installs the command `agentctl` on Ubuntu. With it, a
person opens a shell or a session of the agent account from their own account. Nobody
needs the password of the agent account. An administrator installs the part after
[packages](packages.md) and [accounts](accounts.md).

It works only with separate accounts (`topology = "separate"`). On a machine with one
account for everything it does nothing and says so. There is no such part for a Mac.

## Who may do what

The part `accounts` decides who is in which group.

| Group | Commands |
|---|---|
| `AGENT-operators` | `shell`, `start`, `attach`, `stop`, `keyring-unlock`, and those of the viewers |
| `AGENT-viewers` | `list`, `status`, `observe` |

```text
alice, in her own account
  |
  | agentctl shell acme-ws-001
  v
sudo asks the rule: is alice in agent-01-operators?
  |
  v
shell as agent-01, without administrator rights
```

- **Operators** can run every command as the agent account.
- **Nobody gets administrator rights**, and the agent account gets no rule for sudo at
  all.
- **The system log** names the person for each `status`, `shell`, `start`, `attach`,
  `observe`, `stop` and `keyring-unlock`: `journalctl -t agentctl`.

## What it changes

| Path | What it is |
|---|---|
| `/usr/local/bin/agentctl` | The command |
| `/usr/local/libexec/agentctl-session`, `agentctl-observe`, `agentctl-policy` | What runs as the agent account |
| `/etc/agentctl/target.conf` | The name of the machine, the agent account and its two groups |
| `/etc/sudoers.d/60-agentctl` | The rule for sudo |
| `loginctl enable-linger AGENT` | Programs of the agent account start with the machine and go on without a sign-in |

After the change, `visudo` checks the rule. If it refuses the rule, everything is put
back at once.

## Options

```toml
topology = "separate"

[accounts]
setup = "admin-01"
agent = "agent-01"
people = ["alice", "bob"]

[agentctl]
target = "acme-ws-001"
```

| Option | Meaning | Without it |
|---|---|---|
| `target` in `[agentctl]` | The name of this machine in the commands | The host name |
| `[accounts]` | The same table as for `accounts` | See [accounts](accounts.md#options) |

The part remembers the options of the last apply. The next commands need no file.

## Apply

The first command shows the change and an approval value. The second one makes the
change. Replace `VALUE` with the approval value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit agentctl apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit agentctl apply --apply --approve-plan VALUE
```

The preview stops with a reason when the agent account, a group, `tmux` or `zsh` is
missing.

**After an earlier setup** with `install-agentctl-linux.sh`: the preview names each file
that is replaced and where its copy is. A file `/etc/sudoers.d/60-agentctl-AGENT` stays as
it is, also after an undo. The preview names it, and an administrator can look at what it
allows.

## Use

```bash
agentctl shell acme-ws-001
agentctl start acme-ws-001 project-a claude
agentctl attach acme-ws-001 project-a
agentctl stop acme-ws-001 project-a
```

All commands are in [accounts and access](04-accounts-and-access.md#agentctl-commands).

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit agentctl revert
sudo /opt/agent-workstation-kit/bin/wskit agentctl revert --apply --approve-plan VALUE
```

- The rule goes first. Replaced files get their content from before.
- If programs of the agent account ran without a sign-in only because of this part, the
  undo turns that off. The system then stops its programs, also services of its own.
- While `tmux` sessions of the agent account run, the preview ends with status 3. End them
  first: `agentctl status TARGET` shows them, and `agentctl stop TARGET NAME` ends one.

After an interruption, run the same command again. It says what to do and puts back what
the interrupted run changed.

## Sources

- [sudoers](https://www.sudo.ws/docs/man/sudoers.man/) and
  [sudoers of sudo-rs](https://man.archlinux.org/man/extra/sudo-rs/sudoers-rs.5.en)
- [loginctl](https://www.freedesktop.org/software/systemd/man/latest/loginctl.html)
