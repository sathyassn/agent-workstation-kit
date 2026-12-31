# Switch a Linux workstation to a named agent account

[Documentation home](../README.md)

This runbook moves the agents on one Ubuntu workstation from the person's
own login to one named agent account, `agent-<person>`. Afterwards the agents
push, open pull requests and land tasks on their own. They cannot change the
operating system or the network, and the person keeps full control.

It is also the rehearsal: each root scope ends at a stop point with its check,
and a failed check stops the switch before the next scope. It takes about
three hours, most of it waiting on checks and sign-ins.

Examples use the person `alice`, the agent account `agent-alice`, the
admin account `admin-01`, an old unused agent account `agent-01` and the host
`acme-ws-001`. Real names live in the private fleet repository. The design is
in the [minimal agent account plan](../plan/minimal-agent-account.md).

## Owner of each step

Agents do every step unless a rule makes it the person's. Each person step
names that rule:

| Rule | Where |
|---|---|
| R1. Root runs only when a person hands it over; the agent account has no sudo by design | kit `AGENTS.md` section 3, "No root unless handed over"; plan goal G1 |
| R2. A person signs in to vendors and handles MFA | kit `AGENTS.md` section 3, "Stop for a person before ... vendor sign-in" |
| R3. An agent never collects a secret | kit `AGENTS.md` section 6, "Never collect the secret yourself" |
| R4. Destructive cleanup and account changes stop for a person | kit `AGENTS.md` section 3, "Stop for a person before ... account creation ... destructive cleanup" |
| R5. A person merges every pull request, including the private fleet's | kit `AGENTS.md` section 7; the workspace rule "Only the operator merges into main" |
| R6. An agent cannot grant itself authority | workspace contract, "Act within authority" |
| R7. Console, firmware and reboot steps are the person's | kit `AGENTS.md` section 3, "Hand over ... console and reboot steps" |

## Before the switch (agents, the day before)

1. Every agent on the host pushes its unpushed work and records which
   worktrees it had. The switch clones fresh copies, so anything left only in
   the person's home stays there, unused.
2. The fleet profile for `acme-ws-001` changes `accounts.agent` to
   `agent-alice`, in a pull request to the private fleet repository.
   `fleetctl.py validate machines/acme-ws-001.toml --ready` passes.
3. The agent exports the execution plan from the merged profile and prepares
   the user files for step 12 (below) as a reviewable folder.

Person: merge the kit pull request and the fleet pull request (R5).

## The switch

Each root step is one command for `admin-01`. The agent prepares it, shows
the preview, and runs the check after it.

### 1. Stage the reviewed kit (person, R1)

Stage the merged kit to `/opt/agent-workstation-kit` and the plan to
`/opt/agent-workstation-fleet/plans/execution-plan.json`, root-owned, as
[resumable setup](resumable-setup.md) describes. The agent prepares the
exact commands.

Check (agent): the staged tree matches the merged commit. The executor also
refuses a staged copy that is not root-owned.

### 2. Retire the unused agent-01 (person, R1 and R4)

The agent first shows that `agent-01` is unused: no processes
(`pgrep -l -u agent-01` prints nothing), no linger, and nothing in its home
that is not a default file.

```bash
sudo loginctl disable-linger agent-01
sudo /usr/bin/rm -f /etc/sudoers.d/60-agentctl-agent-01
sudo /usr/sbin/userdel agent-01
sudo /usr/sbin/groupdel agent-01-operators
sudo /usr/sbin/groupdel agent-01-viewers
```

`userdel` leaves the home folder in place. Remove it later, once nothing has
missed it.

Check (agent): `id agent-01` fails, and `visudo -c` passes.

**Stop point.** A failure here stops the switch; nothing else has changed yet.

### 3. Packages scope (person, R1)

Preview, then apply after reading it:

