# Changelog

All notable changes to this project are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Before 1.0, a minor
version may change interfaces while live-machine evidence is incorporated.

Do not add entries here in a pull request. Each one adds its own file under
[changelog.d/](changelog.d/README.md), and the release moves those entries here:
see [docs/maintenance/releasing.md](docs/maintenance/releasing.md).

## [Unreleased]

## [1.0.0-alpha.1] - 2026-12-23

**This is what runs.** `wskit` 1.0.0-alpha.1 is a first trial version. It
changes two things under one account. It does not set up a workstation; the
scripts still do that.

| Part | On Ubuntu | On a Mac |
|---|---|---|
| `agent-placement` | Installs `~/.local/bin/agent-work-shell`. A shell started with it runs in its own group, `agent-work.slice`. If the user's service manager cannot be reached or refuses, the shell starts outside the group and prints a warning. `wskit` sets no memory limit for that group yet. | Installs the same file. A shell started with it runs at a lower priority. macOS has no memory limit for a group. |
| `agent-settings` | In a GNOME desktop session, turns off notifications on the lock screen and those of the GNOME settings daemon. | Changes nothing and says so. |

- **Which terminals:** with `--topology separate`, for an account that only
  agents use, `agent-placement` also adds a block to the zsh and bash startup
  files, so every interactive shell starts this way. Otherwise you set the file
  as the terminal shell in your agent manager by hand.
- **Preview first, with one exception:** a command changes the two parts only
  when you add `--apply`. The exception is
  `wskit agent-placement verify --move`: it moves running agent processes into
  the group at once, without `--apply`. On a Mac it lowers their priority.
- **Plan and next step:** `wskit plan` shows the whole setup for Ubuntu and
  macOS, but only the two parts above can be applied. `wskit next` names the
  first step and does not move on to the next one.
- **Do not edit the shell files while an apply runs.** Setup can overwrite an
  edit made at that moment.
- **No resume yet:** `wskit resume` and `wskit revert --to` change nothing and
  exit with status 2. Try this version on a test account, not on one you work in.
- **Undo of one part:** `wskit agent-placement revert` and
  `wskit agent-settings revert` preview by default. With `--apply` they brought
  back the old state in test folders; on a real account they are untested. After
  an interrupted apply they do not help: they stop with exit status 2 or 4.
- **Not working yet:** `setup` (except `setup --unit agent-placement`),
  `interview`, `status`, `migrate`, `adopt` and `unmanage` also change nothing
  and exit with status 2.
- **Announced below, but not usable yet:** the code of these parts is in the
  program, but no command can apply them: `accounts`, `agentctl`,
  `audit-agent`, `baseline`, `browser-tunnel`, `doctor`, `firewall`,
  `indexing`, `machine-identity`, `mcp`, `mesh-vpn`, `packages`,
  `remote-desktop`, `resource-limits`, `runtimes`, `shell`, `snapshots`,
  `workloads`, `workspace`, and the part of `agent-settings` that writes the
  settings of the agent programs. The entries about `resume`, `revert --to`,
  `adopt`, `unmanage` and the interview also describe code that no command
  reaches yet.

**If an apply or an undo of one part fails,** `wskit` puts back the files it
changed. A file that somebody else changed meanwhile stays as it is: the command
ends with an error and names the file and the saved copy from before the run. Save
your edit in another place before you apply again. The next apply that you approve
writes the kit's version again: the whole file `agent-work-shell`, and in a
startup file only the kit's block. This holds for files, not for the two GNOME
settings.

**On a full disk,** `wskit` may be unable to note that it left your file: the run
then ends with exit status 4 and the words `record the state after the change`,
and a later recovery can overwrite an edit that equals an earlier state of the
run. After a failed run on a full disk, compare your own files with your copy
before you start a recovery.

**If an apply is interrupted,** for example by Ctrl-C or a power cut, no file is
left half written: each one is the old or the new version, and the old versions
are in a backup. The next apply of the same part then stops with exit status 4
until you clear the interrupted run by hand. The same happens when an apply or an
undo fails and a folder, a file with a second hard link or a file that `wskit`
cannot read is in the place of one of its files: it stops with exit status 4 and
leaves the run open. For an interrupted apply these steps worked in test folders
on a Mac, with a stand-in for the GNOME settings. They have not been tried on a
real account yet:

1. Before anything else, copy the state folder to a safe place. It is
   `$XDG_STATE_HOME/agent-workstation-kit` if that variable was set when you ran
   `wskit`, otherwise `~/.local/state/agent-workstation-kit`. After step 6 the
   next apply deletes the backup of the interrupted run, even if that apply fails.
2. Open `record.json` in the `journal` folder of the state folder (for
   `agent-settings` in `journal/agent-settings`) and note the `run_id`.
3. If `receipts/RUN_ID.json` beside it says `verified`, the run was complete.
   Go to step 6.
4. Otherwise open `backups/RUN_ID/manifest.json` and put the old state back:
   - `absent`: the file was not there before the run. That does not say who made
     the file that is there now, so open it first:
     - It is the kit's own if it has the line `Written by wskit agent-placement`
       or `X-Wskit-Agent-Placement=true`, or if it holds only the block from
       `# BEGIN wskit agent-placement` to `# END wskit agent-placement`. If you
       have not changed it, delete it.
     - If it holds that block and other lines, remove only the block.
     - If you are not sure, or it is something else, keep the file.
   - `file`: first compare the file with the backup file named in `data`. The run
     itself changes only the block from `# BEGIN wskit agent-placement` to
     `# END wskit agent-placement`; it replaces `agent-work-shell` as a whole.
     - If there is no other difference, copy the old content back.
     - If something else differs, or you are not sure, keep the file. In a
       startup file, remove only that block.
   - For `agent-settings`, read the two old values in the backup file `state-0`
     and set them:

     ```bash
     gsettings set org.gnome.desktop.notifications show-in-lock-screen VALUE
     gsettings set org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/ enable VALUE
     ```

5. Delete files with `.wskit-tmp-` in their name beside the files from step 4.
   There is at most one.
6. Move `record.json` out of the folder. Preview, then apply again.

Do not only move `record.json`: a later undo would then leave files behind. After
an interrupted undo the same steps bring back the state before the undo; then
run the undo again. The file `after.json` beside `manifest.json` is for `wskit`
itself; you do not need it here.

### Added

