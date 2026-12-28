# Engineering standard

[Documentation home](../README.md)

These are acceptance criteria for every pull request in this repository. CI
enforces what it can; the review checklist covers the rest. The source is
the user's requirement of 2026-11-21 to follow good software development
practice, relayed by the supervisor and approved as a process change.

## One source of truth

- The schema, the unit catalog (`registry/units.toml`), presets, the tool
  registry and the references registry (`registry/sources.toml`) are each
  declared once.
- Go types, docs tables, interview content and validation are generated
  from them. CI fails on stale generated output, on a definition repeated in
  two places, and on repeated literals (`goconst`, plus a check across the
  TOML registries).

## Types and validation

- IDs and enums are typed, never loose strings: unit IDs, verbs, stages,
  scopes, statuses, exit codes and schema keys.
- Input is validated at every boundary: config, CLI flags, the JSON
  protocol and the output of external tools.
- Errors are typed or sentinel, wrapped with `%w`.
- Constructors make invalid states unrepresentable.

## Go

- Small interfaces at the consumer; no package-level mutable state;
  `context.Context` through every long call.
- `golangci-lint` with `.golangci.yml`, and `govulncheck`, in CI.
- Go CI runs the engine race tests and lints the Go packages with the
  `faultinject` tag on Linux and macOS. `make go-check` runs the tagged race
  tests locally and needs a C compiler for `-race`. The full CodeFlow gate
  also runs tagged lint.
- `make go-vet` compiles every package and its tests for macOS and Linux,
  without a tag and with each test tag. Every CodeFlow test mode and
  `make go-check` run it, because a plain build leaves tagged files out and
  does not notice when one no longer compiles. Name a new test tag in
  `GO_TEST_TAGS` in the `Makefile`; the target fails for a tag it does not know.
- The full gate and Go CI run the race tests in four parts:
  `make go-test-core` (every package outside `./internal/units/...`),
  `make go-test-units` (`./internal/units/...`),
  `make go-test-faultinject-core` and `make go-test-faultinject-crash`
  (the tagged engine tests). The first two together cover `go list ./...`
  exactly. The last two split the tagged tests with one pattern, passed to
  `-run` for the three crash sweeps and to `-skip` for the rest, so each
  test runs in exactly one part; `make go-test-faultinject` runs both.
- Two commands check `revert --to baseline` and what a person does after an
  interrupted run (the steps by hand that `resume` names). `make go-check` runs
  both. The full gate and Go CI do not run them yet, so run them by hand before a
  release. The checks of the put-back after a crash stay in the tree. They run
  when `PutBackOffered` in `internal/cli/recovery.go` is true:
  - `make go-recovery-check` builds `wskit` and runs it in temporary homes,
    killing it at named points. It needs the boot session number. Where a
    sandbox hides that number it prints
    `skipped: no boot session number here` and fails, because a check that did
    not run is not a pass. `WSKIT_TEST_RECOVERY_REF=COMMIT` checks the program
    built from another commit.
  - `make go-test-faultinject-recovery` runs the same checks with stand-ins
    for the process identity and the process list. It also runs in a sandbox.
- Go CI and `make go-check` build their own binaries for the release targets
  Linux amd64, Linux arm64 and macOS arm64 with cgo disabled. The check, a Go
  test in `tests/release/` that runs only with `WSKIT_TEST_RELEASE_BINARIES=1`,
  scans each binary's symbols, bytes and build settings for fault injection.
  `make go-release-check` runs it, and fails if the test is missing.
- Units never print or call `os.Exit`; they emit events through
  `engine.Tx`. Only `cmd/` writes to the terminal or maps errors to exit
  codes.
- Platform differences sit behind interfaces, not scattered OS branches.
- The `go` line in `go.mod` is a security pin, not only a minimum: CI's
  `setup-go` reads it, so it decides the toolchain CI runs. Raise it when
  `govulncheck` reports a reachable standard-library vulnerability fixed in
  a newer patch release, in the PR that makes the path reachable, or in
  its own build PR when the finding is on `main`.

## Tests

- Table-driven unit tests, with `t.TempDir` and no network.
- Golden and snapshot tests for JSON, plain and terminal output (`teatest`).
- Fuzz tests for every parser: config, URLs and redirect URIs, the JSON
  protocol, and the reverse-proxy allowlist reader.
- Integration tests per unit, through the real engine in a test root.
- End-to-end tests on both OSes: Linux containers and VMs, and macOS CI
  runners. They cover apply, interrupt and resume, and revert to baseline
  with the match digest.
- Coverage floors on `internal/engine`, `internal/planner` and
  `internal/schema`, set by EPC-001 and enforced in CI.

## Defaults

- Every setting applies its best-practice default when it is unset
  (principle 13), shows it in `plan` with its reason, and links its source
  in `registry/sources.toml`. Defaults may differ by purpose, tier and form
  factor, from one table.
- Tests show each default is applied when the setting is unset, and that
  every opt-out works.

## Versioning and changes

- Releases follow Semantic Versioning and carry SHA-256 checksums. GitHub
  builds them from the tag; no personal key is used. The Go `wskit` starts
  at 1.0.0: pre-releases are `1.0.0-alpha.N` (P1 and P2),
  `1.0.0-beta.N` (P3) and `1.0.0-rc.N` (P4). The Python `0.2.0-rc` line is
  frozen for fixes only and is never released as a final 0.2.0.
- From 1.0.0, breaking config or CLI changes come only in a major version,
  after one minor release of deprecation warnings. The machine config has a
  schema version, and `wskit migrate` previews and reverses config
  migrations.