```bash
sudo /bin/bash /opt/agent-workstation-kit/scripts/setup-workstation.sh run --plan-file /opt/agent-workstation-fleet/plans/execution-plan.json --scope packages
sudo /bin/bash /opt/agent-workstation-kit/scripts/setup-workstation.sh run --plan-file /opt/agent-workstation-fleet/plans/execution-plan.json --scope packages --apply --approve-plan ID --confirm-target acme-ws-001 --execution-context host --journal /PRIVATE/ROOT_OWNED_DIRECTORY/setup.json
```

`ID` is the execution plan ID that the preview prints.

Check (agent): `PASS base live postconditions`, and `dpkg-query -W
gnome-keyring` prints a version.

**Stop point.**

### 4. Machine scope: accounts, remote hardening, agentctl (person, R1 and R4)

Same two commands with `--scope machine`, then one more root command for the
projects folder:

```bash
sudo /usr/bin/install -d -o agent-alice -g agent-alice -m 0700 /srv/work
```

The identity and workloads phases are already applied and show no change.
The scope creates `agent-alice` and its
`-operators` and `-viewers` groups, sets every interactive home to `0700`,
installs the polkit rule, denies SSH to `agent-alice`, and installs agentctl
with `use_pty` in its sudoers drop-in.

Check (agent):

- `PASS accounts`, `PASS remote-hardening` and `PASS agentctl live
  postconditions`.
- The home folders of `agent-alice`, `alice` and `admin-01` each show mode
  `700` (`stat -c '%a %U'` on each).
- `visudo -c` passes, and the drop-in has `Defaults>agent-alice use_pty`.
- Plan gate 3: as `agent-alice` (through `agentctl shell acme-ws-001`),
  `pkcheck --action-id org.freedesktop.login1.power-off --process $$`
  reports "Not authorized", and so do the network, packages and
  `systemd1.manage-units` actions.

**Stop point.**

### 5. Resources scope (person, R1)

Same two commands with `--scope resources`. This caps `agent-work.slice` and
the agent's whole `user-<uid>.slice`, and turns on linger for `agent-alice`.

Check (agent): `PASS resources live postconditions`;
`systemctl show user-$(id -u agent-alice).slice -p MemoryMax` matches the
preview; `loginctl show-user agent-alice -p Linger` is `yes`.

**Stop point.**

### 6. Agent scope (agent account, through agentctl)

The agent scope runs as `agent-alice`. The person opens the shell once (R1:
the agent account has no other way in yet), then an agent continues:

```bash
agentctl shell acme-ws-001
```

Inside: the shell and user-tooling phases, previewed then applied.

Check: `PASS shell` and `PASS user-tooling live postconditions`.

### 7. Keyring password (person, R3)

From the person's own shell (`alice`), not inside `agentctl shell`: the agent
account has no sudo, so `agentctl` does not run there.

```bash
agentctl keyring-unlock acme-ws-001
```

The person chooses the password at the hidden prompt. The first unlock
creates the keyring with it. Keep it in the approved vault.

Check (agent): `busctl --user status org.freedesktop.secrets` succeeds in
`agentctl shell`.

### 8. Forge tokens (person, R2 and R3)

Create the tokens as the plan's section 4 lists them: one GitHub
fine-grained token per resource owner, and one GitLab personal access token
with `api`, each for one year. Then, in `agentctl shell acme-ws-001`:

```bash
gh auth login --hostname github.com --git-protocol https --with-token
glab auth login --hostname gitlab.com --stdin --use-keyring
gh auth setup-git
```

Paste each token at its prompt and end with Ctrl-D. Newer glab releases
use the keyring by default and have no `--use-keyring`; if glab refuses the
flag, run the same line without it.

Check (agent): `gh auth status` and `glab auth status` pass, and
`setup-workstation.sh doctor` shows no plain-file token and each expiry.

### 9. Model sign-ins (person, R2)

In `agentctl shell acme-ws-001`, sign in Claude, Codex and Grok once each,
by device flow.

### 10. Hand the account to an agent (person, R1)

Only an operator can start a session in the agent account.

```bash
agentctl start acme-ws-001 setup claude
```