- `packages` unit (`internal/units/packages/`, `docs/packages.md`, EPC-013 Unit 2): installs exact-pinned APT packages on Linux (and refuses unpinned root `brew` on macOS, directing Homebrew installs to `packages-user`), rejects wildcards/moving tags and fails closed at `Plan` and `Apply` when a source drops a pin (`ErrPinUnavailable`), masks Linux `ssh.service`, `ssh.socket`, and `nxserver.service` before `apt-get install` and verifies effective masked+inactive state before and after install even on install failure (`ErrMaskFailed`), surfaces lasting masks and installs in `Plan.Changes`/`CannotUndo` and `Plan.ID`, and proves real-engine `Apply` plus backup-digest-verified retry-safe `Revert` (live `wskit` CLI wiring stays in `EPC-003`).
- `orca-seat-cli`, a narrow Orca CLI wrapper for sandboxed agent seats on Linux and macOS (`cmd/orca-seat-cli`, `internal/orcaseat`): it allows only `orchestration check`, `reply` and `send` and `terminal create`, `send` and `read`, each with a flag and value allowlist; it refuses any other subcommand, unknown flags, flags before the subcommand, values that start with `-` (except `--body-file -`), `--flag=value` forms and NUL bytes with exit 2; it runs the Orca CLI through `execve` with no shell, from fixed trusted install paths under the password-database home folder, never `PATH`, `HOME` or `ORCA_CLI_COMMAND`, and drops loader, runtime and remote-server variables. `orca-seat-cli-install plan|apply|verify|revert` (`cmd/orca-seat-cli-install`) keeps a managed copy at `~/.local/bin/orca-seat-cli`, refuses to replace or remove a foreign file or a link, shares its folder checks between plan and apply, and escapes control characters in its one-line records. The managed Claude settings add `"orca-seat-cli *"` to `sandbox.excludedCommands` and keep `"orca *"` (`internal/units/agentsettings`, EPC-009), each with its reason and undo. See [orca-seat-cli](docs/runbooks/orca-seat-cli.md).
- Curated references registry (`registry/sources.toml`, `internal/registry/sources.go`, EPC-026 AC-3): adds `registry/sources.toml` (embedded via `wskit.RegistryFS()`) indexing authoritative `https://` vendor docs per unit, capability, and topic with purpose, `last_verified`, `next_review`, and `review_grace_days`; validates entries strictly against the unit catalog and checks review freshness (warn within grace period, fail after); projects `contract.ExplainSource` slices and unit Markdown source sections; and covers `/registry/` under `.github/CODEOWNERS` and `tests/check_repository.py`.
- A minimal agent account on Linux, in the frozen shell and Python kit (`scripts/`, `agentctl/`, `config/`), as a documented exception to "fixes only" because the Go units are not started: `accounts.agent` accepts `agent-<person>` as well as `agent-NN`, within the 31-character group-name limit (`scripts/fleetctl.py`); the accounts phase sets every interactive home to `0700` and installs a polkit rule that refuses network, DNS, system unit, package, user, disk, power and time actions to `agent-*` accounts (`config/polkit/10-agent-workstation-deny.rules`), and its live check proves both; the agentctl sudoers drop-in sets `use_pty` for the agent, and `env_delete` for `DISPLAY`, `XAUTHORITY` and `KRB5CCNAME` where the host runs the original sudo (sudo-rs has no `env_delete` and always resets the environment); the resources phase caps the agent's whole `user-<uid>.slice` with the agent-work ceiling instead of removing that drop-in; `agentctl shell` runs under the agent's user manager in `agent-work.slice`, `shell` and `start` export `XDG_RUNTIME_DIR` and `DBUS_SESSION_BUS_ADDRESS`, and the new `agentctl keyring-unlock` reads a hidden password and unlocks the agent's gnome-keyring on stdin; the Linux baseline installs `gnome-keyring`; and the doctor fails when `gh` or `glab` keeps a token in a plain config file and warns 14 days before a GitHub or GitLab token expires (`scripts/lib/forge_tokens.py`).
- Fault-injection race tests and lint in Linux and macOS CI, the tagged race suite in `make go-check`, and a Go test (`tests/release/`) that builds and inspects its own binaries for the Go release targets (TSK-042).
- Schema 3 declaration, generated Go types and layered configuration (`schema/profile.toml`, `internal/schema/`, `internal/units/catalog/gen/`, `internal/cli/`, `testdata/profiles/`, TSK-011): declares every Schema 3 field, enum, constraint, metadata entry and safety-floor rule in `schema/profile.toml`; extends the TSK-005 generator (`go generate ./...`) to type-check and atomically generate `internal/schema/types_gen.go` alongside `enums_gen.go`, `catalog_gen.go` and docs tables with rollback on rename failure and staleness checks; implements full Go profile and fleet validation proven at parity against `scripts/fleetctl.py` and `scripts/validate-fleet.py` over 79 fixtures in `testdata/profiles/` plus all example profiles; implements six-layer precedence resolution (`kit-default`, `fleet`, `machine`, `user`, `env`, `flag`) with per-layer type checking, duplicate dotted/nested key refusal, and non-configurable safety-floor refusal (exit 2 naming the rule) across every layer; wires `wskit config get|set|explain|validate` in plain and `--json` modes (preview-by-default for `set`, full key/cross-field validation with secret redaction, metadata-preserving atomic replacement with parent-directory fsync, `WSKIT_*` env layer validation on single-file validate, and running-version default for `--fleet`); and registers `golang.org/x/text` as a direct dependency for Unicode NFKC parity.
- Contributor identity check and optional keyed HMAC digest list (`tests/public_scan_identity.py`, `tests/public_scan_keyed.py`, `tests/check_public_release.py`, TSK-008): reads local git identity, account name/full name, host name, macOS `scutil` / Linux `hostnamectl` names, and Tailscale node/tailnet names in memory at check time (reporting uninstalled Tailscale as absent and failing closed on source errors, timeouts, or missing required values); checks commit author/committer identities in trusted-base CI (`.github/workflows/public-scan.yml`) with incomplete-history refusal and `PUBLIC_SCAN_IDENTITY_VERIFIED=1` verification in `public-scan / result`; keeps the keyed HMAC digest list off by default (`tests/public_scan_modes.json`) with digest-only validation and untracked/CI-secret key loading; supports `block`/`warn`/`off` modes and tracked exemptions (`tests/public_scan_exemptions.json`); covers the new helpers in `.github/CODEOWNERS` and `tests/check_repository.py`; and documents CodeFlow-managed commit hooks and push-time identity enforcement in `docs/13-public-release-checklist.md`.
- `engine.Tx.SetState` and `StateProvider` registry (`internal/engine`, `internal/platform`, TSK-018): enforces SPC-001's order (undeclared-key and unregistered-provider refusal before any provider call, durable snapshot, `Write`, receipt row, with uncancelled bounded restore on write failure and one lock across the sequence) and passes `contracttest.TestTx`; adds `ProviderRegistry` plus Linux (`hostnamectl`) and macOS (`scutil`) `hostname` providers (using `hostname.localname` for the macOS local hostname state key, a pre-1.0 format change from the earlier draft key) with test fakes.
- Full file manifests (`internal/engine`, TSK-018): backs up and restores owner, mode, extended attributes and OS-native ACLs (recording unsupported filesystems as absent, clearing inherited ACLs when none were captured, and keeping the macOS `com.apple.provenance` exemption and symlink refusal), lifting the TSK-013 metadata refusal.
- Verified restore and package-database guard (`internal/engine`, TSK-018): validates the whole manifest before replaying, verifies restored content, metadata and state, runs configured `RestoreValidator` checks, wraps every restore error in `ErrRestoreFailed` (exit 4, intent left unfinished), bumps the intent record version to 2 (recording plan digest kind and plan-time dropped-xattr notes while still reading version 1 records cleanly, pre-1.0), and refuses package-database paths (including case-folded APFS and `/System/Volumes/Data` firmlinks) at backup and restore so packages revert only through the package manager.
- Serialised `SetState` contract check (`internal/contract/contracttest`, TSK-018 AC-4): signals second-call entry before starting the probe wait, checks contiguous event sequences, and documents why proving absence needs a time bound.
- Deterministic public-safety privacy scan (`tests/check_public_release.py`, TSK-007): blocks emails, phone numbers, IPv4/IPv6 addresses (private, public, and partial private prefixes), MAC addresses, real-looking home paths, private DNS names (`*.ts.net`, `*.internal`, `*.local`), cloud account/project IDs, chat/tracker user IDs, and secrets with no secret or name list; decodes and folds JSON/URL escapes, UTF-16, case, confusables, zero-padded octets, and glued prefixes; refuses NUL-byte binaries without a hash-bound exception (`tests/public_scan_binary_exceptions.json`); redacts findings to file, line, and rule only; enforces per-detector modes (`tests/public_scan_modes.json`) and expiring SHA-256 digest-bound exemptions (`tests/public_scan_exemptions.json`); runs from the trusted base revision on Linux and macOS in `.github/workflows/public-scan.yml` and `.github/workflows/ci.yml`; and covers all scan, config, workflow, and `.github/CODEOWNERS` paths with code-owner checks.
- The minimal engine (`internal/engine`, TSK-013): `engine.Tx` with atomic `WriteFile`, `EnsureBlock`, `RemoveBlock`, `Remove` and contained `Run`; per-path backup and manifest, a durable intent record and receipts; restore on failure; `Resume` with an identity check of the executor, a recovery claim, bounded emptying of the containment before the host lock, restore and reapply; the host then journal lock order; a grace period for cancel that never ends a package-manager transaction; a fault-injection harness (a `faultinject` build tag and a kill test at every apply boundary). Containment adapters run each tool in a transient systemd scope on Linux and a launchd job on macOS (`internal/platform/linux`, `internal/platform/darwin`), with fakes in `internal/platform/platformtest`. `cmd/agentctl` refuses everything outside its exact subcommand table with exit 2. Every engine file path is walked from `/` without following links; journal and backup folders are made durable before the intent; supervisors run by trusted absolute paths with a minimal environment, held at a launch gate until their identity is durable; each command's containment is proven empty before the unit moves on, and a containment that cannot be proven empty exits 4 instead of restoring; a live claimant keeps its recovery claim; targets with ACLs or extended attributes are refused (on macOS, the system `com.apple.provenance` attribute excepted) until a full metadata backup exists. A recorded process is signalled only while its identity matches: on Linux through a pidfd opened before the identity check; on macOS, which has no pidfd, the start time is re-read immediately before `kill(2)`, leaving a one-system-call window in which the PID could be reused.
- The `wskit` command tree (`internal/cli`), built with cobra and fang: the SPC-001 command matrix, one command per catalog unit with the unit verbs, the shared flags (`--json`, `--plain`, `--verbose`, `--quiet`, `--apply`, `--config` and `--stage`, with no `--scope`), the per-command flags (`setup --all` and `--unit`, `plan --unit`, `resume --restore-only`, `revert --to`, `disarm --run`), `version`, and bash, zsh and fish completion. Commands not built yet refuse with exit code 2. Errors carry a class that fixes the SPC-001 exit code, and `--json` reports them as `error.schema.json` documents, also when another flag's value is invalid (`github.com/spf13/pflag` becomes a direct dependency for that); `version` and `completion` refuse `--json` until they have a schema. The man page ADR 0005 asks for is deferred to TSK-039 under EPC-003, the CLI epic.
- The event sink (`internal/engine/events`): non-progress events are written to the run log before `Deliver` returns, progress events wait in a bounded buffer, the terminal UI gets every event once and in sequence order through a bounded queue that coalesces only progress events and replays missed events from the run log, writes stay in sequence order when deliveries overlap, coalesced progress never crosses a non-progress event, a stalled UI holds at most 8 waiting progress batches and merges older ones into one `coalesced` marker with the exact number of updates skipped, so a unit's own progress count is never read as skipped updates, `Close` waits until its context ends for the UI to get every event, and the first run-log write or replay error is kept for the engine to fail the step closed.
- `contract.StateProvider.Write`, so `Tx.SetState` can change non-file state: the fakes write through it after the declared-key check and snapshot, and the provider contract test checks read-back and undo through `Restore`.
- The core contracts as a Go package (`internal/contract`): the `Unit`, `Tx`, `DeclarativeTx`, `Sink` and `StateProvider` interfaces with their value and JSON wire types (`Next`, `Handover`, `Failure`, `Explain`, `CLIError`), closed typed enums with decode validation (including generated `UnitID`), JSON schemas with golden fixtures (`schema/json/`, `testdata/json/`), reusable fakes and contract tests (`internal/contract/contracttest`), and the command matrix as a typed table; `github.com/santhosh-tekuri/jsonschema/v6` becomes a direct dependency for schema tests.
- Go CI workflow (`.github/workflows/go.yml`) running `go mod verify`, `gofmt`, `goimports`, `go vet`, `golangci-lint`, `go test -race`, `govulncheck`, `go test ./...` and a release-target binary check on `ubuntu-24.04` and `macos-latest` with SHA-pinned actions, remote action-pin provenance verification (`tests/verify_action_pins.py` against `tests/action_pins.json`) on `ubuntu-24.04` only, Go targets in `.codeflow/test-config.json`, and fail-closed Git-aware scanning plus strict workflow action SHA-pinning enforcement in `tests/check_repository.py`.
- Go module (`go.mod`, `go.sum`), package layout under `cmd/` and `internal/`, root data embedding (`assets.go`), stub `wskit` and `agentctl` binaries that print their build version, `registry/tools.toml` pinning each direct Go library and build tool to its version and `go.sum` hash (checked by `internal/registry`, which refuses `replace` and `exclude`), and a `make go-check` target that tests and builds for Linux and macOS without cgo.
- CodeFlow full tier, on the released CodeFlow 3.1.1 with its digests pinned: skills, project records (`project-management/`), product, capabilities and architecture pages, and the Go roadmap with its 32 epics (`docs/plan/roadmap.md`).
- `.golangci.yml`, the lint configuration the Go code will be held to.
- The unit catalog, `registry/units.toml`, with a check that keeps the shared tables in the roadmap, the core spec and ADR 0005 current, and that finds cycles and dangling edges per OS.
- The engineering standard and review checklist (`docs/standards/`), checked from the pull request template.
- The traceability table from design decisions to epics, tasks and tests.
- Epic EPC-033 for a macOS indexing unit, and the `indexing` unit in the catalog; the resources and indexing epics come right after T2, and an `audit-agent` unit joins the catalog. `registry/presets.toml` holds the preset unit sets and best-practice defaults; the catalog marks conditional edges and waits.
- Day-zero `wskit` bootstrap for Linux and Apple silicon macOS: `scripts/bootstrap.sh --apply` downloads the pinned release from GitHub, checks its SHA-256 and its version, and installs it for the current user. It needs no key (TSK-006).
- Conductor recipe v1 in `AGENTS.md` and `templates/private-fleet/AGENTS.md` (TSK-014): replaces the `planned: issue #5` numbering with `planned: EPC-NNN` roadmap references, documents the `wskit plan` / `wskit next --json` / `WSKIT_PLAIN=1` conductor loop and pilot review/merge rules, and adds `internal/cli/manual_test.go` to check every `wskit` command and flag written in inline code spans or fenced command lines in both manuals.
  (TSK-014)
