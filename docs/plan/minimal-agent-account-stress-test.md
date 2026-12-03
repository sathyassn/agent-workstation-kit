# Stress test: a day with the minimal agent account

[Documentation home](../README.md) · [The plan](minimal-agent-account.md)

This walks each daily scenario through the plan and says whether it works,
and how. Evidence labels:

- **Checked:** a live, read-only check was run.
- **Source:** kit or CodeFlow source, or vendor documentation.
- **Gate:** it must be shown on the Linux host before rollout. The gates are
  listed at the end of the plan.

Summary: every scenario works once C1 lands in CodeFlow, with one exception.
Agents cannot rerun CI jobs (open item). Five rows rest on gates.

| # | Scenario | Works? | How | Evidence |
|---|---|---|---|---|
| 1 | Agent edits code | yes | in `/srv/work/<project>`, owned by the agent | plan section 2 |
| 2 | Person edits code | yes | as the agent, in an Orca terminal or editor, or in `agentctl shell`. Commits made there have the agent as committer and the person as author, as intended | plan section 2 |
| 3 | Build and test | yes, capped | the whole `user-<uid>.slice` is capped (K3). A runaway build is killed inside it, and Orca and the other terminals keep running | Source: `scripts/apply-resource-policy-linux.sh:912-925`. Gate 5 |
| 4 | Fetch, pull | after C1 | today CodeFlow 4.0.0 refuses them in agent sessions | Checked: `git fetch`, `git pull --ff-only` and `git ls-remote` each refused under `security.outward_actions` |
| 5 | Push a work or line branch | after C1 and the standing approval | git over HTTPS, with the token from the agent's keyring. A push to `main` stays refused | Gates 1, 2 |
| 6 | Push a change to `.github/workflows/` | refused by GitHub, as intended | the token has no Workflows permission | Source: [GitHub token permissions](https://docs.github.com/en/rest/authentication/permissions-required-for-fine-grained-personal-access-tokens) |
| 7 | Push a change to `.gitlab-ci.yml` | allowed | GitLab has no such permission. CI variables are protected, so a work-branch pipeline gets no secrets (person step) | Source: GitLab token scopes |
| 8 | Open a PR or MR | yes | `gh pr create`, `glab mr create`. The person is the author | Gate 1 |
| 9 | Commit identity | yes | author: the person. Committer: `agent-alice <agent-alice@example.invalid>`. The public scan already allows `example.invalid` | Source: `tests/public_scan_identity.py:85-92` |
| 10 | Read CI results | yes | `gh pr checks`, `gh run view --log` with Actions and Commit statuses read | Gate 1 |
| 11 | Rerun a CI job, or start `workflow_dispatch` | no | needs Actions write. Open item | Source |
| 12 | Merge into `main` | the person only | the person merges from their own login with `gh pr merge --match-head-commit <sha>`. CodeFlow refuses `gh pr merge` for agents, and `glab mr merge` after C2 | Source: `git_guard.rs` (`git.pr_merge_to_protected`) |
| 13 | Person approves their own PR | not possible on GitHub | the merge is their review. A rule requiring approval needs a second reviewer, or a bypass for the person | Source |
| 14 | Reboot | yes, one person step | linger starts Orca, its terminal daemon and the bots. The person runs `agentctl keyring-unlock` once | Gate 4 |
| 15 | Token renewal | yes, once a year | the doctor warns at 14 days. The person creates the new token and enters it in `agentctl shell` (`gh auth login --with-token`, `glab auth login --stdin --use-keyring`), then revokes the old one | plan section 4 |
| 16 | Organisation token approval | person step, once per token | an owner approves it when the organisation requires approval | Source: [token policy](https://docs.github.com/en/organizations/managing-programmatic-access-to-your-organization/setting-a-personal-access-token-policy-for-your-organization) |
| 17 | Repositories under two GitHub owners on one host | yes, two tokens | one fine-grained token per resource owner, with the credential helper scoped per owner URL | Source |
| 18 | Bot runs | yes | in the Orca runtime, as the agent, under the cap | plan section 3 |
| 19 | Model sign-ins (Claude, Codex, Grok) | yes, once | the person signs each CLI in once, by device flow, in `agentctl shell`. The sign-in lives in the agent's home, in each CLI's own files | plan section 4 |
| 20 | Person's own work on the host | unchanged | their own files, editor and browser. Their git refuses agent-owned repositories: the person's global `safe.directory` is empty on both hosts | Checked on the Linux host and the Mac |
| 21 | Agent tries a system change by mistake | refused | polkit says "not authorized" (K1). There is no sudo | Gate 3 |
| 22 | Agent damages its own tree | contained | the person's home and the OS are out of reach. Pushed work is on the forge. Unpushed work needs the snapshot unit (EPC-020, planned) | Source |
| 23 | Kill switch | yes, three levels | one session: `agentctl stop acme-ws-001 <session>`. The whole account: from `admin-01`, `systemctl stop user@<uid>.service`, then `pkill -KILL -u agent-alice`. Forge access: revoke the tokens on the forge, which takes effect at once | Source |
| 24 | A leftover process types into, or keeps, the person's terminal | prevented | the kernel refuses injection (`dev.tty.legacy_tiocsti = 0`). sudo-rs on Ubuntu 26.04 uses a pty by default. K2 writes `use_pty` explicitly, because neither the kit's drop-in (`scripts/install-agentctl-linux.sh:94-97`) nor the host's `/etc/sudoers` sets it | Checked on the Linux host |
| 25 | `systemctl --user` and the keyring inside `agentctl shell` | after K5 | `shell` exports no `XDG_RUNTIME_DIR` today | Source: `agentctl/agentctl-session:85-91` |
| 26 | Root checkout kept current | after C1 | `git pull --ff-only`. git-guard allows it, and the reference hook allows a move to exactly `origin/main` | Checked: git-guard dry run. Source: CodeFlow `git_hook.rs:923-933` |