From here an agent inside `agent-alice` does steps 11 and 13.

### 11. Agent setup inside the account (agent)

- Git identity: author stays the person's forge identity; committer
  `git config --global committer.name agent-alice` and
  `git config --global committer.email agent-alice@example.invalid`.
- `/srv/work/<project>`: a fresh clone of each project, inside the `0700`
  folder from step 4.
- Orca: `orca serve --supervise` and its terminal daemon as user services,
  enabled, so linger starts them at boot. The terminal daemon's unit sets
  `Slice=agent-work.slice`, so every Orca terminal and agent CLI runs under
  the agent-work ceiling and its oomd policy; the server itself stays in the
  user manager's own slice, so oomd never takes it down with a runaway
  build. Pair the host as before.
- GitLab: mark the project CI variables protected, so a work-branch pipeline
  gets no secrets (`glab variable update --protected`).

Check: `systemctl --user is-active` for the Orca units; one fresh clone per
project; `git var GIT_COMMITTER_IDENT` shows `agent-alice`; the resources
audit reports no agent process outside `agent-work.slice`.

### 12. Standing approval and merge deny rules (person, R6)

An agent cannot write its own grant of authority. The person copies the
reviewed files from step 3 of the preparation, in `agentctl shell`:

- `~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md` and Grok's user file: the
  standing approval to push work branches, open pull requests and merge
  requests to `main`, run `work claim` and `ids sync`, and land tasks on
  their lines. Never to merge into `main`.
- `~/.claude/settings.json`: `permissions.allow` for `glab mr create`,
  `view` and `list`; `permissions.deny` for `Bash(gh pr merge:*)` and
  `Bash(glab mr merge:*)`.
- `~/.codex/rules/`: a `forbidden` prefix rule for `gh pr merge` and
  `glab mr merge`. Grok has the standing instruction only.

### 13. Reboot and gates (person for the reboot, R7; agent for the gates)

The person reboots and runs `agentctl keyring-unlock acme-ws-001` once.
The agent then proves the plan's five gates:

1. From a sandboxed Claude session and a sandboxed Codex session on the
   agent account: push a work branch and run `gh pr create --draft`, with
   no prompt. `git fetch` works under the project's own policy.
2. A fresh session pushes and opens a pull request without asking, and
   refuses `gh pr merge` and `glab mr merge`.
3. `pkcheck` "Not authorized" for each polkit action (done in step 4).
4. After the reboot and one unlock: `gh auth status` and `glab auth status`
   pass; Orca and its terminal daemon are running.
5. `/proc/<pid>/cgroup` shows `user-<uid>.slice` for the Orca server, and
   `user-<uid>.slice/.../agent-work.slice` for an Orca terminal, an agent CLI
   and `agentctl shell`.

If gate 4, or the check in step 7 or 8, fails, the keyring does not work
headless on this host. The person has approved this fallback: in
`agentctl shell acme-ws-001`, sign in again without the keyring, so each
token sits in its CLI's own config file inside the agent's `0700` home.

```bash
gh auth login --hostname github.com --git-protocol https --with-token --insecure-storage
glab auth login --hostname gitlab.com --stdin --insecure-storage
gh auth setup-git
```

An older glab without `--insecure-storage` stores the token in its config
file when the line runs without that flag.

The doctor then fails on the plain-file token. That failure is expected and
stays until the keyring is fixed and the tokens move back into it. Record
the fallback in the host's private record.

### Optional: firmware power mode (person, R7)

If the person chooses it, set the firmware power mode at the console.

## Undo

- Resources: `apply-resource-policy-linux.sh --agent agent-alice --revert --apply`
  as root, from its receipt.
- The polkit rule: remove `/etc/polkit-1/rules.d/10-agent-workstation-deny.rules`.
- Tokens: revoke them on the forge; this takes effect at once.
- The account: `agentctl stop` each session, then from `admin-01`
  `systemctl stop user@<uid>.service`. This ends every program in these sessions and in
  the service. Save the work there first.