- Output modes and the plain and JSON front ends (`internal/ui/`, `internal/cli/`, `testdata/ui/`, TSK-015): implements SPC-001 mode precedence (`--json` over `--plain` and `WSKIT_PLAIN=1`, terminal UI only when both standard output and standard error are terminals and `TERM` is not `dumb`, else plain), accessibility resolution (`NO_COLOR`, `TERM=dumb`, non-terminal streams, narrow terminal width), versioned JSON result framing on standard output with JSON-line events on standard error, plain output with ANSI/carriage-return sanitisation and disabled prompts, unconditional suppression of tool output (`EventOutput`) from terminal streams in JSON and plain modes, `EventSink` and `ConsumeEvents` event-stream adapters, golden snapshot tests in `testdata/ui/`, and delegates `internal/cli` mode resolution, terminal checks, `NO_COLOR` fang gating, and error rendering to `internal/ui`.
  (TSK-015)
- Terminal views (`internal/ui`, TSK-016): Bubble Tea views for the plan (units by stage, changes, risks, cannot-undo items and non-default values), live progress, hand-over cards, root confirmations that approve only the exact typed phrase, the final report and the status dashboard, each with a golden file under `internal/ui/testdata/`. `ui.NewProgram` always turns Bubble Tea's signal handler off, ctrl+c in the progress view sends one cancel request to the engine and the view stays up until the run ends, `ui.CancelOnce` merges SIGINT, SIGTERM and UI cancels into one request, and secret prompts show only a mask and never print the value through `fmt`. Commands and verify lines stay outside the cards so they are never wrapped. Wiring the views into `wskit` commands follows TSK-015's output modes.
  (TSK-016)
- Interview rendering shell (`internal/ui/interview.go`, `internal/schema/interview.go`, TSK-017): a typed question model (text, secret, select and confirm questions in groups, each with its why, risk and undo notes, a default, and required or pattern checks) with question-set validation that refuses duplicate IDs, unknown kinds, out-of-list select defaults and any secret default; and a Huh form that renders any such set in quick mode (only questions marked quick, the rest keep their defaults) or custom mode (every question), shows validation errors inline without moving on, shows a why, risk and undo panel for the focused question, masks secret input, and returns the answers with a redacted copy for display. The questions, flags, `interview --json`, `--answers` and the digest parity stay with EPC-025.
  (TSK-017)
- Baseline unit and scope, ownership ledger, state digest, match digest with proven origins, and protected-access closure exemption (`internal/contract/baseline.go`, `internal/units/baseline/`, `internal/engine/`, TSK-019): adds the immutable `baseline` unit (capturing `pre-kit` or `as-found` state without ever overwriting an existing baseline, refusing revert, and publishing a non-secret public receipt for root baselines) and the root baseline scope gate in `engine.Engine` (refusing machine-changing root units and macOS `packages-user` until the public baseline receipt is verified while allowing standalone user-scope units); derives the `OwnershipLedger` (`created`, `created-auto`, `changed`, `removed`) directly from normalised before and after provider views with durable journal persistence and external reverse-dependency retention checks; computes canonical RFC 8785 SHA-256 `StateDigest` and `MatchDigest` with strict APT/dpkg history parsing (`unattended-upgrades`, `dpkg` repair), kit-ledger upgrade provenance, unknown-origin refusal on unrecorded Homebrew formula upgrades, exact bound human/unmanage exceptions, and exact non-wildcard `ProtectedAccessClosure` exemption and report formatting.
  (TSK-019)
- Restore points, `revert --to`, retention, kept `.deb` downgrades, protected-access closure enforcement, and stale-dependant tracking (`internal/engine/`, `internal/cli/`, `docs/reference/man/wskit.1`, TSK-020): adds durable `RestorePoint` recording (`RecordBaselinePoint`, `RecordPoint`, `RestorePoints`, `ResolvePoint` with `baseline` and `stable` alias, cross-account `AccountRefs`, and non-secret public export `restore-points.json`); adds `KeepDeb`/`KeptDebs`/`VerifyKeptDeb` for Ubuntu `.deb` downgrade packages with SHA-256 verification and `RetirePoint`/`Prune` retention that never prunes receipts, manifests, backups, kept `.deb` files, or staged release binaries referenced by any advertised point until retired first; implements `PlanRevert`, `RevertTo`, `RevertUnit` in reverse stage and dependency order with T3/T4 safeguard checks (`ErrSafeguardRequired`), drift detection (`stop`/`keep`/`overwrite`, exit 6), `ProtectedAccessClosure` preservation and post-revert baseline `CompareMatchDigest` verification, and the persisted `OpRevert`/`StatusReverting` interrupted-revert state machine (`UndoReceipt`, `RevertReceipt`, fault boundaries, and `Resume` resuming toward target without ever reapplying or rewriting an existing receipt); tracks applied units and transitive stale dependants in durable `unit-index.json`, refusing applies blocked by stale units (`ErrStaleDependant`) and re-verifying/reapplying them in dependency order via `ReverifyStale` and `Resume`; and wires `wskit restore-points`, `wskit revert --to`, and `wskit resume` in plain and `--json` modes with updated golden fixtures and regenerated man page.
  (TSK-020)
- Private per-step tool logs and structured failure records share one redactor with engine events. The engine reports unit drift and requires a choice before overwriting it (TSK-021). Version 3 intent records store the active step. The current binary still reads versions 1 and 2. A binary that supports up to version 2 treats version 3 records as corrupt.
  (TSK-021)
- Account-local engine transactions for the browser tunnel and a fault-injection stress suite for apply and recovery (TSK-022).
- Unit unmanage, adopt, tombstones, and draft-and-stop workflow (`internal/engine/`, `internal/cli/`, `docs/reference/man/wskit.1`, TSK-025): adds `PlanUnmanage`/`Unmanage`/`Tombstone`/`Tombstones`/`PlanUnmanageFromJournal` to remove active unit membership without touching the machine while persisting durable `UnitTombstone` records (`tombstones/<unit>.json`) that preserve receipt history across `Prune`, keep restore-point references intact, enforce root admission and `ApprovePlan` for root units, and attach bound `OriginUnmanageTombstone` match exceptions so a later `revert --to baseline` passes `CompareMatchDigest`; adds `PlanAdopt`/`Adopt`/`AdoptDrafts`/`IsFleetConfigPath` to transfer ownership back and update local user-scope configs without altering machine files, using the draft-and-stop path (`AdoptDraft` persisted in `drafts/`, exit 3 / `ErrAdoptDrafted`) for root units and fleet configs (detected via `--fleet-config`, `/opt/agent-workstation-fleet`, or `kit.lock` with symlink canonicalisation); and wires `wskit unmanage UNIT` and `wskit adopt UNIT` in plain and `--json` modes with regenerated man page.
  (TSK-025)
- The Go browser-tunnel unit previews, applies, verifies and undoes managed SSH host entries and the Linux workstation's shell hook setting (TSK-026).
  Undo refuses receipt targets from another home directory, and the engine rolls back a preflight failure after a command starts.
  An undo refused before it writes leaves the managed files untouched, so they keep their inode, timestamps, attributes and later edits.
  (TSK-026)
- Linux agent-work resource ceiling and early OOM unit (`internal/units/resourcelimits`, `internal/platform/linux`, EPC-010, TSK-030): computes `MemoryMax`, `MemoryHigh`, `CPUWeight` (on parent `agent.slice`), `CPUQuota` (on `agent-work.slice`) and `TasksMax` at run time from host RAM, CPU cores and desktop/headless role using the ADR 0005 section 7a reserve formula, labels explicit overrides in `plan` (`NonDefaults` and formatted derivations), manages `systemd-oomd` pressure settings and vendor drop-in overrides through a `StateProvider` with a documented kernel-OOM fallback when `systemd-oomd` is absent or opted out, restores slice files and oomd state byte-for-byte on revert, and reports work started outside `agent-work.slice` or outranking user-level overrides in `verify`.
  (TSK-030)
- Linux agent-work swap, zram, `/tmp` policy and disk free-space floors (`internal/units/resourcelimits`, `internal/platform/linux`, EPC-010, TSK-031): sizes `MemorySwapMax` from the swap device (`min(25% of swap device, 8 GiB)`, replacing active zram with planned zram rather than adding to it, never from RAM unless explicitly overridden), manages `vm.swappiness` persistently (`/etc/sysctl.d/60-agent-workstation-swap.conf`) and live through `linux.SysctlProvider`, sizes zram (`/etc/systemd/zram-generator.conf`) with a 25% portable form-factor default and 0% fixed default (refusing with a pointer to the `packages` unit when `systemd-zram-generator` is absent), enforces the `/tmp` policy by masking packaged `tmp.mount` through `linux.UnitMaskProvider` or redirecting agent `TMPDIR` and `XDG_CACHE_HOME` off tmpfs (`/etc/profile.d/60-agent-workstation-tmp-cache.sh`) when `/tmp` is tmpfs from fstab or a local unit, checks disk free-space floors (default 10%, persisted in `/etc/agent-workstation-kit/resource-floors.conf`) with advisory cache-cleanup guidance, implements `CheckPreconditions` for `engine.RootUnit` with fresh-unit persistence from `StagedInputs`, and restores every file and state byte-for-byte on revert while stating which restored changes (`zram`, `/tmp`) take effect only after a reboot.
  (TSK-031)
- macOS development-volume `indexing` unit and Darwin platform adapters (`internal/units/indexing/`, `internal/platform/darwin/`, `internal/registry/presets.go`, `registry/presets.toml`, `registry/sources.toml`, `docs/units/indexing.md`, TSK-033 / EPC-033 AC-1 to AC-6): parses `diskutil apfs list -plist` to detect or create a dedicated APFS development volume in the system container while unconditionally refusing the system volume, Data volume, reserved roles, and `/Volumes` symlinks; checks `.CloudStorage`, `Library/CloudStorage`, and the domains `fileproviderctl dump` reports fail-closed and lists every cloud sync root on refusal; turns off Spotlight (`mdutil -i off`), removes the `.Spotlight-V100` index directory (`mdutil -X`, recorded in `CannotUndo`), writes `.fseventsd/no_log` without following symlinks and restarts `fseventsd` once, and adds a Time Machine exclusion when a destination exists (or only disables the FSEvents on-disk log with `keep_spotlight`); persists a durable first-apply receipt that re-applies never overwrite so retry-safe `Revert` restores Spotlight, `.fseventsd/no_log` (including exact prior bytes and mode), and Time Machine exclusion to the state before the first apply; emits a System Settings Spotlight Privacy hand-over with `.noindex` only on kit-owned caches and a control-gated `mdfind`/`mdls` workspace probe when no dedicated volume exists; enables `indexing` by default for `developer` and `agent-host` across `minimal`, `standard`, and `full` tiers with opt-out and curated Apple documentation sources; and supports deferred initial state snapshots in `internal/engine/backup.go` for volume creation.
  (TSK-033)
