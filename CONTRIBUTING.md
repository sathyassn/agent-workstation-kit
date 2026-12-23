# Contributing

Contributions should preserve the project's preview-first, fail-closed operating
model. An automation convenience is not worth weakening identity, recovery, or
host-security boundaries.

Contributions are accepted under the Apache License 2.0. Do not submit private
fleet data, organization-only policy, personal paths, or credentials.

## Before opening a change

1. Install Python 3.11+, Bash 4+, Make, Git, and ShellCheck. On Ubuntu:

   ```bash
   sudo apt-get update
   sudo apt-get install --yes bash git make python3 shellcheck
   ```

   macOS ships Bash 3.2, which cannot run the Linux shell-behavior fixtures.
   Install current Bash and the remaining checks with Homebrew. When Homebrew's
   `bin` comes before `/bin` on your PATH, plain `make ci-check` finds that Bash;
   otherwise select it explicitly:

   ```bash
   brew install bash python@3.13 shellcheck
   make BASH_BIN="$(brew --prefix bash)/bin/bash" ci-check
   ```

2. Enable the checked-in hooks for this clone and validate the self-contained
   policy checker:

   ```bash
   git config core.hooksPath .codeflow/git-hooks
   python3 scripts/check_git_discipline.py policy
   ```

3. Create a focused `{type}/{kebab-name}` branch from the current default
   branch. Allowed prefixes are defined in `.codeflow/policy.json`; examples
   include `docs/clarify-day-zero` and `fix/profile-validation`.
4. Use a Conventional Commit subject such as `docs: clarify Linux handoff`.
   Keep the description to 50 characters and the full subject to 72. A body, if
   needed, contains no more than three single-line `-` bullets. Do not add AI
   attribution or emoji.
5. Do not commit credentials, local profiles, infrastructure identifiers, test
   artifacts, or copied vendor packages.
6. Keep deterministic OS changes in idempotent scripts. Keep discovery,
   sequencing, approvals, and explanations in the setup skill or documentation.
7. Preserve preview behavior. A mutating path must require explicit `--apply`;
   privileged or recovery-sensitive changes need the documented human gate.
8. Update examples, tests and documentation when behavior or profile fields
   change. Record each change in your own file under
   [changelog.d/](changelog.d/README.md), never in `CHANGELOG.md`, which only a
   release edits. `make repo-check` fails when `scripts/`, `config/` or
   `templates/` change without a new entry there, and when a pull request adds
   an entry to `CHANGELOG.md`. It compares with `origin/main` (or
   `CHANGELOG_BASE`); without either it prints a note and skips the comparison,
   and hosted CI always sets the base for a pull request. When a change
   adds, renames or removes a command, flag or file location, update
   `AGENTS.md` in the same pull request.
9. Run `make ci-check` and `make public-check` before requesting review. On
   macOS, use Bash 4 or newer as described above. Include the result plus any
   untested live-machine assumptions in the pull request. Hosted CI validates
   the exact commit range and pull-request body with the same policy.

The checked-in hooks provide fast local feedback. Hosted CI repeats policy,
secret, documentation, and repository checks. Required branch protection is the
merge boundary; a local hook alone is not sufficient enforcement.

## When a check fails or an issue turns up

Understand it first, then decide. This holds during development, not only before a merge.

1. **Is the test or finding right?** If not, correct it. Never weaken a test to make it pass.
2. **Show stopper:** the product is wrong, unusable or unsafe, or loses data. Fix it before shipping.
3. **Required:** a "must" criterion or key requirement is not met, or the owner or a project team member wants it fixed now. Do not ship it quietly. Bring them three options and a recommendation: fix now, ship and fix by a named date, or change the requirement. They decide. Other work goes on.
4. **Everything else ships and is fixed after.** The lead decides. Before the merge it gets a task with an owner and a date, and one plain line in the pull request, plus one in the release notes if users can notice it.
5. **The environment failed, not the product:** run the check elsewhere, repair the environment, and do not hold the work.
6. **Still unclear after 15 minutes:** ask a second model. Never run the same thing again unchanged.

"Fix later" without an owner and a date does not count. The same small flaw put off twice goes to the project team. When planning, mark each acceptance criterion "must" or "can follow".

## Time limits and night runs

- No test fails because of elapsed time. A test checks the result and prints the
  time. A time limit only ends a hang, and is at least twice the longest
  measured time.
- The Kit lead reads the results of the runs at night each morning.

## Releases

Releases follow [docs/maintenance/releasing.md](docs/maintenance/releasing.md):
Semantic Versioning, a dated changelog section, an annotated `vX.Y.Z[-rc.N]` tag
and a GitHub release. The repository owner decides when to release.

## Review expectations

- Keep changes small enough to reason about and roll back.
- Prefer standard-library code and pinned, verified vendor inputs.
- Test negative and repeat-apply behavior, not only the successful first run.
- An agent identity may author a change, but it must not approve or merge its
  own pull request.
- Security reports follow `SECURITY.md`, not the public issue tracker.
- Pull requests use the checked-in template. A human who did not author the
  change approves and merges it after required checks pass.
