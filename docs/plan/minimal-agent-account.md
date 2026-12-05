# Plan: a minimal agent account

[Documentation home](../README.md)

Agents get their own OS account on a workstation. They cannot change the
operating system or the network, and they can do more on their own: push,
open pull requests, land tasks. The person keeps their own login and full
control of the machine. This replaces the earlier per-person agent-account
plan, which the owner dropped as too complex to maintain.

Status: K0 to K6 are built for Linux; the
[switch runbook](../runbooks/agent-account-switch-linux.md) applies them to
one host. The Mac unit is later. Examples use the person `alice`,
the agent account `agent-alice`, the admin account `admin-01` and the Linux
host `acme-ws-001`. Real names live in the private fleet repository. The
walk-through of daily scenarios is in the
[stress test](minimal-agent-account-stress-test.md).

Every item serves at least one of these goals, and is cut otherwise:

- **G1:** agents cannot break the OS or the network.
- **G2:** agents can do more without the person.
- **G3:** clean identity: the person is the author, and the agent is the
  committer.
- **G4:** a smaller blast radius when an agent makes a mistake.

The threat is a mistaken agent, not a hostile one. The four topics stay
separate: accounts and machine (sections 1, 2, 5, 7), sign-ins (4), CodeFlow
holds (6) and Orca (3).

## 1. Accounts

```text
 alice (person)            agent-alice (agents)          admin-01 (sudo)
 ----------------------    ---------------------------   ----------------
 own desktop, SSH, files   owns /srv/work; runs Orca,    installs, root
 full control              the agent CLIs and bots       scopes, accounts,
 enters the agent with     no sudo, no password login,     firewall
   agentctl or Orca          linger on, capped
```

- `agent-alice` has no sudo, a locked password, and `DenyUsers` in sshd, as
  the kit sets today. Linger is on, so its services start at boot. (G1, G4)
- One root-owned drop-in caps the account's whole `user-<uid>.slice`: memory,
  CPU and tasks (K3). That covers Orca, its terminals, shells and every user
  service. `agent-work.slice` stays inside it for oomd. (G1)