- `firewall` unit (`internal/units/firewall/`, `docs/firewall.md`, `registry/presets.toml`, EPC-015 Unit 1, TSK-038): configures Linux UFW (default-deny inbound/routed, mesh-VPN SSH allow, explicit `firewall.mdns` `off`/`on`/`on-interfaces` keeping `5353/udp` off the mesh-VPN interface) and `/etc/avahi/avahi-daemon.conf` (`publish-workstation=no`, preserving operator `deny-interfaces`, `allow-interfaces`, plus `avahi-daemon` stop/disable when `off` and newly-added LAN interface drift detection in `Verify`/`Status`), configures macOS Application Firewall (`socketfilterfw` stealth mode and Bonjour incoming-block without touching `pf`), surfaces mDNS default reason/source/impact and macOS gaps directly in `Plan`, enforces the run+boot-bound dead-man timer / `remote_access=off` console confirmation / earlier-boot recovery claim / mesh-VPN preservation gates, and proves real-engine `Apply` rollback, real `eng.Resume` recovery, and retryable digest/drift-verified `Revert` (live `wskit` CLI wiring stays in `EPC-003` and `Engine.Revert` in `EPC-005`).
  (TSK-038)
- Two-step GitHub repository owner setup with previews, workflow prerequisite checks, and branch protection based on checks observed on the default branch (TSK-040).
- The `agent-placement` unit (`internal/units/agentplacement`, EPC-010, TSK-046) puts agent work inside the agent-work ceiling whatever starts it. A guarded block at the top of `.zprofile`, `.zshrc`, the bash login file and `.bashrc` restarts interactive shells through `~/.local/bin/agent-work-shell` (Linux: `systemd-run --user --scope --slice=agent-work.slice`; macOS: `taskpolicy -c utility` and `nice 5`), with a loop guard and a skip when already inside. The hook is on by default for a dedicated agent account and off, offered in `plan`, in the single-account topology. Optional app launchers (Linux user-unit drop-ins and desktop-file overrides, macOS LaunchAgents) are off by default. The agent-manager terminal shell is a guided hand-over. `verify` lists agent processes outside the ceiling, and a move runs only when the person chooses (Linux `StartTransientUnit` through `busctl`, macOS `taskpolicy` and `renice`). Revert removes the block, the wrapper and the launcher files and keeps the person's own startup lines. The unit joins `registry/units.toml`, the `standard` tier and the `agent-host` purpose, and `registry/capabilities.toml` states the macOS gap and the single-account default. Platform pieces are in `internal/platform/linux/placement.go` and `internal/platform/darwin/placement.go`. See `docs/agent-placement.md`.
  (TSK-046)
- `remote-desktop` unit (`internal/units/remotedesktop/`, `docs/remote-desktop.md`, EPC-017, TSK-048): configures Linux NoMachine (`stage = "remote"` in `registry/units.toml`) for `physical` mode by default (`CreateDisplay 0`, `PhysicalDesktopSharing 1`) or headless `virtual` mode with keyring warnings (refusing `virtual` on macOS), applies work-default privacy settings (`EnableScreenBlanking 1`, `EnableScreenBlankingEffect 0`, `EnableLockScreen 1`) with Wayland input and macOS curtain-mode gap disclosures, keeps `nxserver` masked until the firewall is active and the S5 dead-man barrier is disarmed, preserves file ownership and mode across `Apply`/`Revert`, implements live directive and service drift detection in `Status`, provides macOS Screen Sharing guidance-and-check-only support (firewall + lock-on-disconnect verification and numbered Standard vs High Performance client guides; `stage.macos = "-"` in `registry/units.toml`), and proves real-engine `Apply` rollback, real `eng.Resume` recovery, and retryable byte-for-byte `Revert` (live `wskit` CLI wiring stays in `EPC-003`, `Engine.Revert` in `EPC-005`, and live-host AC-5 desktop proof is an owner follow-up).
  (TSK-048)
- Optional local person-name warning on changed prose before push (`tests/public_scan_person_name.py`, `tests/check_public_release.py`, `tests/public_scan_modes.json`, `registry/tools.toml`, `docs/13-public-release-checklist.md`, TSK-050): scans only changed prose lines (Markdown/text docs outside fenced code blocks, code comments, commit messages, and an optional `--pr-body-file`) using Presidio `presidio-analyzer`, `spacy`, and `en_core_web_sm` (never `en_core_web_lg` by default) pinned by version, source, and SHA-256 checksum in `registry/tools.toml` (with `python-package` validation in `internal/registry`); runs locally only in warn-only mode (`warn` or `off`, printed on every run), exits immediately with a note in CI, enforces a 2.5-second wall-clock budget with graceful single-note skips on timeout, missing tools, or analyzer crash, never prints matched text or fails a push, and applies tracked SHA-256 exemptions from `tests/public_scan_exemptions.json`.
  (TSK-050)
- A link health checker for reference links (`internal/registry/linkcheck/`, TSK-1006): each link gets exactly one of `ok`, `moved` (with the new URL), `broken`, `refused` or `invalid`, with the HTTP status and a reason. It only reads: HEAD, then GET only after 405 or 501, a fixed user agent, no cookie or authorisation header, and at most 64 KiB of any body. A link moved only when its own answer is a permanent redirect; temporary redirects are followed up to five hops; a redirect to plain http, to another scheme, to localhost or to a loopback, private, link-local, shared, multicast or unspecified address is broken and names the rule. An IPv6 address that carries such an IPv4 address (NAT64, local-use NAT64, 6to4, Teredo, IPv4-translated or IPv4-compatible) is refused by the same rule. A result never repeats a credential: user information is removed from the listed URL, and a parse failure gives a fixed reason. It retries once after 429 or 5xx, bounds each request with a timeout, runs at most four requests at once, sorts results by ID, and stops when its context ends. `NewClient` follows no redirect, keeps no cookies, uses no proxy, refuses TLS below 1.2 and refuses to connect to those addresses after name resolution. Reading `registry/sources.toml`, staleness and the scheduled watch job come later in EPC-027.
  (TSK-1006)
- The core for verified kit pin moves in a private fleet (`internal/fleet/lock/`, TSK-1010): reads `kit.lock` (exactly one version line, no link); moves it only forward under semantic versioning, refusing the same version, a downgrade, a pre-release to an older final release and an invalid version, plus an injected platform-support check; verifies a local release folder before it changes the pin, parses `SHA256SUMS` strictly and checks the binary's SHA-256; and writes `kit.lock` atomically only after a plan whose inputs are unchanged. A target whose `kit.lock` line would be over the read limit is refused at `Plan`. When the folder sync fails after the rename, `Apply` returns `ErrNotDurable`, and `kit.lock` already holds the new version. The planner still requires a signature file beside `SHA256SUMS` and the fleet's `policy/allowed_signers`, so it does not accept this release, which carries checksums only. No command uses it yet. The `wskit fleet lock` command and the download come later.
  (TSK-1010)
- One kit pin move at a time on a fleet checkout (`internal/fleet/lock/`, TSK-1015): `Apply` takes an exclusive, non-blocking `flock` on the fleet root folder before it rechecks its inputs and holds it until `kit.lock` is renamed and the folder synced. A second `Apply` on the same checkout fails at once with `ErrMoveInProgress`, naming the fleet root, and writes nothing; a fleet root that is a link or not a folder is refused with `ErrInvalidRequest`. The lock covers one machine; moves on two machines are kept apart by the fleet repository's review of each `kit.lock` commit, and a network filesystem may not honour `flock`.
  (TSK-1015)
- `agent-settings` unit (`internal/units/agentsettings/`, `docs/agent-settings.md`, EPC-009, TSK-1035): adds the `ScopeUser` Go `agent-settings` unit for `contract.UnitAgentSettings` on Linux and macOS (`stage=agent`, depends on `tools`), applying declared no-prompts defaults, the Claude instructions route (AC-13), and the narrow `agy` Orca allow rule (AC-9) across every configured profile home (preserving existing JSON keys and TOML `[table]` structure without duplicate keys), verifying effective `agy` mode (AC-10), exporting library helpers (not auto-run in `Apply`) for owner-allowlisted Codex folder-trust sync (AC-6), project override detection (AC-5), and on-demand exact-path Claude Linux sandbox placeholder inspection/removal (AC-8), reusing `platform.CheckTrustedAncestors`, and covering byte-for-byte metadata revert, rewritten-`agy` create/replace revert, and interrupted-revert recovery.
  (TSK-1035)
- Registry pin-bump workflow (`internal/registry/bump.go`, `tests/check_repository.py`, EPC-026 AC-1, TSK-1044): implements the 5-stage `lookup -> compatibility -> vetting -> permission -> pin + record` pipeline rejecting floating/`latest`/range versions, verifying platforms/constraints/checksums/smoke tests and vetting before advancing (failing closed before smoke tests on checksum or signature errors), enforcing human-merged PR approval bound to tool, version, checksum, and PR head SHA (auto-merge forbidden; explicit operator approval for sensitive boundaries), updating single `[[tool]]` pins in `registry/tools.toml` while preserving comments and other entries, and enforcing exact semver pins in `tests/check_repository.py`.
  (TSK-1044)
- Verified release staging and safe prune (`internal/staging/`, EPC-026 / TSK-1045): stages checksum-verified releases under `/opt/agent-workstation-kit/releases/<version>/` with pre-`MkdirAll` ancestor checks, raw `..` rejection, `O_CREATE|O_EXCL` extraction, full mode-bit and ownership verification on reused releases, pre-swap ownership chain checks, flock-serialized atomic `current` swaps, and safe `Prune` refusing active, advertised rollback-point, armed dead-man timer, symlinked-root, and `os.SameFile` case-alias targets.
  (TSK-1045)
