# GitHub's runner tools

[Documentation home](../README.md) · [Releasing](releasing.md)

A check that passes on a developer's machine can still fail on GitHub, because
GitHub's runner has other tool versions and other settings. This page lists
what GitHub's runners give the Kit's jobs and what our checks must hold to.

Sources, read on 27 December 2026 from
[actions/runner-images](https://github.com/actions/runner-images):

| Label in our workflows | Image | Version of the list |
|---|---|---|
| `ubuntu-24.04` | Ubuntu 24.04.5 | 20261129.29.1, published 4 December 2026 |
| `macos-latest` | macOS 26.7.3 on arm64 | 20261215.0569.1 |

The images change every week. Compare the list again when a job fails for no
reason in the code.

## Jobs

"Night" is the scheduled run; "by hand" is `workflow_dispatch`.

| Workflow | Job | Runs on | When | Tools |
|---|---|---|---|---|
| `ci.yml` | `repository-validation` | `ubuntu-24.04` | pull request to main, push to main, night, by hand | ShellCheck from apt; `make repo-ci-check` with bash, `/bin/sh`, `python3` and the image's Go |
| `ci.yml` | `secret-scan` | `ubuntu-24.04` | same | gitleaks 8.30.0, downloaded with a pinned checksum |
| `ci.yml` | `linux-public-scan` | `ubuntu-24.04` | same | `python3` |
| `ci.yml` | `macos-host-lock` | `macos-latest` | by hand | `/usr/bin/python3` as root, `/bin/bash` |
| `ci.yml` | `macos-public-scan` | `macos-latest` | by hand | `python3` |
| `go.yml` | `go-short` | `ubuntu-24.04` | pull request to main, push to main, night, by hand | Go from `go.mod` (setup-go); gofmt, `go vet`, golangci-lint, govulncheck; `python3` |
| `go.yml` | `go-check` | `ubuntu-24.04`; by hand also `macos-latest` | night, by hand | Go from `go.mod`; `make`; gofmt, `go vet`, golangci-lint, govulncheck; `man`, `col` |
| `go.yml` | `fault-injection` | as `go-check` | night, by hand | Go from `go.mod`; `make`; golangci-lint |
| `go.yml` | `root-staging` | as `go-check` | night, by hand | Go from `go.mod`; `go build`, `sudo`, `install` |
| `public-scan.yml` | `scan-linux` | `ubuntu-24.04` | pull request (`pull_request_target`), push to main, night, by hand | `python3`, the scanner of the trusted commit |
| `public-scan.yml` | `scan-macos` | `macos-latest` | by hand | as `scan-linux` |
| `public-scan.yml` | `result` | `ubuntu-24.04` | every run | none; no checkout |
| `codeflow-ci.yml` | `gates` | `ubuntu-24.04` | pull request, push to main or master, night, by hand; quick tests on a pull request and a push, full tests at night and by hand | codeflow 3.1.1, pinned in `.codeflow/project.toml`; the image's Go |
| `codeflow-ci.yml` | `candidate` | `ubuntu-24.04` | every pull request; runs only `codeflow validate --docs`, and only when the pin changes, so a green `candidate` is no test pass | codeflow of the head |
| `codeflow-ci.yml` | `secret-scan` | `ubuntu-24.04` | as `gates` | gitleaks 8.30.1; git 2.41 or later; `python3`, `jq` |
| `codeflow-ci.yml` | `security-review` | `ubuntu-24.04` | as `gates` | osv-scanner 2.4.0; `python3`, `jq` |
| `codeflow-policy.yml` | `commit-lint` | `ubuntu-24.04` | pull request (`pull_request_target`), push to main, master or `integration/**`, night, by hand | codeflow of the trusted commit; `curl`, `jq`, `openssl` |
| `ci.yml`, `go.yml`, `public-scan.yml` | `mac-checks` | `ubuntu-24.04` | night, by hand | `python3`; `gh api` only in a run by hand |
| `release.yml` | `build` | `ubuntu-24.04` | a pushed tag `v1.0.0` or `v1.0.0-*` | Go from `go.mod`; `make`, `sha256sum`, `awk` |
| `release.yml` | `publish` | `ubuntu-24.04` | after `build` | `gh`; no checkout |

A pull request to main runs eleven Linux jobs: eight on `pull_request` and
three on `pull_request_target`. A push to main runs ten.

A Mac job runs only by hand. On a pull request it is skipped, and GitHub counts
the skipped mark as passed. A skipped Mac job is no proof for the Mac.

## Tools

| Tool | GitHub, `ubuntu-24.04` | From | What our checks must hold to |
|---|---|---|---|
| ShellCheck | 0.9.0 | image; `apt-get install` keeps it | A disable line names SC2317 and SC2329: 0.9.0 reports SC2317 where newer versions report SC2329 |
| Bash | 5.2.21 | image | The shell tests and `bash -n` run on Bash 5.2 |
| `/bin/sh` | dash 0.5.12 | image | `make` runs every recipe with `/bin/sh`, and `tests/test_bootstrap.sh` runs under it: POSIX shell only |
| Go | 1.26.12 by setup-go; 1.26.11 of the image elsewhere | setup-go; image | `go.mod` names the version. Jobs without setup-go (`gates`, and `repository-validation` through `tests/catalog_tables.py`) download it |
| golangci-lint, govulncheck | as `go.mod` pins | `go tool` | GitHub lints the Linux files (`*_linux.go`); `make go-vet` vets Linux and macOS |
| Python | 3.12.3 (`python3`) | image | No syntax or library call from Python 3.13 or later |
| git | 2.56.1 | image | The CodeFlow secret scan needs 2.41 or later |
| Node.js | 22.23.5 | image | `tests/test_polkit_rule.py` runs only where `node` exists |
| codeflow | 3.1.1 | download, pinned | The pinned version judges; a pass with another version proves nothing |

On `macos-latest`, `/bin/bash` is Bash 3.2.57; `macos-host-lock` checks the
owner setup with it.

## Settings that differ

- **The pull request is not its head.** A `pull_request` job checks out
  `refs/pull/N/merge`, GitHub's merge of the head into the base branch
  ([GitHub's events](https://docs.github.com/actions/reference/events-that-trigger-workflows#pull_request)).
- **Trusted jobs read the trusted commit.** On a pull request, `public-scan`
  and `codeflow-policy` check out the pull request's base commit and run its
  scanner and policy. On a push, `public-scan` takes the scanner of the
  commit before the push; when the event names none, or a zero commit, it
  takes the pushed commit.
- **Shallow checkout.** The jobs of `go.yml`, `macos-host-lock` and
  `mac-checks` fetch one commit; `result` and `publish` check out nothing. The
  other jobs fetch the whole history (`fetch-depth: 0`).
- **apt inside a job** gets Ubuntu 24.04's version.
- **`sudo` asks no password.** The workflows call `sudo` without input.
- **No input.** `make` gives the unit tests `/dev/null` as input.
- **umask** is not in GitHub's list. Tests that depend on it set their own.
- **Caches.** setup-go restores main's module and build cache on a pull
  request; a clean rerun starts without them.

## What CodeFlow and Lore need besides

From their own files in their repositories.

| Tool | CodeFlow | Lore |
|---|---|---|
| Rust | 1.94.0 with clippy, rustfmt and llvm-tools, from `rust-toolchain.toml` (`rustup toolchain install`) | no toolchain file and no setup step: the image's Rust; `Cargo.toml` asks 1.88 or later; `.codeflow/test-config.json` lists `cargo fmt`, `cargo clippy -D warnings`, `cargo build` and `cargo test` |
| cargo-nextest, cargo-llvm-cov | 0.9.129, 0.8.4 (taiki-e/install-action) | not used |
| Node.js, npm | 24.18.0 and 26.4.0 (actions/setup-node); npm 11.17.0 | not used |
| Bun | no setup step | no setup step |
| Windows | jobs on `windows-latest`; MSYS2 (msys2/setup-msys2); one step with `shell: pwsh` | no Windows job |
| Other runners | `release.yml` runs on `ubuntu-22.04` | all jobs on `ubuntu-24.04` |

The image's Rust is 1.100.1 on `ubuntu-24.04`, so Lore's clippy follows the
image.