- The person enters the agent's account with `agentctl shell` or `agentctl
  attach`, or through a terminal opened in Orca. All of these run as the
  agent.

## 2. Projects: one copy, owned by the agent

- Each project has one checkout, under `/srv/work/<project>`, owned by
  `agent-alice`, mode `0700`. Task worktrees sit in each project's
  `.worktrees/`. (G4)
- The person edits through the agent: an Orca terminal or editor, or
  `agentctl shell`. Their own editor and file manager serve their own files.
- The person's own git refuses agent-owned repositories, because their config
  sets no `safe.directory`. This needs no setup.
- Homes are `0700` (K4).

## 3. Orca

- One Orca runtime, as `agent-alice`: `orca serve --supervise` as a systemd
  user service, plus the terminal daemon that a supervised server needs. It
  starts at boot through linger. Every terminal and bot runs as the agent.
  (G2, G4)
- The terminal daemon runs in `agent-work.slice`, so terminals and agent
  CLIs stay under its ceiling and oomd policy. The server stays outside it,
  so oomd never stops Orca along with a runaway build. (G1)
- Today's pairings stay. The Chief stays one bot.

## 4. Sign-ins: the person's forge user, separate tokens

| Forge | Token on the person's user | Scope | Expiry |
|---|---|---|---|
| GitHub | fine-grained, one per resource owner (the personal account, or one organisation) | selected repositories; Contents, Pull requests and Issues read/write; Actions and Commit statuses read (and Checks read, where GitHub offers it for these tokens); Metadata read. No Administration, no Workflows | 1 year (GitHub's default cap: 366 days) |
| GitLab | personal access token | `api`, which also covers git over HTTPS | 1 year (GitLab's default cap: 365 days) |

- The tokens sit in the agent account's keyring. `gh` and git's credential
  helper use them on GitHub, and `glab` (keyring storage) and git on GitLab.
  No forge token sits in a plain file, which makes it less likely that a
  mistaken agent copies one into a log or a commit. `gh auth token` can
  still print it. The keyring is the
  owner's choice. The doctor fails if a token appears in `gh` or `glab`
  config files (K6).
- If the keyring does not work headless on a host, the owner has approved
  a fallback: the tokens sit in each CLI's own config file in the agent's
  `0700` home until the keyring is fixed, and the doctor's failure stays
  visible meanwhile (runbook step 13).
- The model CLIs (Claude, Codex, Grok) are signed in once, by device flow,
  in `agentctl shell`. Their sign-ins live in the agent's home, in each
  CLI's own files.
- A host that touches more than one GitHub owner needs one token per owner,
  with the git credential helper scoped per owner URL. Today each host
  touches one owner.
- Commits, PRs and MRs show the person as author. The committer is
  `agent-alice <agent-alice@example.invalid>`, set with git's
  `committer.name` and `committer.email`. The email contains no host name.
  (G3)
- Workflow changes: with no Workflows permission, GitHub refuses any push
  that touches `.github/workflows/`. GitLab has no such permission. There,
  the person marks CI variables as protected, so a pipeline on a work branch
  gets no secrets.
- The person cannot approve their own PR. The merge is their review: a rule
  that requires approval needs a second reviewer, or a bypass for the
  person.
- Merging needs Contents and Pull requests write, which the token has. So
  "only the person merges" rests on CodeFlow's guard (section 6). That stops
  a mistaken agent. On GitLab, the token carries the person's powers, and
  approval rules are the control, as accepted today.
- If the organisation requires owner approval of fine-grained tokens, an
  owner approves the token once.
- The doctor warns 14 days before a token expires (K6).

## 5. Machine safety

- **polkit (K1).** A rule denies these actions to `agent-*` accounts only:
  network, DNS, systemd system units, packages, users, disks, power and
  time. Everything else falls through to the defaults, so the person keeps
  full control. The `pkcheck` gate runs first. The rule stays even where the
  defaults already refuse, in case the agent ever holds a session. (G1)
- **The agentctl sudoers drop-in (K2):** `Defaults use_pty`, so a leftover
  process cannot keep the person's terminal, and `env_delete` for
  `DISPLAY`, `XAUTHORITY` and `KRB5CCNAME`, which the original sudo keeps
  even under `env_reset`. (G1, G4)
  - Ubuntu 26.04 uses sudo-rs. It runs commands in a pty by default and
    always applies `env_reset`. Its sudoers grammar has `use_pty` but no
    `env_delete`. The Linux host's `/etc/sudoers` sets no `use_pty`.
  - The kit writes `use_pty` explicitly on every host, scoped to the agent
    as the target user. It writes `env_delete` only where `sudo --version`
    shows the original sudo, so `visudo -c` passes on both.
  - The host's kernel already refuses terminal injection
    (`dev.tty.legacy_tiocsti = 0`).
- **Homes `0700`** (K4).

## 6. CodeFlow holds for the agent account

Findings from CodeFlow's source and live checks on the person's Mac:

- CodeFlow has **no machine-local override**. Policy comes only from the
  landed default branch, and no check uses the OS account.
- **Push, PR, `work claim` and `ids sync` are not CodeFlow rules.** The
  harness settings allow them. The operator's standing instruction holds
  them, along with the kit's rule "no pushing or opening a pull request
  without explicit approval".
- So the lift is the **owner's standing approval, written in the agent
  account's own user-level instructions** (`~/.claude/CLAUDE.md`,
  `~/.codex/AGENTS.md`, and Grok's equivalent). The person writes them
  through `agentctl shell`. They are machine-local by nature, so the
  committed policy does not change. The agent account's user-level harness
  settings (`~/.claude/settings.json`) allow `glab mr create`, `view` and
  `list`.
- **C1 affects only the Mac's unit.** On the Mac, the CodeFlow 4.0.0 policy
  of the projects there refuses `git fetch`, `git pull --ff-only` and `git
  ls-remote` as account actions under `security.outward_actions` (checked
  live). The Linux host's projects run their own CodeFlow policy, under which
  agents fetch today, so the Linux switch does not wait for C1. The CodeFlow
  fix is in its classifier: a git network command to a configured remote is
  not an account action.
- **C2, `glab mr merge` is not guarded.** CodeFlow guards `gh pr merge` only.
  Until CodeFlow adds `glab mr merge` to `git.pr_merge_to_protected`, the
  agent account's user-level harness settings deny both merge commands:
  `permissions.deny` in `~/.claude/settings.json`, and a `forbidden` prefix
  rule in `~/.codex/rules/`. Grok has the standing instruction. These match
  the command prefix, which stops a mistaken agent.

| Hold | Agent account | How | Reason |
|---|---|---|---|
| fetch, pull, `ls-remote` | lift | allowed by the Linux projects' policy today; C1 on the Mac | G2 |
| push a work or line branch, land a task on its line | lift | standing approval | G2 |
| open a PR or MR to `main` | lift | standing approval | G2. Shows the person as author |
| `work claim`, `ids sync` | lift | standing approval | G2 |
| fast-forward the root checkout | lift | `git pull --ff-only`; C1 on the Mac | G2. After the split, only the agent can |
| workflow files | person only | the token has no Workflows permission | CI holds secrets |
| hooks, guards, policy | person only | `git.hook_integrity` is `block` in the landed policy, and only a merged change, which is the person's, can lower it | the agent's guardrails |
| merge into `main` | person only | `git.merge_to_protected`, `git.pr_merge_to_protected`, `git.push_to_protected`, and the harness deny rules for `gh pr merge` and `glab mr merge`. The person merges with `gh pr merge --match-head-commit <sha>` | the person's review is the gate |
| tags and releases | person only | `security.outward_actions` | publication is the person's |

## 7. After a reboot

- The person runs `agentctl keyring-unlock acme-ws-001` once, at a hidden
  prompt (K5). The agent's tokens then work again.
- Orca, the terminal daemon and the bots start by themselves.

## 8. Kit changes: one epic

| ID | Change | Goal |
|---|---|---|
| K0 | the kit accepts `agent-<person>` account names, such as `agent-alice`, within the 31-character group-name limit (its `-operators` and `-viewers` groups included); `agent-NN` stays valid | G3 |
| K1 | polkit deny rule for `agent-*`; `pkcheck` gate and audit | G1 |
| K2 | `use_pty` and `env_delete` in the agentctl sudoers drop-in | G1, G4 |
| K3 | a root-owned cap on the agent's `user-<uid>.slice`, installed by the resource scope (which today removes that drop-in); `agentctl shell` runs under the agent's user manager with `systemd-run --user --scope`, as `start` does | G1 |
| K4 | homes `0700`, set and audited | G4 |
| K5 | the agent's keyring under its lingering user manager; `agentctl shell` and `start` export `XDG_RUNTIME_DIR` and `DBUS_SESSION_BUS_ADDRESS`; `agentctl keyring-unlock` | G2 |
| K6 | doctor: token expiry warning at 14 days; fail on a token in a plain config file | G2 |

C1 and C2 are CodeFlow tasks for later; the Linux switch needs neither. The
Mac, which runs CodeFlow, the kit and cf-acct, gets its own unit later, and
needs C1 first. It differs from Linux: it has no linger,
Orca needs `ORCA_SERVE_RUNTIME=orcad`, and it has no hard memory cap.

Gates on the Linux host, before any agent gets the tokens:

1. From a sandboxed Claude session and a sandboxed Codex session on the
   agent account, push a work branch and run `gh pr create --draft`, with no
   prompt. `gh auth status` passes inside each session.
2. A fresh session on the agent account pushes and opens a PR without
   asking, and refuses to merge into `main`.
3. `pkcheck` reports "not authorized" for each K1 action.
4. After a reboot and one unlock, `gh auth status` and `glab auth status`
   pass, and Orca and its terminal daemon are running.
5. `/proc/<pid>/cgroup` shows `user-<uid>.slice` for the Orca server, and
   `agent-work.slice` inside it for an Orca terminal, an agent CLI and
   `agentctl shell`.

Each person has one named agent account, `agent-<person>`. Today the kit
accepts only `agent-NN` names (`scripts/fleetctl.py:305`), which K0 widens.
A host's existing, unused `agent-NN` account is retired before the named
account is created.

Open item for the owner: whether the token also gets Actions write, so
agents can rerun CI jobs (G2). Actions write cannot change workflow files.