- JSON output and the `next` schema are versioned.
- Every change to the unit catalog, the registries or presets has an entry in a
  [changelog fragment](../../changelog.d/README.md).

## Process

- Small, single-purpose pull requests.
- An ADR for each significant decision.
- The [review checklist](review-checklist.md) for every review.
- The [manual-step screenshot standard](screenshots.md) for screenshots in
  guides and hand-overs.
- Core and safety PRs (engine, planner, schema, root units, CI authority,
  the public-safety scan) get a cross-lineage adversarial review and stress
  evidence before merge.
- Adopting CodeFlow in a repository: before the first adoption PR opens,
  validate `.codeflow/policy.json` against the pinned CodeFlow schema,
  including the keys the security-review job needs (`git.security_review`
  and `git.dep_audit`). The PR that first adds CodeFlow fails "codeflow
  gates" by design, because `main` has no `project.toml` yet, and the PR
  body says so.
- When strict up-to-date checks leave a PR behind its base after another
  merge, merge `main` into it; never force push. Where a replacement branch
  is used instead, verify it with `git range-diff` or an identical tree
  hash. Wait for the checks, then merge with `--match-head-commit`.

## CI authority and scaffold updates

- `ci.yml` and `go.yml` run on pull requests targeting `main`, pushes to
  `main`, every night, and manual dispatches. CodeFlow and the public-safety
  scan also run for pull requests targeting integration branches.
- A pull request and a push to `main` run only the short checks, on Linux:
  repository checks, secret scans, the public-safety scan, `go vet`, lint,
  `govulncheck`, the package audit and `go test ./...`. The commit, branch and
  pull request text rules run on a pull request only; on a push,
  `commit standards` checks only the CodeFlow ID registry. The long ones run on
  Linux every night and by hand: the race and fault-injection tests, root
  staging, the release check and the full CodeFlow gate. The macOS jobs run
  only by hand; see [Mac checks](#mac-checks).
- The public-safety scan reads every single commit and its message on Linux
  only, on pull requests and pushes. At night it reads the present content of
  `main` on Linux, and by hand on Linux and macOS.
- `macos-host-lock` is a required check that runs only by hand. On
  a pull request GitHub shows it as skipped and counts it as passed. That mark
  does not mean that the macOS check ran. A job skipped by its own `if` does
  not hold a pull request; a workflow that never starts does, so `ci.yml` keeps
  its `pull_request` trigger.
- A workflow with a macOS job cancels superseded pull request runs and gives
  every other run its own concurrency group.
- CodeFlow 3.1.1's workflows use no secret: its policy workflow runs on
  `pull_request_target` and checks out only the base commit, so a pull
  request cannot change the job that judges it. When a later CodeFlow
  release adds an authority job with an App key, that job runs only for
  pull requests from this repository, never from forks, behind an
  environment with a required reviewer, and the upgrade PR proves that fork
  pull requests see no secret.
- CodeFlow scaffold updates (`codeflow update`) land in their own pull
  request, reviewed separately, including every link they add.
- The branch policy allows the `codeflow/` prefix for CodeFlow's ID registry
  branch. CodeFlow accepts prefixes only, so this is the narrowest form
  available; it narrows to the one branch name, `codeflow/registry`, once
  CodeFlow supports that (its issue 922).
- CodeFlow is pinned to the released 3.1.1, with its release digests in
  `.codeflow/project.toml`. A move to a later release is a pull request of
  its own.

## Mac checks

GitHub often has no free Mac, and then cancels a job that never started. So the
macOS jobs start only by hand. The full test, `codeflow test --mode full`, runs on
our own Mac before each release, on the exact version. It covers most of what
these jobs check:

| Mac check on GitHub | Workflow | Full test on our own Mac |
|---|---|---|
| `Go (macos-latest)` | `go.yml` | Covered, except reading the staged manual |
| `Go fault injection (macos-latest)` | `go.yml` | Covered |
| `Go root staging (macos-latest)` | `go.yml` | Not covered: the staged binary as root |
| `macos-host-lock` | `ci.yml` | Not covered: the host lock as root, and the owner setup with the Bash 3.2 of macOS |
| `macos-public-scan` | `ci.yml` | Covered |
| `public scan (macos-latest)` | `public-scan.yml` | Covered |

What the full test does not cover is shown only by a manual run in which that
check passed.

To start the Mac checks by hand, a person with write access opens **Actions** on
GitHub, chooses `CI`, `Go CI` or `public-scan`, and then **Run workflow** on
`main`. Or, in a terminal:

```bash
gh workflow run ci.yml --ref main
gh workflow run go.yml --ref main
gh workflow run public-scan.yml --ref main
```

The job "Mac checks of ..." writes the result of each Mac check to the summary of
the run:

- **passed:** the job ran on a Mac and succeeded.
- **not run:** the job never got a Mac, or GitHub skipped it. This is not a pass,
  and it does not mean that the code has a fault. In a manual run the job "Mac
  checks of ..." is then red. Start the run again later.
- **failed, did not finish** or **unknown:** read the log of that job.

A night run starts no macOS job. Its summary lists each Mac check as not run, and
the run is green when the Linux checks passed.

## Public identifiers

First-party files name no person, organisation, host or account, with two
documented exceptions, both public project addresses that must resolve: the
repository's own address (`github.com/sathyassn/agent-workstation-kit`, also
the Go module path) and CodeFlow's release download address in the CodeFlow
workflows. Anything else is a public-safety finding.