- Non-root Linux GNOME desktop notification settings and read-only `/var/crash` doctor check (`internal/cli/doctor.go`, `internal/cli/agent_settings.go`, `internal/platform/linux/gsettings.go`, `internal/units/agentsettings/gnome_notifications.go`, `internal/units/doctor/crash.go`, `scripts/lib/setup_cli.py`): wires `wskit agent-settings plan|apply|verify|revert|status|explain` to a `gsettings` `StateProvider` and `GnomeNotificationsUnit` that verifies an active GNOME desktop session, user D-Bus socket, and initialised dconf runtime state so preview is side-effect-free and headless or non-Linux hosts skip cleanly, checks key writability before mutating, skips unchanged keys during restore so policy-locked keys do not strand recovery, idempotently sets `org.gnome.desktop.notifications` `show-in-lock-screen=false` and `org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/` `enable=false` for non-root desktop accounts (refusing UID 0), and reverts to the prior recorded value or `true`; wires `wskit doctor`, `wskit doctor verify`, and `scripts/setup-workstation.sh doctor` to scan `/var/crash` read-only for regular `*.crash` files while keeping `apport` enabled, quoting each filename on a single alarm line, and skipping cleanly on non-Linux or missing `/var/crash`; and documents keeping `apport` enabled plus the Linux gate/test-runner clean-exit rule in `docs/02-linux-setup.md`, `docs/09-validation-and-operations.md`, and `docs/runbooks/day-zero-linux.md`.
  (TSK-1050)
- Toolchains pinned by managed repositories (`internal/units/runtimes`, TSK-1052): the new `runtimes.repos` key lists repositories whose `go.mod`, `rust-toolchain`, `rust-toolchain.toml`, `.nvmrc`, `.node-version`, `.tool-versions` and `mise.toml` pins the runtimes unit reads without changing anything. The plan lists one `mise:install:<tool>@<version>` change per pinned version. Apply runs `mise install <tool>@<version>` outside the repository and enables `idiomatic_version_file_enable_tools` so the exact version is active in each repository. Verify checks it with `runtimes.repo_pins`, and a repeat apply changes nothing. Inexact, unparseable, unsupported, conflicting, unavailable or unverified pins stop the plan with a diagnostic naming the repository, pin file and version, and the unit never falls back to the host version. By default the unit checks each version upstream with `mise ls-remote` and reads the active version with `mise current` and `mise where`; it fails closed when mise is missing or a query fails. Every version in a pin file is checked, so a second, different version on a line or in a list is a conflict. Pin files over 1 MiB are refused before they are read, and versions with a malformed prerelease suffix such as `1.2.3-..` are refused. See `docs/runtimes.md`.
  (TSK-1052)
- The managed Zsh baseline exports `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` with a default of `40` when unset or empty and preserves any nonempty value.
  (TSK-1053)
- An opt-in Linux user service drop-in assigns a terminal worker to `agent-work.slice`. The installer previews by default, and the host audit can check the worker's loaded drop-in and live cgroup.
  (TSK-1054)
- `scripts/assemble_changelog.py`, with `make changelog-check` and `make changelog-assemble`, checks the changelog fragments and moves them, together with the `[Unreleased]` entries, under one dated release heading in `CHANGELOG.md`. It previews by default, and only `--apply` writes and deletes the fragments (TSK-1060).
- `browser-tunnel` unit package (`internal/units/browsertunnel/`, `testdata/tunnel/fixtures.json`, `docs/browser-tunnel.md`, EPC-006, SPC-002): implements the `SPC-002` Go protocol interfaces, single-use `0600` handle store (`Hook` never prints the URL; atomic `os.Rename` `Fetch` with `.used` tombstones and `.claimed`/`.tmp` sweep), strict `redirect_uri` loopback-only validation (`localhost`/`127.0.0.1`/`::1`, ports `1024..65535`), split pre-`ssh` `AckRecord` (exact deadline check) and post-`ssh` `PIDRecord`, anchored `^debug1:` + `ListenerProbe` spoof-proof readiness, dual-family IPv4/IPv6 port bind check, `flock` per-port lock with fail-closed `RecoverStaleJob`, separate-agent topology `OutcomeSkipped` gating, disk-backed `Status`, and real-engine `Apply`/`Verify`/`Revert` with interrupted-revert resume (real `systemd --user`/`launchd` supervisors, live `/proc`/`lsof` probes, and `wskit tunnel` CLI subcommands land in `EPC-003`).
  ([#88](https://github.com/sathyassn/agent-workstation-kit/pull/88))
- `shell` unit (`internal/units/shell/`, `dotfiles/zshrc.managed`, `docs/shell.md`, EPC-008): installs the managed `# BEGIN wskit-shell` .. `# END wskit-shell` block in `~/.zshrc` via `EnsureBlock` (preserving all foreign content byte-for-byte) plus `~/.zsh_plugins.txt`, guards interactive extras (`antidote`, `compinit`, prompt, aliases) on presence of `CLAUDECODE` or `AGENT_NONINTERACTIVE` (`-o interactive && -z "${CLAUDECODE+x}" && -z "${AGENT_NONINTERACTIVE+x}"`), supports `shell.prompt` (`default`/`starship`/`none`), and verifies `Apply` through the real engine, retry-safe `Revert` against real engine receipts and durable backups, and real `zsh` subshell behaviour (live `wskit` CLI wiring stays in `EPC-003`).
  ([#70](https://github.com/sathyassn/agent-workstation-kit/pull/70))
- MCP catalog unit (`internal/units/mcp/`, `registry/mcp.toml`, `docs/mcp.md`, EPC-012): implements `contract.UnitMCP` (`ScopeUser`, depends on `agent-settings`) applying exact-version-pinned `stdio` and HTTPS `http` MCP servers across `~/.config/wskit/mcp.toml`, `~/.claude.json` (preserving unrelated JSON keys, numbers, and user servers), and `~/.codex/config.toml` (`# BEGIN wskit-mcp` .. `# END wskit-mcp`); keeps chat-account connectors off by default unless explicitly opted in; emits sign-in hand-overs for interactive OAuth servers; and proves real-engine apply, verify, and interrupted multi-home revert.
  ([#140](https://github.com/sathyassn/agent-workstation-kit/pull/140))
- `accounts` unit (`internal/units/accounts/`, `docs/accounts.md`, EPC-014 Unit 2): supports `separate` (refusing privileged groups such as `sudo`/`wheel`/`admin`/`docker`/`lxd` on the working account) and `single` topologies, executes native macOS `dscl`/`createhomedir`/`dseditgroup` (disabling password before `UniqueID`/`PrimaryGroupID`/home with partial-failure cleanup) and Linux `useradd`/`usermod`/`gpasswd`/`userdel` commands via `tx.Run`, emits Linux `su -P` hand-overs with login keyring warnings ahead of `sudo passwd` (and a disabled-password note on macOS), ships a `unix.Open(O_DIRECTORY|O_NOFOLLOW)` + `openat(O_NOFOLLOW)` + `fstat` `.tar.gz` home archiver (`ArchiveHome` / `ArchiveWorkingHome` + `VerifyArchiveForManifest`, refusing hardlinks and symlink truncation), checks live `SUDO_USER`/session sign-ins and group drift in `Apply`/`Revert`, and proves real-engine `Apply` plus retry-safe `Revert` (live `wskit` CLI wiring stays in `EPC-003`).
  ([#145](https://github.com/sathyassn/agent-workstation-kit/pull/145))
- `machine-identity` unit (`internal/units/machineidentity/`, `docs/machine-identity.md`, EPC-014 Unit 3): validates and applies hostnames through `linux.HostnameProvider` (`hostnamectl`) and `darwin.HostnameProvider` (`scutil`) via `tx.SetState`, manages the Linux `/etc/hosts` `# BEGIN wskit-machine-identity` loopback block while refusing non-loopback conflicts (`ErrHostsConflict`), and proves real-engine `Apply`, `Verify`, and retry-safe snapshot + file `Revert` (live `wskit` CLI wiring stays in `EPC-003`).
  ([#139](https://github.com/sathyassn/agent-workstation-kit/pull/139))
- `mesh-vpn` unit (`internal/units/meshvpn/`, `docs/mesh-vpn.md`, EPC-016): adds the root-scope Go mesh VPN unit for `contract.UnitMeshVPN` on Linux and macOS, verifying root-owned binaries/ancestors, rejecting unknown keys/`tskey-`/`ask` hostnames, managing `tailscaled` via `StateProvider` and `tx.SetState` (with macOS `launchctl enable`/`bootstrap`/`disable`/`bootout`), emitting structured interactive sign-in hand-overs, verifying tailnet, hostname, tags, and mesh IP, and covering rollback, replace-revert, and interrupted revert.
  ([#77](https://github.com/sathyassn/agent-workstation-kit/pull/77))
- `agentctl` unit (`internal/units/agentctl/`, `docs/agentctl.md`, EPC-019): adds the Linux root-scope Go `agentctl` unit for `contract.UnitAgentctl`, verifying root-owned binaries and parent directories, enforcing AC-1 sudoers invariants (naming only `agentctl` with exact allowlisted subcommands, never `wskit` or wildcards), validating with `visudo -c -f` before atomic `0440` installation, and supporting retry-safe interrupted revert.
  ([#141](https://github.com/sathyassn/agent-workstation-kit/pull/141))
- `workloads` unit (`internal/units/workloads/`, `docs/workloads.md`, EPC-019): adds the Go `workloads` unit for `contract.UnitWorkloads` (`ScopeRoot` on Linux depending on `agentctl`; `ScopeUser` on macOS depending on `accounts`), forbidding `docker` group membership and requiring `/etc/subuid`+`/etc/subgid` on Linux, resolving trusted runtime binaries once (strict root-owned on Linux; executing-user or root-owned Homebrew binaries on macOS), recording `workloads.toml` with deferred root-scope readiness hand-over on Linux and `HOME`+trusted-`PATH` readiness probing on macOS, and covering interrupted revert.
  ([#142](https://github.com/sathyassn/agent-workstation-kit/pull/142))
- `snapshots` unit (`internal/units/snapshots/`, `docs/snapshots.md`, EPC-020): adds the Linux root-scope Go snapshots unit for `contract.UnitSnapshots` resolving the filesystem backend and optional ZFS dataset read-only in `Plan`, running `btrfs`/`zfs` snapshot creation inside `tx.Run` containment in `Apply` (with `Describe.Irreversible`/`Plan.CannotUndo` declarations and idempotent repeat `Apply`), guaranteeing snapshot outcomes never change the exit code and revert never depends on snapshots (with `engine.Engine` apply/verify tests and unit-level interrupted-revert tests until `EPC-005` wires full engine revert).
  ([#83](https://github.com/sathyassn/agent-workstation-kit/pull/83))
- Workspace unit (`internal/units/workspace`, EPC-021): creates the user workspace root and subdirectories, clones configured Git repositories with URL, branch, and symlink guards, tracks non-file layout state through `StateProvider` for rollback and fresh-process `engine.Resume`, and fails closed before deleting a repository during revert or restore if it has uncommitted/ignored files, stashes, a detached `HEAD`, unpushed commits or tags, or linked worktrees.
  ([#76](https://github.com/sathyassn/agent-workstation-kit/pull/76))
- `audit-agent` unit (`internal/units/auditagent/`, `docs/audit-agent.md`, EPC-022): adds the `ScopeUser` Go `audit-agent` unit for `contract.UnitAuditAgent` on Linux and macOS, verifying upstream S8b units (`shell`, `tools`, `agent-settings`, `mcp`) via a fail-closed `DependencyVerifier` interface, enforcing non-root account and path-trust guards, reporting a `Plan` blocker when the export parent directory is missing (matching `engine.Engine` until `EPC-005`), writing a redacted non-authoritative summary JSON (never authority for root steps or `stable` tagging), and covering rollback and interrupted revert.
  ([#146](https://github.com/sathyassn/agent-workstation-kit/pull/146))
- `doctor` unit (`internal/units/doctor/`, `docs/doctor.md`, EPC-022): adds the `ScopeRoot` Go `doctor` unit for `contract.UnitDoctor` on Linux and macOS (`stage=audit`), committing masked `0600` full root log + redacted public export output on disk (AC-7 per-run `<run-id>/` directory layout deferred to a follow-up task), surfacing drift with `adopt`/`re-apply`/`ignore` choices and exit-6 `ReadDriftError` (for `EPC-003` CLI wiring), 90-day OS end-of-support warnings, declared-policy and host-health evaluators, read-only coordinated reboot plans, fail-closed `AuditProvider` and root path trust checks, and interrupted-revert recovery.
  ([#147](https://github.com/sathyassn/agent-workstation-kit/pull/147))
- Schema 4 layered configuration library (`internal/schema/v4/`, `docs/reference/config-schema.md`, EPC-025): adds Schema 4 layered resolution (`default`, `derived`, `preset`, `file`, `cli`) aligned with `registry/presets.toml` (`developer`/`agent-host` purposes, `minimal`/`standard`/`full` tiers, purpose-derived `single`/`separate` topology), `Explain` provenance, derived defaults with no guessed git identity and secret/control-char/reserved-account refusal, quick/custom interview question ordering (`purpose -> tier -> topology -> plan`), exact digest parity between interview answers and `--set`/`--add`/`--remove`/`--config` mutations, and CI staleness verification of the generated Markdown schema reference (CLI command wiring follows under `EPC-003`).
  ([#84](https://github.com/sathyassn/agent-workstation-kit/pull/84))
- Fleet adoption runbook and migration guide (`docs/runbooks/converge-existing-host.md`, `docs/fleet-migration.md`, `docs/README.md`, EPC-032): documents `wskit` 1.0.0 host convergence with an as-found baseline, recording earlier hand changes in `records/HOST.toml`, mesh-VPN SSH proof and `wskit disarm`, stopping legacy VPN tunnels before migrating to `wskit vpn` and `wskit fleet` values, and retiring legacy fleet scripts after canary verification.
  ([#90](https://github.com/sathyassn/agent-workstation-kit/pull/90))
- The read-only resource assessment reports total RAM and swap on macOS and accepts `--account NAME` on Linux and macOS for process count, resident memory and CPU totals.
  ([#112](https://github.com/sathyassn/agent-workstation-kit/pull/112))
- Workstation guardrails and maintenance tooling (`scripts/agent-runaway-watchdog.py`, `scripts/run-bounded`, `scripts/proactive-worktree-cleanup.sh`, `scripts/os-update-check.py`, `scripts/apply-os-updates-linux.sh`, `config/systemd/user/`, `config/launchd/`): adds the Linux/macOS 4-dimension runaway watchdog (with pre-signal PID-reuse identity verification via `/proc` on Linux and fail-closed `ps` verification on macOS/non-Linux) and systemd/launchd templates, the `run-bounded` command wrapper, hardened Linux user-slice OOM/cgroup policy at formula v3 (`scripts/apply-resource-policy-linux.sh`, `scripts/lib/common.sh`, `scripts/lib/phase_verification.py`, `scripts/validate-host.sh`: 16 GiB desktop reserve at >=32 GiB RAM, 50% oomd pressure limit with oomd checks gated on `systemd-oomd` presence, 1 GiB disk-only swap cap, ordered 75% `orca_agents.slice` / 85% `agent-work.slice` / 100% `user-<uid>.slice` ceilings, `--protect-desktop-uid`, and refusal of earlier receipts requiring revert then reapply), proactive worktree cleanup, and OS update check and owner-authenticated Linux update helpers with unit and shell tests.
  ([#93](https://github.com/sathyassn/agent-workstation-kit/pull/93))
- A pushed version tag builds and publishes a `wskit` release (`.github/workflows/release.yml`): GitHub checks that the tag fits `VERSION` and points at a commit on `main`, builds the programs for `linux/amd64`, `linux/arm64` and `darwin/arm64` with `CGO_ENABLED=0`, and publishes them with their SHA-256 checksums in `SHA256SUMS`. The release stays a draft until every file is uploaded and read back, only the publish job can write, and no personal key is needed (TSK-004).
- `make release-rehearsal OUT=FOLDER` (`tests/rehearse_release.py`) builds a test release without GitHub: it tags a clone, runs the commands of the release workflow, installs with the unmodified `scripts/bootstrap.sh`, checks that only a complete release becomes public and that the installer refuses broken releases, and leaves a folder that installs offline on another machine (TSK-004).
- The branch policy allows CodeFlow's `task/TSK-NNN-<slug>` branches for
  standalone tasks and `plan/<slug>` or `plan/EPC-NNN-<slug>` branches for
  planning. `task/` takes that form only; every other prefix keeps its rule
  (`scripts/check_git_discipline.py`, `.codeflow/policy.json`, TSK-1001).

### Changed

- Run the repository and Go CI workflows only for pull requests targeting `main`, pushes to `main`, a nightly run and manual dispatches; a Go test (`tests/workflows/`) checks those triggers and the reported job names.
- Versions: the Python `0.2.0-rc` line is frozen and never released as a final 0.2.0; the Go `wskit` releases as `1.0.0-alpha.N`, `-beta.N`, `-rc.N`, then `1.0.0` (`docs/maintenance/releasing.md`).
- `.codeflow/policy.json` sets `git.security_review` and `git.dep_audit` to `warn`, as CodeFlow 3.1.1 writes them for the full tier, so the CI security review stops failing closed on a missing key.
- The branch policy allows the `codeflow/` prefix, so CodeFlow can publish its ID registry branch (`codeflow/registry`).
- The pre-push hook skips the full `make ci-check` gate for a push that only fast-forwards `codeflow/registry` with commits that add or edit `ids/<KIND>/<n>.toml` files; any other ref, delete, new branch, merge commit or other path still runs the gate, and the commit-range privacy scan still runs on those commits.
- The repository scan allows two exact sandbox wildcards only inside CodeFlow's own folders, and skips link checks there. CodeFlow's model-evaluation skill is left out until its eval case IDs stop matching CodeFlow's own secret scan.
- Keep hosted macOS runners free for `main`: every push to `main` gets its own `CI` and `Go CI` concurrency group, so a later push or manual run no longer cancels it (TSK-1059). The long Go checks and every macOS job run at night and by hand, not on a pull request or a push.
- A pull request records its changelog entry in its own file under `changelog.d/` instead of editing `CHANGELOG.md`, so open pull requests no longer conflict there. `make repo-check` now fails when a pull request that is not a release adds an entry to `CHANGELOG.md`, and when a release leaves fragments behind (TSK-1060).
- `scripts/bootstrap.sh` replaces an older `wskit` that it installed itself. It keeps a file that somebody else put there or changed, never goes back to an older version, and keeps the old program when the new one does not match its checksum, does not run or reports another version. It reports success only when the final path then holds a regular file with the right checksum. A second run downloads and checks its files first; if another run is then changing the program, it stops and leaves the program as it is (TSK-006).
- `wskit plan` shows `indexing` on macOS as skipped, "Not available in this version", because `wskit indexing plan` and `wskit indexing apply` are not wired yet. `wskit indexing explain`, `verify`, `status` and `revert` work, and `docs/units/indexing.md` lists all six. Export a new plan: exports made before this change are refused because `registry/capabilities.toml` changed (TSK-1062).
- **Breaking:** the JSON of `wskit doctor` and `wskit doctor verify` has `schema_version` 2. `ok` is `null` for a skipped check, where it was `true`, and `status`, `scope` and `host_audit` are new. A script that reads it must accept version 2, read `status` (`ok`, `alarm` or `skipped`), and treat `"ok": null` as not checked, never as healthy. The exit codes are unchanged (TSK-1062).

### Fixed

- A failed `wskit` apply or undo no longer overwrites a file that somebody else changed while it ran. It compares each file directly before it puts the old one back, and leaves and names a file that is neither the old one nor its own. If a folder, a file with a second hard link or a file that it cannot read is in that place, it still stops with exit status 4 and the run stays open. After a crash the recovery cannot tell whether the last write happened, so it takes the last two recorded states for its own and replaces an edit that equals one of them. A save in the moment between that comparison and the replacement can still be lost (TSK-1001).
- `scripts/check_git_discipline.py` now allows the uppercase CodeFlow task-id token (`TSK-<digits>`) in branch descriptions while keeping lower-case kebab-case required everywhere else and continuing to accept existing lowercase `tsk-<digits>` branches (TSK-1057).
- `.codeflow/git-hooks/reference-transaction` now loads `scripts/check_git_discipline.py` from `HEAD` while keeping transaction input on stdin, falling back to a conflict-free index stage-0 or working-tree checker only when `HEAD` is unborn or lacks the checker, so allowed ref updates succeed during working-copy merge conflicts and orphan/checker-less branch switches while protected-ref policy still fails closed if the checker is missing or invalid; `.codeflow/policy.json` is still read from the working tree (TSK-1046).
- `fleetctl.py validate` now requires ASCII digits (`[0-9]`) instead of Unicode `\d` in `tooling.mise_version`, rejecting non-ASCII numerals at parity with the Go Schema 3 validator.
- A branch that merges `origin/main` can be pushed again. When the remote branch already existed, the pre-push privacy scan (`scripts/check_git_discipline.py`) took every commit since the remote branch's old tip, so it rescanned main's squash commits and refused the GitHub `Co-authored-by` noreply trailer that a pull request merge leaves there. It now leaves out commits reachable from the destination's live branch and tag tips, read with `git ls-remote` at the push location and kept only when this repository holds them, for existing branches as well as new ones. Local remote-tracking refs are no longer trusted, so a branch deleted or rewound on the destination cannot hide a commit from the scan. Commits new to the destination are scanned as before, and when the listing fails, times out or comes back empty only the remote branch's old tip bounds the scan (the whole history for a new branch).
- CodeFlow id reservations can be pushed again. The pre-push hook (`scripts/check_git_discipline.py`) names commits pushed only to `codeflow/registry` with the scan's new `--registry-commits` option, and for those commits alone the email and identity rules skip the `issuer` line of `ids/<KIND>/<NNN>.toml` when that line holds exactly a GitHub noreply address. Every other line, path and ref is scanned as before (TSK-008).
- The `private-dns` check allows Go's local-time selector (the `Local` member of package `time`) as one more exact allowed value; the check is otherwise unchanged. Linear-time checks of the public scan now run million-character inputs in a child process that is killed after 60 s, so only a stall fails them. The scan of a typical change prints the time of the best of five runs and fails no test because of it.
- `fleetctl.py run ... --apply` now exits 2 and prints platform-accurate `setup-workstation.sh` executor commands (with recovery/connection-context flags and staged root apply) or the Linux-only error for `agentctl` on macOS, so changes never bypass locks, receipts, source digests or staged-root checks; preview and read-only `audit` stay, docs now show the executor path, and `tests/check_repository.py` fails if a doc shows `fleetctl run ... --apply` again.
- On macOS, `execute-setup.py` now places the privileged host lock under `/Library/Application Support/agent-workstation-kit/run/` (top folder `0755`, run folder created and required at root-owned `0700` on both OSes, checked with `secure_root_path`; a Linux run folder an earlier executor left at `0755` is tightened to `0700` in place on the same inode, any other loose mode is refused) instead of group-writable `/var/run`, with a macOS CI job verifying real root lock contention.
- `install-local-deb-linux.sh` now refuses to install NoMachine `.deb` packages unless the UFW firewall is active with `DEFAULT_INPUT_POLICY=DROP` and `DEFAULT_FORWARD_POLICY=DROP`.
- `agent-work-shell` falls back to the plain shell, with a warning, when it cannot start a scope in `agent-work.slice`, so a terminal never closes immediately.
- The Linux resource policy now caps agent work in a dedicated `agent-work.slice` under the agent's user manager, with memory shares of RAM, systemd-oomd, swap, zram and `/tmp` policy, a receipt and an exact `--revert`; `agentctl start` runs sessions inside it.
- `scripts/agent-work-shell` runs an agent manager's terminals inside `agent-work.slice`; the host audit and phase verifier fail when a claude, codex, grok or agent-manager pty process runs outside it.
- The resource policy overrides vendor oomd defaults so oomd acts only on `agent-work.slice`, shows the current oomd settings in the preview, and treats static, alias and runtime-enabled oomd as enabled.
- An interrupted resource-policy apply no longer blocks `--revert`.
- The Linux resource policy (`scripts/apply-resource-policy-linux.sh`) now uses reserve-based sizing by default (8 GiB desktop or 2 GiB headless fixed reserve plus 2% of RAM, optional `--measure` baseline at 1.5x non-agent slices, `MemoryHigh = MemoryMax - min(10%, 8 GiB)`, `MemorySwapMax = min(25% of swap, 8 GiB)`, `CPUWeight=50`, `CPUQuota` from reserved cores, refusing below 2 GiB), shows every value's derivation in the preview, keeps percentage flags as explicit overrides, and adds optional profile fields `resources.reserve_fixed_gib`, `resources.reserve_cores`, and `resources.cpu_weight`.
- The memory reserve is a share of RAM: `resources.os_memory_reserve_percent` and `--memory-reserve-percent` replace the deprecated `os_memory_reserve_gib` and `--memory-reserve-gib`; the schema migration check accepts that rename.
- The resource policy puts `CPUWeight` on `agent.slice`, the parent that competes with the desktop's `app.slice` and `session.slice`, instead of on `agent-work.slice`, where it had no sibling to divide CPU with.
- Resource-policy apply and revert write every file atomically, hold a lock on the state directory, and record each step before and after it, so an apply or revert stopped at any point can be reverted or finished.
- `--measure` is informational only: it reads every top-level cgroup except the agent's `agent.slice` and never changes the reserve.
- The resource receipt keeps the approved inputs, readings and values; a repeat apply reuses them, and the phase verifier checks the slices against the receipt and against the values systemd holds.
- The resource policy refuses a host whose user manager does not delegate the cpu controller, integer flags that are not plain numbers of at most six digits, a `--memory-max-percent` that leaves less than the reserve or 2 GiB (unless `--allow-small-reserve`), and a symlinked state path.
- Planned zram counts toward the swap total that sizes `MemorySwapMax`, and the preview says when the core reserve is lowered on 1 or 2 CPUs.
- `validate-host.sh` rejects a MemoryMax below 2 GiB, a MemoryHigh not below MemoryMax, a CPUQuota below 100% and a missing MemorySwapMax or `agent.slice` drop-in weight; the profile migration check no longer ignores `reserve_fixed_gib`, `reserve_cores` and `cpu_weight`.
- Resource-policy `CPUWeight` now lives in `/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf` without `ConditionUser=` so it applies to every user's `agent.slice` (backing up any existing drop-in and removing `.d` only if created by apply), new receipts record the formula version and receipts from an earlier version or formula are refused without migration, the verifier parses systemd timespans (`1min`, `2min 4s`, `500ms`, `infinity`) for `CPUQuotaPerSecUSec`, apply/revert verify `/var/lib`, `/var/lib/agent-workstation-kit`, any existing lock file and `/proc/self/fd/9` before locking `/var/lib/agent-workstation-kit/resource-policy.lock` and flush each new state directory and its parent before writing policy files, and `--zram-percent` replaces any active zram size in the swap total rather than ignoring or adding to it.
- `wskit agent-settings apply --apply` and `wskit agent-placement apply --apply`
  no longer stop on the baseline check on a fresh account: the first apply
  records the account-local baseline in the unit's journal before it changes
  anything. The record captures the files the unit declares and is labelled
  `pre-kit`, or `as-found` when the account already holds kit receipts. An
  existing record, or a link at the record path, is never replaced (TSK-019)
- Repository owner setup reads up to 300 push runs on the default branch, page by page, and reports a check it did not see as not seen in the last N runs; a failed page stops it before any write. Its interactive `before-merge --apply` asks for deploy keys, secrets and variables before it writes any other setting (TSK-040).
- The release guide now says to set the new tag in `scripts/bootstrap.sh`, which accepts only the release it names; a test fails when the installer, its runbook and a `1.0.0` series `VERSION` differ (TSK-004).
- A refused or stopped `scripts/bootstrap.sh` no longer leaves new empty folders in the home folder (TSK-006).
- `wskit doctor` and `wskit doctor verify` no longer report a skipped check as healthy. They say that they check only crash reports in `/var/crash` on Linux, and name `scripts/validate-host.sh` for the full host audit (TSK-1062).
- `wskit plan` no longer says that `wskit doctor` checks indexing on Linux (TSK-1062).
- Setup no longer stops on a `.zshrc` that is the unchanged template of v0.2.0-rc.7. The `agent` scope preview names the replacement, and the approved apply keeps a copy as `.zshrc.v0.2.0-rc.7` and installs the current template. The plan ID covers the replacement, and `scripts/install-shell-baseline.sh` needs `--replace-earlier-zshrc` for it. Any other changed file is still refused, now before Antidote is installed, and so is a link to a missing file (TSK-1062).
- `status` for the `agent` scope shows its receipts without reading `.zshrc`, and no longer prints a plan ID; the preview prints it (TSK-1062).

### Security

- The kit builds with Go 1.26.12, which fixes the standard-library vulnerabilities govulncheck reports as reachable in Go 1.26.1 (in `net/http`, `crypto/tls`, `crypto/x509` and others); the newest is GO-2026-7052 (TSK-1016).

### Upgrade notes

- The scripts still set up a workstation, with the repairs listed above, and now report `1.0.0-alpha.1`. A private fleet that moves to this version changes its `kit.lock` to `1.0.0-alpha.1` in a reviewed pull request.
- Export the execution plan for `setup-workstation.sh` again, then preview and approve the new plan ID.
- Setup replaces a `.zshrc` only when it is the unchanged template of `0.2.0-rc.7` and you approved the preview. It keeps a copy as `.zshrc.v0.2.0-rc.7`. To undo, move the copy back.
- If you built `wskit` from the source before, export its plans again and read `status` in the JSON of `wskit doctor`: `"ok": null` means not checked.

## [0.2.0-rc.7] - 2026-11-20

### Added

- One setup entry point, `scripts/setup-workstation.sh`, with a guided walkthrough in Rich or plain text; UI packages are optional. ([#6])
- The walkthrough validates input, asks for typed approvals, and shows progress, status, and retry and role hand-over guidance. ([#6])
- Owner-scope execution from a portable reviewed plan, with host and scope approval, live postcondition checks, private receipts and resume after failure. ([#6])
- Profile-selected APT and Homebrew packages and apps, installed only when missing. ([#6])
- A pinned, signature-reviewed mise bootstrap for new Linux accounts. ([#6])
- macOS local-account creation with hidden vendor password prompts, and verification of managed accounts. ([#6])
- Project-locked Playwright browser checks and a digest-pinned OrbStack container probe on macOS. ([#6])
- Executable TCP, SSH, SFTP and reconnect checks (`check-access`). ([#6])
- `fleetctl setup PROFILE --handoff-draft` prints a reviewable host handoff for a fleet-managed target and writes nothing. ([#8])
- `fleetctl setup PROFILE` readiness checks the committed profile and handoff, clean source checkouts and optional exact revisions, then runs the platform readiness launcher. ([#8])
- `fleetctl setup` never applies changes; execution and resume stay with `setup-workstation.sh`. ([#8])
- `fleetctl setup --execution-context` is forwarded to the readiness launcher, which reports NOT READY unless it is `host`. ([#8])
- An expanded private-fleet template: source-toolkit context, placeholders, repository boundaries, validation, deployment flow and governance. ([#8])
- A Bash 4 validation gate (`make bash-check`) that also fails for a shell that is not Bash, with macOS contributor instructions. ([#8])
- Regression and subprocess-fixture tests for preview, approval, failed-phase resume, repeat runs, drift, tampered source and configuration preservation. ([#6])
- An agent operating manual in `AGENTS.md` (boundaries, map, rules, task recipes, output formats, hand-over format), and `CLAUDE.md` that includes it. ([#10])
- A release procedure in `docs/maintenance/releasing.md`: version choice, changelog section, annotated tag and GitHub release, decided by the owner. ([#10])
- `make repo-check` fails when a change to `scripts/`, `config/` or `templates/` adds no `[Unreleased]` changelog bullet. ([#10])
- `make repo-check` fails when `AGENTS.md` names a path, setup action, `fleetctl` subcommand or flag that does not exist. ([#10])

### Changed

- `CHANGELOG.md` follows Keep a Changelog, with an `[Unreleased]` section grouped by kind and one linked bullet per change. ([#10])
- The README reads in order: what the kit is, how it fits together, quick start, then details; the docs index lists every runbook. ([#10])
- macOS readiness uses the Homebrew Bash that the macOS day-zero guide now installs. ([#8])
- Cancelling the walkthrough, including with end of input, exits 130 instead of 0. ([#6])
- Plan preview warns when the working tree differs from its commit. ([#6])
- Root commands in the docs name the staged copy absolutely and run through a system interpreter, and the runbook states this root rule. ([#6])

### Fixed

- Fleet entry points report a failed `git worktree list` as an error with exit 2 instead of a traceback. ([#8])
- Planning refuses a symlinked fleet root, as `fleetctl setup` does. ([#8])
- macOS handoff drafts use the day-zero `"$PYTHON_BIN"` instead of a bare `python3`. ([#8])
- Remote-hardening verification works with more than one SSH user (`sshd -T` prints one `AllowUsers` line per user). ([#6])
- Human and admin accounts keep their own shell; only the agent account must use zsh. Failed account and SSH checks print their reason. ([#6])
- The Ubuntu package check requires each unit to be enabled, not just one of them. ([#6])
- Tailnet firewall verification accepts plain `ufw status` output, which omits `IN` for incoming rules, so a correct hardening never verified. ([#6])
- Verbose `ufw status` output is also accepted, and outgoing and routed rules never count, in the setup verifier and in `validate-host.sh`. ([#6])
- The shared installer works with Apple's system Bash, and new Mac agent shells find the selected Homebrew. ([#6])
- If the SSH guard record cannot be written, its masks are removed, or named for manual removal when that also fails. ([#6])
- A running phase keeps the journal lock until it exits, so killing only the executor cannot let a rerun run the same phase alongside it. ([#6])
- When a leftover background process holds the lock, the refusal says so and names the lock file to inspect with `lsof`. ([#6])
- Preview, status, doctor and readiness write no bytecode caches; readiness sends `make check` bytecode to a temporary prefix. ([#6], [#8])
- The guided plan export creates no folders, and readiness runs `git` without optional locks. ([#6], [#8])

### Security

- Root runs only from a fully root-owned `/opt/agent-workstation-kit`, for preview and status as well as apply. ([#6])
- As root, the entry point uses system PATH tools and the system bash before any check, because sudo on macOS keeps the caller's PATH. ([#6])
- Root APT installs and SSH-guard release run the same staged-copy check. ([#6])
- As root, staged helpers re-run themselves with an empty environment and run Python isolated without bytecode (`python3 -I -B`); the macOS package step refuses root. ([#6])
- A fresh OpenSSH install stays guarded until hardening validates the firewall and SSH policy. ([#6])
- Remote-hardening verification evaluates `sshd -T -C` for every SSH user and the agent, from loopback and a tailnet address. ([#6])
- Because test mode cannot evaluate every `Match` criterion, it also refuses any `Match` block that sets password, keyboard-interactive or root-login options. ([#6])
- Account verification proves that the agent and service accounts hold no sudoers command grant. ([#6])
- Planning, `fleetctl setup`, `fleetctl init --fleet-root` and both readiness launchers refuse a private fleet root inside the public kit. ([#6], [#8])

### Upgrade notes

- Schema 3 profiles remain valid; the new package and account choices are optional.
- Use `scripts/setup-workstation.sh` to export a new execution plan, and preview each owner scope before approving it.
- Existing configuration and conflicting installed versions are preserved; a reviewed merge or upgrade may be needed.
- Keep root applies in matching root-owned `/opt` snapshots, never `sudo` on a user checkout, and use one private journal per executing account.
- Software fixtures do not qualify a fresh physical Ubuntu or Mac install, account and Secure Token behaviour, SSH package scripts and recovery, or GUI and reboot acceptance.
- Keep fleet pins unchanged until independent review and live qualification.

[#6]: https://github.com/sathyassn/agent-workstation-kit/pull/6
[#8]: https://github.com/sathyassn/agent-workstation-kit/pull/8
[#10]: https://github.com/sathyassn/agent-workstation-kit/pull/10

## Earlier untagged release candidates

The release candidates below were recorded before releases were tagged. None
of them has a Git tag or a GitHub release.

### 0.2.0-rc.6 (untagged)

- Added a preview-only resumable setup plan with target/content binding and
  private evidence checkpoints for Ubuntu and macOS.
- Added generic remote Mac listener/TCP-before-pairing, Orca reconnect,
  named-user Apple Screen Sharing, transfer, sleep and recovery acceptance.
- Distinguished source worktrees from staged snapshots, full revision/version
  evidence from remote freshness, and host attestation from sandbox probes.
- Enabled non-pruning ref packing with a protected branch that has no upstream;
  tested the installed hook lifecycle and retained ambiguous deletion guards.
  Default ref pruning remains a documented maintenance limitation.
- Clarified native Ethernet qualification, installer recovery boundaries,
  architecture-specific Homebrew and independent per-role authentication.

Upgrade: schema 3 remains unchanged. Run pilot readiness from the source
worktree in an ordinary target-host terminal with `--execution-context host`.
Keep journals outside the public kit; review the new plan and checkpoint scope
before resuming. Optional app/source choices still require a reviewed private
supplement and manual vendor steps. This candidate has no fresh Ubuntu or Mac
hardware qualification; keep the fleet pin unchanged pending live evidence,
independent review and approved release publication.

### 0.2.0-rc.5 (untagged)

- Closed final cross-model release-review gaps in resource-limit boundaries,
  macOS identity/runtime consistency, remote-access hardening, agent session
  delegation, pilot validation, public CI and contributor/security guidance.
- Added regression coverage for the corrected first-use and policy paths.
- Allowed GitHub-authenticated Dependabot branch names and generated PR/commit
  bodies while retaining conventional subjects, secret scans, and test gates.

### 0.2.0-rc.4 (untagged)

- Promoted macOS to a first-class documented target with an ordered day-zero
  path from Setup Assistant through supervised setup-agent handoff.
- Documented operator access from macOS, Windows, Linux, iPadOS, iOS and Android,
  including transport, desktop, shell, file-transfer and recovery boundaries.
- Replaced environment-specific public examples with neutral namespaces and
  added release checks that reject non-neutral concrete hostname examples.
- Hardened macOS snapshot staging, readiness runtime/profile checks and
  privileged trust boundaries after interactive Claude and Grok reviews.
- Reworked the documentation into one explicit entry path and one authoritative
  page per topic; removed historical model-review transcripts from user docs and
  fully introduced the selected remote KVM products.
- Adopted Codeflow's Git discipline as a self-contained branch, commit,
  pull-request, protected-ref, secret, and pre-push policy with local hooks and
  hosted enforcement; the public toolkit has no private Codeflow dependency.

### 0.2.0-rc.3 (untagged)

- Added one ordered day-zero Linux path from first boot through supervised
  setup-agent and operational-agent handoff.
- Added a non-privileged startup readiness command with unit coverage.
- Added a complete documentation map, page navigation, concise contents lists,
  explicit privileged staging instructions and automated discoverability/link
  checks.
- Require the approved private profile to be committed before staging, publish
  toolkit/fleet snapshots through a rollback-capable temporary area, and reject
  symlinked or dirty private-fleet inputs during readiness checks.

### 0.2.0-rc.2 (untagged)

- Added a fleet-unique, human-friendly `machine.display_name` without weakening
  the stable technical hostname and UUID conventions.
- Added a preview-first identity phase that sets Linux pretty names or macOS
  Computer Names and atomically installs a root-owned local identity manifest.
- Added local identity drift, runtime-hostname, and NSS-resolution checks plus
  serialized, case-insensitive fleet display-name collision prevention. The
  canonical ASCII label alphabet rejects mixed-script and whitespace lookalikes;
  local resolution must terminate on a host interface or loopback address.
- Added explicit GitHub, GitLab, and Atlassian provider-principal inputs plus
  service-account creation, credential-brokering, CLI, MCP, and recertification
  guidance.
- Added schema v3 and a read-only schema-2 migration checker/runbook. Hardened
  the privileged identity directory, hostname-resolution preflight, credential-
  shaped input rejection, no-follow allocation locking, retirement/nested-profile
  gates, multi-operator identity rules, error recovery, and audit coverage.
  Privileged identity and remote-hardening applies now verify Tailscale peers or
  inspect process ancestry, so `sudo` cannot turn an SSH session into an
  apparent local-console session merely by clearing `SSH_CONNECTION`.

### 0.2.0-rc.1 (untagged)

- Renamed the toolkit to `agent-workstation-kit` and adopted the final
  `namespace-class-NNN`, `agent-NN`, and assigned `admin-NN` conventions.
- Added schema v2 with deployment ownership, persistent UUIDv4, asset and
  hardware identity, explicit resource headroom, deferred KVM, and Secure Boot.
- Added safe draft generation, external private-fleet support, toolkit locking,
  cross-profile collision checks, and retired-hostname enforcement.
- Added a reusable private-fleet template and separated public automation from
  private inventory.
- Added Minisforum MS-S1 Max acceptance and pinned RTL8127 DKMS guidance that
  retains Secure Boot, verifies MOK enrollment, builds source unprivileged, and
  tests kernel-update prerequisites.
- Updated Linux/macOS workflows, source-control identities, security boundaries,
  release checks, and the bundled setup skill.
- Made apply mode flag-only even under a hostile inherited environment, split
  read-only and mutating `agentctl` delegation, and added exact tmux targeting.
- Pinned Herdr and shell plugins, added toolkit-lock enforcement to every
  external-fleet command, and added migration and public-consistency checks.
- Made remote hardening require an explicit console/Tailscale-SSH context,
  labeled automated versus manual evidence, and added a fail-closed public
  conduct-contact gate.

### 0.1.0-rc.1 (untagged baseline)

- Added preview-first bootstrap, account, access, tooling, workload, resource,
  and host-audit automation.
- Added the shared-account session broker, initial profiles, tests, and guides.
