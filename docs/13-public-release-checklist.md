# Production and public-release checklist

[Previous: fleet rollout](12-fleet-rollout-and-change-management.md) · [Documentation home](README.md) · [Repository home](../README.md)

Complete this for the exact commit proposed for publication. Repository checks
do not replace legal approval or live-machine evidence.

## Repository and legal

- [x] Generic name: `agent-workstation-kit`.
- [x] Apache License 2.0 present; no dual-license ambiguity.
- [x] Public toolkit separated from private fleet inventory.
- [x] Version and changelog updated together.
- [x] Codeflow-derived policy, self-contained checker, local hook shims, and
      hosted policy check are checked in.
- [x] Owner confirms publication under the selected license.
- [x] Private conduct reports use GitHub private vulnerability reporting.
- [x] Scan the complete final Git history with an approved secret scanner.
- [x] Review the complete root history before its first push.

## Engineering

- [x] `make ci-check` passes on the exact clean local commit.
- [x] Hosted CI passes on the exact published commit.
- [x] The private conduct-report path is configured and `make public-check` passes.
- [x] Claude and Grok independent reviews are completed and resolved for the
      local RC and supervised pilot scope; durable review evidence belongs in
      the applicable PR or private assurance record, not user documentation.
- [ ] Ubuntu MS-S1 Max pilot, Secure Boot/MOK, RTL8127 kernel-update test,
      NoMachine identity behavior, and realistic four-session load are recorded.
- [ ] macOS guidance is exercised on selected Apple hardware; until then, every
      unverified live-host claim remains explicitly marked as pending evidence.
- [ ] Preview, repeat-apply, rollback, backup/restore, and recovery evidence exists.

## Hosted repository

- [x] Obtain explicit owner approval before creating the public GitHub repository
      or pushing.
- [x] Create the empty public repository without uploading unreviewed data.
- [x] Protect the default branch with pull requests, passing CI, and independent
      approval. For a new GitHub repository, follow the owner setup below.
- [x] Check that the required CI names match the release policy.
- [ ] Verify the commit, branch, and PR-body policy blocks a deliberately invalid
      hosted test branch.
- [x] Prevent force pushes/deletion; keep Actions read-only by default.
- [x] Enable private vulnerability reporting and verify its repository API state.
- [x] Enable secret scanning, push protection, and Dependabot where the GitHub
      plan supports them.
- [ ] Confirm agent identities cannot approve or merge their own work.
- [x] Clone from the hosted source into a clean directory and rerun all checks.

### Repository owner setup

Use GitHub CLI signed in as a repository administrator. Run both steps from a
reviewed checkout with that repository as the GitHub.com `origin`.

1. Before merging the workflow PR, run the preview from its checkout. Review the
   workflow pins and the prerequisites it discovers, then apply.

   ```bash
   scripts/maintenance/owner-setup.sh before-merge
   scripts/maintenance/owner-setup.sh before-merge --apply
   ```

   The script checks external action references for full pins and enables
   GitHub's full-SHA requirement for Actions. It reads literal job environments
   and repository-scoped `secrets.NAME` and `vars.NAME` references in the kit's
   block-style workflow syntax, including
   literal bracket lookups. A workflow can declare a repository deploy key in
   a YAML comment such as `# owner-setup deploy-key: workflow-reader`. Apply from
   an interactive terminal. Enter secret values at the `gh` prompt and supply
   only the public `.pub` file when asked for a deploy key. These prompts come
   first, so stopping at one leaves the SHA requirement and environments
   unchanged.
2. Merge the reviewed workflow PR. Wait for its workflows to run on the
   default branch, then preview and apply protection.

   ```bash
   scripts/maintenance/owner-setup.sh after-workflows
   scripts/maintenance/owner-setup.sh after-workflows --apply
   ```

   The release policy requires `repository-validation`, `secret-scan`,
   `macos-host-lock`, and `public-scan / result`. The command applies an active
   default-branch ruleset with code-owner review and the policy checks found in
   the last 300 push runs on the default branch. It names each check it did not
   see and how many runs it read. Rerun the step after they appear. Apply requires `public-scan / result` and refuses to drop a
   previously configured check.
3. Repeat each step with `--apply` to confirm it reports `No changes needed.`
   Verify the required checks and code-owner review in GitHub before release.

### First hosted import

An empty repository has no default branch for a pull request. Bootstrap it
without bypassing the protected-branch hook:

```text
reviewed local tree
        |
        v
push the reviewed commit to chore/initial-publish
        |
        v
create main at that exact commit through the GitHub API
        |
        v
run hosted CI -> protect main -> delete bootstrap branch
```

1. Run `make ci-check`, `make public-check`, and the full-history secret scan on
   the exact clean commit approved for publication.
2. Push that commit to `chore/initial-publish`; the pre-push gate runs normally.
3. Create `refs/heads/main` at the same commit with the GitHub API and make it
   the default branch. Confirm the two commit IDs are identical.
4. Preview and apply `before-merge` from the reviewed checkout. Wait for the
   push workflow runs on `main` (`public-scan.yml` can be started by hand on
   `main`, but `after-workflows` ignores manual runs; if no push run fired
   when creating `refs/heads/main`, trigger one with a push to `main`), then
   preview and apply `after-workflows` once their default-branch checks appear.
   Confirm the four release-policy checks.
5. Delete `chore/initial-publish`, clone the public source into a clean directory,
   and rerun both local gates. All later changes use reviewed pull requests.

This one-time bootstrap preserves the reviewed history and never pushes directly
to the protected local branch. It is only valid for a new, empty repository.

## Deterministic public-safety scan

`tests/check_public_release.py` scans every tracked file and every tracked path
for personal and identifying details without any secret or name list. It runs
in the pre-push hook (`make ci-check`), in `make public-check`, and in CI on
both Linux and macOS.

### Detectors and exact allow lists

Every detector defaults to `block` mode in `tests/public_scan_modes.json`:

| Rule | Detects | Exact allow list (matched only after folding) |
|---|---|---|
| `email` | Email addresses | Exact domains `example.com`, `example.org`, `example.net`, `example.invalid` |
| `phone` | International E.164, formatted phone numbers, and digits-only phone values under phone/mobile/tel/cell or `contact number` keys | Documented placeholder numbers (`+1-555-555-0100`, `+1-555-555-0101`, `+1-555-555-0199`, `+44 20 7946 0000`) |
| `ipv4` | Private and public IPv4 addresses, plus partial private prefixes (RFC 1918, RFC 6598 CGNAT, RFC 3927 link-local) | Documentation ranges `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`; loopback `127.0.0.1`, `127.0.1.1`; `0.0.0.0`, `255.255.255.255` |
| `ipv6` | Private and public IPv6 addresses | Documentation range `2001:db8::/32`; loopback `::1`; unspecified `::` |
| `mac-address` | Colon, hyphen, and dot-quad MAC addresses | RFC 7042 documentation range `00:00:5e:00:53:00` through `00:00:5e:00:53:ff`; null and broadcast |
| `home-path` | `/Users/<name>`, `/home/<name>`, and Windows `Users\<name>` paths | Exact placeholder usernames (`alice`, `bob`, `agent`, `agent-01`, `admin`, `admin-01`, `operator`, `user`, `username`, `example`, `runner`, `ubuntu`, `dev`, `acme`, `lab`) |
| `private-dns` | `*.ts.net`, `*.internal`, and `*.local` names | Exact placeholder hosts (`host-a.ts.net`, `host-a.internal`, `host-a.local`, `host-a.example.ts.net`, `example.ts.net`, `example.internal`, `example.local`, `localhost.local`) and Go's local-time selector (the `Local` member of package `time`), in any file |
| `cloud-id` | AWS ARNs/account IDs, GCP project/billing IDs, Azure subscription/tenant IDs, Cloudflare account IDs | Documented placeholder IDs (`123456789012`, `000000000000`, `111122223333`, `example-project`, `acme-example-project`, all-zero and all-one UUIDs) |
| `chat-tracker-id` | Slack, Discord, Atlassian/Jira, and explicit chat/tracker user IDs | Documented placeholder IDs (`U00000000`, `U00EXAMPLE`, `000000000000000000`, `000000:00000000-0000-0000-0000-000000000000`) |
| `secret` | Cloud access keys, GitHub/GitLab/Slack/Tailscale/Google tokens, private key headers | AWS documentation example access key ID |

Before detection, inputs are decoded (UTF-8, UTF-16 with BOM or strictly
validated printable UTF-16 text, JSON `\u` and `\/` escapes, URL `%XX` escapes)
across original, every intermediate stage, and final decoded forms up to 4 levels
deep, and folded (NFKD/NFKC, format and combining marks,
Cyrillic/Greek/punctuation lookalikes, case, zero-padded octets, and glued
prefixes). Accepted limits: bare digit runs with no phone context (no `+`,
phone separators, or phone/mobile/tel/cell key) are out of scope to avoid false
positives on timestamps and numeric IDs; harmless text nested deeper than 4 levels
of escape encoding fails closed. Any file containing NUL bytes is refused
as binary unless `tests/public_scan_binary_exceptions.json` names its exact path
and SHA-256 content hash.

Markdown files (`.md` and `.markdown`, in any case) get extra whole-file
decoded views, so encodings in Markdown `![...]` alt text and HTML `alt="..."`
are scanned as a reader would see them. The function `_markdown_views` in
`tests/check_public_release.py` builds them. Each pass, for every view the
previous pass found, records each new view it makes: one with HTML character
references decoded and one with ASCII-punctuation backslash escapes (`\.`)
decoded. Character references are named such as `&commat;`, decimal such as
`&#64;` or hexadecimal such as `&#x40;`, with any number of leading zeros. These
stay literal: an unknown name; after leading zeros are stripped, more than 7
decimal or 6 hexadecimal digits; a code point above U+10FFFF; and a surrogate.
A decoded CR or LF becomes a space, so the view keeps the original's lines.
Decoding repeats until a pass finds nothing new, so a reference encoded twice
(`&amp;#64;`) or mixed with escapes is decoded fully, and the scan checks the
original and every view. If a fifth pass would still find a new view, that is,
more than 4 levels of nesting, the file fails closed with `nested Markdown
character references or escapes exceed maximum decode depth`.

Findings print only the file, line, and rule, never the matched text. If a file
path itself triggers a detector, the entire path is printed as `<redacted-ID>`.
Every blocking failure path fails closed (empty or failed file listing, a
detector raising or skipped, decode errors, or exceeded file-size, entry-count,
or finding caps).

### Detector modes

`tests/public_scan_modes.json` assigns every rule one of `block`, `warn`, or
`off`. All ten deterministic detectors and `identity` default to `block`;
`keyed-list` defaults to `off`; `person-name` defaults to `warn` and accepts
only `warn` or `off`. Any rule set away from its default is printed on every
run under `Non-default detector modes:`, and `person-name` always prints its
active mode (`Person-name check mode: warn` or `off`) so it never runs
silently.

### Optional local person-name warning (`person-name`)

`tests/public_scan_person_name.py` (invoked by `tests/check_public_release.py`
during local pre-push commit scans and optional `--pr-body-file` checks) warns
a contributor when changed prose looks like it contains a person's name:

- **Local only, warn-only, never in CI**: when any CI environment variable
  (`CI`, `GITHUB_ACTIONS`, `GITLAB_CI`, `BUILDKITE`, `CIRCLECI`, `TRAVIS`,
  `JENKINS_URL`, `TF_BUILD`, `TEAMCITY_VERSION`, `BITBUCKET_BUILD_NUMBER`, or
  `CODEBUILD_BUILD_ID`) is set, the check exits at once with a single note and
  never imports or runs the analyzer. It never blocks or fails a push.
- **Changed prose only**: scans only added or modified prose lines in the
  pushed commits (Markdown and text docs outside fenced code blocks, `#` and
  `//`/`/* ... */` code comments, commit messages, and an optional PR body file
  via `--pr-body-file`, or `PUBLIC_SCAN_PR_BODY_FILE` once during commit scans
  so a push uses one budget). Unchanged lines, code, and data files are not
  scanned.
- **Pinned NLP stack**: uses Microsoft Presidio (`presidio-analyzer`) backed by
  spaCy (`spacy`) and its small English model (`en_core_web_sm`, never
  `en_core_web_lg` by default). All three are pinned with exact versions,
  sources, and SHA-256 checksums in `registry/tools.toml`.
- **Bounded time budget and graceful fallback**: runs in an isolated child
  process bounded by a 2.5-second wall-clock budget (configurable via
  `--person-name-budget` or `PUBLIC_SCAN_PERSON_NAME_BUDGET`). Over budget,
  when the optional packages are not installed, or if the analyzer crashes, it
  prints one concise note naming the reason (never the prose it was reading)
  and the push continues.
- **Redacted output and tracked exemptions**: warnings print only the file,
  line, and `matched rule 'person-name'`, never the matched text. Tracked
  exemptions in `tests/public_scan_exemptions.json` apply to `person-name`
  using the same SHA-256 digest helper
  (`printf '%s\n' '<name>' | python3 tests/check_public_release.py --exemption-digest person-name`).
- **Configuration**: set `"person-name": "off"` in `tests/public_scan_modes.json`,
  export `PUBLIC_SCAN_PERSON_NAME_MODE=off`, or pass `--person-name-mode off`
  to disable locally. Set `PUBLIC_SCAN_PERSON_NAME_PYTHON` (or pass
  `--person-name-python`) when the optional NLP packages live in a dedicated
  virtual environment.

### Contributor identity check (`identity`)

`tests/public_scan_identity.py` (invoked by `tests/check_public_release.py`)
stops a contributor or agent from pushing their own machine's identity without
storing any personal value on disk or printing it to stdout or stderr:

- **Local runs** (`make ci-check`, `make public-check`, and `pre-push`): at
  check time, reads in memory only, with explicit required vs optional source
  classification:
  - **Required sources** (error, timeout, or empty/missing value fails closed):
    - Git `user.name` and `user.email`
    - Account username (`pwd.getpwuid` `pw_name`)
    - OS host name (`socket.gethostname`)
    - On macOS: `scutil --get ComputerName` and `scutil --get LocalHostName`
    - On Linux: `hostnamectl` static hostname (`Static hostname:`)
  - **Optional sources** (unavailable when explicitly absent/unset; never emit
    an empty token; error, timeout, or malformed/incomplete output fails closed):
    - Account full name (`pwd.getpwuid` GECOS first field) and `os.getlogin`
    - On macOS: `scutil --get HostName` (explicit `HostName: not set` or an
      empty zero-exit response is treated as unavailable/unset and emits no
      token; command errors or timeouts fail closed)
    - On Linux: `hostnamectl` `Pretty hostname:` and `Transient hostname:`
    - Tailscale node name, MagicDNS name, and tailnet name (`tailscale status
      --json`, checking both `PATH` and, on macOS,
      `/Applications/Tailscale.app/Contents/MacOS/Tailscale`): when Tailscale is
      not installed, the scan reports it as absent and continues; when installed,
      an error, timeout, malformed JSON, or incomplete JSON missing either a node
      name or a tailnet/DNS name fails closed
- **Fail-closed local rules**: any required source failure or installed Tailscale
  failure exits nonzero with no success report (`PUBLIC_SCAN_VERIFIED=1` and
  `PUBLIC_SCAN_IDENTITY_VERIFIED=1` are not printed).
- **Folding, matching, and exact allow list**: every collected value goes
  through the same decoding and folding as the deterministic detectors
  (NFKD/NFKC, confusable lookalikes, case, combining marks, zero-width marks,
  JSON/URL escapes) plus whitespace, hyphen/separator, line-wrap, zero-padding,
  and camelCase matching in linear time (Aho-Corasick, no regex backtracking).
  Tokens shorter than 3 characters and exact documented placeholders from the
  table above (`alice`, `host-a`, `localhost`, `example.com`, and the other exact
  allow-list entries) are ignored after folding. Matching is bounded on
  alphanumeric edges and masks only the two documented public project addresses
  (`github.com/sathyassn/agent-workstation-kit` and
  `github.com/sathyassn/codeflow`) plus owner handles in `.github/CODEOWNERS`
  and `approved_by` fields in `tests/public_scan_exemptions.json`.
- **Redacted output**: matches block the push and print only the file (or
  commit/tag ref), line, and `matched rule 'identity'` (or `<redacted-ID>` when
  a filename matches, including metadata/path failures and exemption inventory
  entries), never any identity value.
- **CI runs** (`--identity-source ci` in `.github/workflows/public-scan.yml`):
  where the contributor's machine is absent, reads the git author and committer
  names and emails of every commit in `base..head` (exempting exact platform bot
  identities such as `GitHub`, `dependabot[bot]`, `github-actions[bot]`, and
  `renovate[bot]` on both author and committer sides while still requiring
  non-empty fields on every commit). In CI range mode, `identity` matches only
  against content added by each commit in `base..head` (added lines, added or
  renamed file paths, modified binary/UTF-16 files, and commit messages) so a
  contributor whose handle appears in pre-existing files is not blocked on
  untouched history. Fails closed on shallow or incomplete history (missing
  `base`, missing merge-base, or shallow grafts in range), on any missing/empty
  commit author or committer field, or when `identity` is not active in `block`
  mode (`PUBLIC_SCAN_IDENTITY_VERIFIED=1` is omitted).

### Commit hooks and push-time enforcement

The local Git hooks under `.codeflow/git-hooks/` (`pre-commit`, `commit-msg`,
`pre-push`, `pre-merge-commit`, `reference-transaction`, enabled with
`git config core.hooksPath .codeflow/git-hooks` and guarded by
`git.hook_integrity: block` in `.codeflow/policy.json`) are managed by
CodeFlow. Because CodeFlow owns the `pre-commit` hook shim, this repository
does not fork or edit `pre-commit` locally; instead, the contributor identity
check runs at **push time** via `pre-push` (`make ci-check` and
`tests/check_public_release.py --commits` / `--tag-objects`). Commit-time
privacy and identity checks will be added once CodeFlow ships the general
public-safety check in its managed `pre-commit` hook and
`.codeflow/policy.json` schema and this repository adopts it via
`codeflow update`.

### Optional keyed HMAC digest list (`keyed-list`)

`tests/public_scan_keyed.py` preserves an optional keyed HMAC-SHA256 layer for
private repositories (such as a private fleet repository) that need to block
organisation-specific terms no deterministic pattern can infer:

- **Off by default**: `tests/public_scan_modes.json` sets `"keyed-list": "off"`,
  requiring no key and no keyed-list file in this public repository.
- **Digest-only rule file**: `tests/public_scan_keyed_list.json` (or
  `--keyed-list-file`) holds only lowercase 64-hex HMAC-SHA256 digests
  (`schema_version: 1`, `algorithm: "hmac-sha256"`, `digests` array) and is
  covered by `.github/CODEOWNERS`. Whenever the file is present on disk or in a
  scanned commit tree, its digest-only schema is validated even while
  `keyed-list` is `off`, so any plaintext or malformed entry fails closed
  without echoing the entry. When `keyed-list` is `block` or `warn`, the file
  must exist and contain a non-empty `digests` array.
- **Key material**: resolved from `--keyed-list-key-file`,
  `PUBLIC_SCAN_HMAC_KEY_FILE`, `PUBLIC_SCAN_HMAC_KEY` (CI secret), or untracked
  `.secrets/public-scan-hmac` (regular file, no symlinks, `chmod 0600`, not
  tracked by Git). When `keyed-list` is `block` or `warn`, a missing, empty,
  malformed, tracked, or group/world-readable key fails closed.
- **Redacted output and keyed exemptions**: matches print only file, line, and
  `matched rule 'keyed-list'`, never matched text or key material. Tracked
  exemptions for `keyed-list` in `tests/public_scan_exemptions.json` store the
  keyed HMAC digest (generated with
  `printf '%s\n' '<value>' | python3 tests/check_public_release.py --exemption-digest keyed-list`).

### Tracked digest-bound exemptions

Legitimate synthetic fixtures that collide with a detector use tracked records
in `tests/public_scan_exemptions.json` (never plaintext values):

```json
{
  "schema_version": 1,
  "exemptions": [
    {
      "path": "tests/example_fixture.py",
      "rule": "ipv4",
      "digest": "<64-lowercase-hex-sha256-of-folded-value>",
      "reason": "synthetic fixture explanation",
      "approved_by": "@owner",
      "expires": "2027-06-01"
    }
  ]
}
```

Compute a digest from stdin without putting the value on the command line:

```bash
printf '%s\n' '<value>' | python3 tests/check_public_release.py --exemption-digest ipv4
```

Every record requires all six fields (`path`, `rule`, `digest`, `reason`,
`approved_by`, `expires` as `YYYY-MM-DD`). Any expired, undated, malformed, or
incomplete record fails the scan. Every run lists all configured exemptions by
path, rule, and 12-character digest prefix, marked `applied` or `unused`.
Optional keyed-list exemptions (added separately for private repositories) use
their keyed HMAC digest instead.

Hash-bound binary exceptions live in `tests/public_scan_binary_exceptions.json`:

```json
{
  "schema_version": 1,
  "binary": [
    {
      "path": "docs/diagram.png",
      "sha256": "<64-lowercase-hex-sha256-of-file-bytes>",
      "reason": "reviewed documentation diagram"
    }
  ]
}
```

### Trusted base-revision CI and code ownership

- `.github/workflows/public-scan.yml` is the sole authoritative CI privacy
  gate. It runs on `pull_request_target` (targeting any branch) and pushes to
  `main` on `ubuntu-24.04`, every night on `ubuntu-24.04`, and by hand on
  `ubuntu-24.04` and `macos-latest`, with no secret. The night and manual runs
  scan the present tree of `main` with the scanner of that same commit. So only
  the Linux job scans every single commit and its message, on pull requests and
  pushes. No hosted macOS run does that: a fault in the scan of commits that
  shows only on macOS would not be seen in this workflow. On pull
  requests it checks out the pull request's exact target base commit
  (`github.event.pull_request.base.sha`, verified against `refs/heads/<base.ref>`)
  so a PR targeting an older or non-default branch cannot inherit exemptions
  from the default branch. On pushes to `main` it checks out the previous
  trusted commit (`github.event.before`, failing closed if zero on a non-root
  commit) to supply the scanner, detectors, mode configuration, exemptions,
  binary exceptions, and identity helpers, fetches head purely as git objects,
  and scans every commit in `base..head` with `--range`. Head code never runs,
  and head edits to exemptions, modes, binary exceptions, or the scanner do not
  take effect until reviewed and merged.
- **One-time bootstrap and post-merge live verification**: because
  `pull_request_target` executes `.github/workflows/public-scan.yml` from the
  base branch, the pull request that first introduces the identity check
  (`TSK-008`) runs against the pre-TSK-008 base workflow (which checks
  `PUBLIC_SCAN_VERIFIED=1` only). When that PR merges to `main`, the push run
  checks out `github.event.before` (pinned to the final pre-TSK-008 commit
  `85f4b9eccbf5fb4a62599beeb32a4cd4cd6961d4`); the workflow allows the one-time
  bootstrap fallback ONLY on `push` to `refs/heads/main` with that exact
  `before` SHA when a working `--help` probe confirms the trusted base lacks
  `--identity-source`. Every other event (including any pull request into an
  older branch, any different `before` SHA, or any failed probe) fails closed;
  older branches must be rebased onto `main` first. On every subsequent pull
  request and push, the trusted base supports `--identity-source` and every
  platform job that runs and `public-scan / result` strictly require both
  `PUBLIC_SCAN_VERIFIED=1` and `PUBLIC_SCAN_IDENTITY_VERIFIED=1`. Live GitHub test pull requests verifying
  AC-3 (a PR that weakens the identity check and still fails) and AC-4 (a PR
  whose commit author name appears in a changed file and fails with only file,
  line, and rule) remain an open post-merge live-verification acceptance step
  and are not satisfied by local temporary-repository journeys alone.
- Both platform jobs (`scan-linux` and `scan-macos`) run with
  `--identity-source ci` and require exit 0 plus both positive completion
  markers (`PUBLIC_SCAN_VERIFIED=1` and `PUBLIC_SCAN_IDENTITY_VERIFIED=1`)
  before setting `scan_verified=true` and `identity_verified=true`. The
  aggregator job publishes the exact GitHub check context
  `public-scan / result` (via `name: public-scan / result`) and fails closed
  unless both Linux and macOS succeeded and reported both verification outputs.
  On a pull request, on a push and at night the macOS scan does not run by design:
  there the aggregator accepts it only as `skipped`, says "macOS: not run", and
  still needs the Linux scan with both outputs. A Linux scan that failed, was
  cancelled or never started fails.
- For pull requests, `.github/workflows/ci.yml` runs only when the target
  branch is `main`. Its required jobs (`repository-validation`,
  `secret-scan`, `macos-host-lock`) run no head-controlled privacy or
  public-release scan steps (`repository-validation` runs `make repo-ci-check`,
  which runs only non-privacy unit tests via `unit-non-privacy-check` and
  `check_repository.py --skip-privacy-checks`, omitting `public-draft-check` and
  `test_public_*.py`). The separate `linux-public-scan` job in
  `.github/workflows/ci.yml` executes pull-request head code
  (`tests/check_public_release.py --identity-source ci` and `test_public_*.py`).
  `macos-public-scan` runs the same steps only by hand, on the chosen branch,
  not on a pull request and not at night. Both are non-authoritative
  self-tests only: no required privacy or identity verdict comes from
  `.github/workflows/ci.yml`.
- Require `public-scan / result` on `main`, next to the existing required
  checks. Repository protection setup must fail closed if `public-scan / result`
  is absent rather than silently skipping it. Enforcement of code-owner review
  for `.github/CODEOWNERS` (covering the scanner, identity helper
  `tests/public_scan_identity.py`, keyed-list helper
  `tests/public_scan_keyed.py`, optional keyed digest list
  `tests/public_scan_keyed_list.json`, mode config, exemptions, binary
  exceptions, scan workflows, and `.github/CODEOWNERS` itself) depends on the
  repository protection setup in `TSK-040`.
- Locally, the `pre-push` hook runs `make IDENTITY_SOURCE=local ci-check`
  (worktree check with strict local workstation identity; skipped only for a
  fast-forward push of `codeflow/registry` whose commits change nothing but
  `ids/<KIND>/<n>.toml` files) and scans
  every new commit (tree and commit message) and annotated tag message pushed to
  the destination remote across all pushed refs (branches and tags alike,
  excluding commits via `--remotes=<remote>` only when the destination push URL
  matches `remote.<name>.url`) through `tests/check_public_release.py --identity-source local --commits`
  and `--tag-objects`. When `make check`, `make ci-check`, or `make public-check`
  runs on a GitHub Actions runner (`GITHUB_ACTIONS=true`) without an explicit
  `IDENTITY_SOURCE=local` override, `Makefile` passes `--identity-source ci`
  so runner gates read commit author/committer identity instead of unset local
  Git configuration. In CI, `--range` scans both the trees and commit messages
  of every commit in `base..head`.

## Private fleet repositories

- [ ] Create personal and/or organization fleet repositories as private.
- [ ] Pin `kit.lock`; protect the default branch and validate in CI.
- [ ] Confirm profiles contain no secrets and inventory access is least-privilege.
- [ ] Validate unique technical hostnames, case-insensitive assigned display
      names, UUIDs, asset tags, assignments, and retired names across the whole fleet.
- [ ] Record toolkit revision, reviewer, tests, canary, rollback, and rollout cohort.

## 1.0.0 (Go kit)

Complete this section for the exact commit proposed as `1.0.0`. The five
criteria below are the ones in
[Criteria for 1.0.0](maintenance/releasing.md#criteria-for-100) (EPC-030). Each
row names the evidence that closes it, the EPC-030 task that produces it, and
where the evidence is recorded. None of that evidence exists yet, so every box
stays unchecked until the owner checks it against the release commit. Two groups of
rows close later and do not hold back the release:
[After publishing](#after-publishing) and
[Real Macs after the release](#real-macs-after-the-release).

### Criterion 1: roadmap epics merged

- **Closes with:** every epic the [roadmap](plan/roadmap.md) lists for 1.0.0 is
  merged, and each has its per-PR evidence. The fleet commands (EPC-018) and the
  update watch (EPC-027) come after 1.0.0 and do not count here.
- **Produced by:** each epic's own tasks; EPC-030 task 5 gathers the links.
- **Recorded in:** the 1.0.0 evidence index, EPC-030 task 5.
- [ ] Every roadmap epic for 1.0.0 is merged with its evidence.

### Criterion 2: one clean setup on each supported OS

- **Closes with:** a run record for each of L1 and M1 (see the run matrix),
  each scored PASS. Each record shows a setup from the interview to the stable
  point and one deliberate interrupt that the agent diagnoses and resumes. The
  two records together cover both account topologies (L1 separate, M1 single).
  M1 is a `developer` run on a virtual Mac. The release text names what no real
  Mac has shown, and among it the run on a portable Mac. If L1 is a VM, it also
  names what no physical Ubuntu machine has shown.
- **Produced by:** EPC-030 task 1 (record format and scorer), task 3 (the
  Ubuntu run), task 4 (the macOS run) and task 5 (the release text).
- **Recorded in:** the 1.0.0 evidence index, EPC-030 task 5, which links each
  record and its scorer output.
- [ ] The L1 and M1 records both scored PASS.
- [ ] The release text names as not shown: the run on a portable Mac, every other
      point that no real Mac has shown, and every row below that ends as "named as
      not shown".

### Criterion 3: revert to baseline

- **Closes with:** the revert report in each of the L1 and M1 records shows
  `revert --to baseline` passing the match digest, with every left-out
  difference listed with its proved origin.
- **Produced by:** EPC-030 task 3 and task 4.
- **Recorded in:** the 1.0.0 evidence index, EPC-030 task 5.
- [ ] The match digest passes on L1 and on M1.

### Criterion 4: doctor green and a docs-only walkthrough

- **Closes with:** a green doctor report at the stable point of each of L1 and
  M1, and a walkthrough in which an agent conducts the setup from the published docs
  alone.
- **Produced by:** EPC-030 task 1 (the rehearsal), task 3 and task 4.
- **Recorded in:** the 1.0.0 evidence index, EPC-030 task 5.
- [ ] The doctor is green on L1 and on M1, and the docs-only walkthrough
      passes.

### Criterion 5: release checklist complete

- **Closes with:** before the tag, the owner checks every row that must be true
  before the release against the release commit: the rows of criteria 1 to 4 and the
  rows under [Before the release](#before-the-release). A proposed addition counts
  only if the owner has accepted it. The rows under
  [After publishing](#after-publishing) do not count here, because the owner can
  close them only when the release is public.
- **Produced by:** EPC-030 task 2 (this section) and the runs and release
  work in tasks 3 to 5.
- **Recorded in:** this section, on the release commit.
- [ ] Every row that must be true before the release, and every accepted proposed
      addition, is checked.

### Run matrix

Two runs cover the criteria above. A third is optional.

| Run | OS | Hardware | Role and tier | Topology | Form factor |
|---|---|---|---|---|---|
| L1 | Ubuntu | A disposable VM or a spare machine | `agent-host`, full | separate | fixed |
| M1 | macOS | A virtual Mac, set up only for the run | `developer`, standard (the defaults) | single | fixed |
| M2 (optional) | macOS | A disposable VM | `agent-host`, full | separate | fixed |

- **Why two runs:** L1 covers the separate topology and the root-heavy stages.
  M1 covers the single topology and the browser tunnel composed, which is
  supported only in the single topology. Each topology runs end to end once, as
  section 2g of the [setup architecture](design/setup-architecture.md) asks.
- **M1 is a virtual Mac:** the form factor is detected from the model and the
  battery, and a virtual Mac without a battery counts as fixed. M1 therefore does
  not show the portable defaults, such as the disk-encryption hand-over that a
  portable Mac requires. The release text names them as not shown.
- **M1 revert:** `revert --to baseline` runs on the virtual Mac itself. No
  person's own Mac is touched, and no fixture replaces the run.
- **M2 is optional:** if M2 does not run, no criterion above depends
  on it; the 0.2.0-rc items it would cover are listed below as proposed for
  closure. If the owner runs M2, it is also where account create and repeat,
  secure-token consequences and MDM account verification would be shown, since
  they belong to the separate topology; the M2 record then has to show them.
- **Root stages in a macOS VM are unverified:** M1 is the first run that can show
  how they behave there.
- **Open for the owner:** whether M2 runs.

#### Licence for a macOS virtual machine

Read on 24 December 2026 on Apple's public pages. This is a reading of the text,
not legal advice.

- **What the licence allows, and on which condition:** section 2B applies "If you
  obtained a license for the Apple Software from the Mac App Store or through an
  automatic download". On this condition, section 2B(iii) allows "to install, use and
  run up to two (2) additional copies or instances of the Apple Software, or any
  prior macOS or OS X operating system software or subsequent release of the Apple
  Software, within virtual operating system environments on each Apple-branded
  computer you own or control that is already running the Apple Software, for
  purposes of: (a) software development; (b) testing during software development; (c)
  using macOS Server; or (d) personal, non-commercial use".
- **What it excludes:** any computer that is not from Apple (section 2J), and use
  as a "service bureau, time-sharing, terminal sharing, relay service or other
  similar types of services" (section 2B).
- **Where it stands:** [macOS Tahoe 26](https://www.apple.com/legal/sla/docs/macOSTahoe.pdf)
  (EA1955, 07/11/2025) and
  [macOS 27](https://www.apple.com/legal/sla/docs/macOSGoldenGate.pdf) (EA2005,
  07/11/2026). Both texts name the same condition, number and purposes; the text for
  27 adds that Apple can agree otherwise in writing.
- **Our reading, not a sentence of the licence:** the licence of the macOS that runs
  on the real Mac decides. We take this from the words "already running the Apple
  Software".

The licence does not answer:

- what exactly counts as "testing during software development", and whether lasting
  work of agents in a virtual Mac is allowed;
- whether a company's Mac has this right. The text does not exclude it, but does not
  say so for virtual copies;
- whether a Mac with only its preinstalled macOS has this right. Section 2A, for
  preinstalled macOS, names one copy and no virtual ones;
- whether saved images, snapshots or stopped machines count towards the two copies.

Apple's [overview](https://www.apple.com/legal/sla/) listed no files when it was read,
so it did not confirm that these two are the current ones.

### Real Macs after the release

1.0.0 is released after the runs above. The Kit counts as finished only after it has
passed on the first real Mac. The lines here do not hold back the release and do not
count for criterion 5.

- [ ] First real Mac: open. It comes after the release. The steps are in
      [Order of the tests on the first real Mac mini](runbooks/first-real-mac-tests.md).
- [ ] Portable Mac: open, date to be set when a portable Mac is named. A stationary
      Mac does not close this line.

### Release integrity

#### Before the release

These rows count for criterion 5.

- **Checksums for every target.**
  - **Closes with:** the
    [release rehearsal](maintenance/releasing.md#rehearse-a-go-release) on the release
    commit ends with `READY:`, and its checksum file covers every target the release
    build produces.
  - **Produced by:** TSK-004 (the release build); the release PR in
    EPC-030 task 5 attaches the result.
  - **Recorded in:** the 1.0.0 evidence index, EPC-030 task 5.
  - [ ] The checksum file of the rehearsal has an entry for every target.
- **Public-release gates on the final commit.**
  - **Closes with:** `make ci-check`, the strict `make public-check` and the
    secret scan all pass on the exact clean release commit.
  - **Produced by:** EPC-030 task 5 (the release PR).
  - **Recorded in:** the release PR and the 1.0.0 evidence index, EPC-030 task 5.
  - [ ] `make ci-check`, strict `make public-check` and the secret scan pass
        on the release commit.

#### After publishing

Only the owner can close these rows, and only when the release is public. They do not
count for criterion 5.

- **The owner tags, and GitHub builds and publishes.**
  - **Closes with:** the owner creates the tag, and GitHub builds the programs
    from it and publishes the release with their checksums, as in
    [Versions](maintenance/releasing.md#versions). A merged release PR is not publication, and an agent never tags or publishes.
  - **Produced by:** the owner.
  - **Recorded in:** the published release, and wherever the owner tracks
    releases ([After the release](maintenance/releasing.md#after-the-release)).
  - [ ] The owner has tagged, and the release is published.
- **The published files match their checksums.**
  - **Closes with:** the owner downloads the published files, then checks each
    downloaded binary against the published checksum file with system tools, as in
    [Check a Go download](maintenance/releasing.md#check-a-go-download).
  - **Produced by:** the owner.
  - **Recorded in:** wherever the owner tracks releases.
  - [ ] Every published binary matches its entry in the checksum file.

### Proposed additions to the criteria

The EPC-030 draft proposes two criteria beyond the five in
[Criteria for 1.0.0](maintenance/releasing.md#criteria-for-100). They are worded
as rows here for the owner's decision. This section does not change the EPC-030
record or `releasing.md`; they count toward `1.0.0`, and toward criterion 5,
only if the owner accepts them there.

- **The browser tunnel on the client mode of T2, standalone and composed.**
  - **Closes with:** the M1 record shows the tunnel running on the client mode
    of T2, once standalone and once composed, in the single-account run. The L1
    record shows it `skipped` with its section 2g reason, since it is skipped
    under the separate topology in 1.0.
  - **Produced by:** EPC-030 task 4 (M1) and task 3 (L1).
  - **Recorded in:** the 1.0.0 evidence index, EPC-030 task 5.
  - [ ] The tunnel runs standalone and composed on M1, and is `skipped` on L1.
- **The release checklist has a 1.0.0 section and it is complete.**
  - **Closes with:** this section exists, and every row in it that must be true
    before the release, plus any proposed addition the owner has accepted, is
    checked on the release commit (criterion 5 above).
  - **Produced by:** EPC-030 task 2 (this section).
  - **Recorded in:** this section, on the release commit.
  - [ ] This section exists, and every row that must be true before the release and
        every accepted addition is checked.

### Unchecked 0.2.0-rc items

The Python and shell line is frozen at `0.2.0-rc.7`, and its follow-up lists
([rc.6](#release-candidate-020-rc6-follow-up) and
[rc.7](#release-candidate-020-rc7-automation)) still hold unchecked items. The
tables below give each one a disposition for 1.0.0:

- **Carried:** 1.0.0 inherits the item. The run that covers it is named, or the
  release integrity row when no run does. The run's record does not exist yet.
- **Proposed for closure:** the item is not covered by any run in the matrix,
  and a reason is given. These dispositions are proposals for the owner's
  decision. Nothing is closed here, and every item stays unchecked in its own
  list until the owner decides.
- **Named as not shown:** the item needs a physical machine, and no run before 1.0.0
  uses one: a real Mac, or a physical Ubuntu machine when L1 is a VM. The release text names the item as not
  shown. It stays unchecked until such a machine shows it.

A row marked "in part", or marked "part N of M", splits one item into the
pieces that differ. A condition in a disposition ("only if", "when") is decided
by the run record or by the owner's hardware choice.

#### From the rc.6 follow-up

| Item | Disposition | Run or reason |
|---|---|---|
| Private feedback tracker reconciled against the pilot observations | Proposed for closure | It reconciles the Python kit's pilot against a private tracker that this repository does not hold. The Go kit's own findings are recorded by the runs and fixed in the owning epic. |
| Independent review of the readiness, plan and acceptance paths | Proposed for closure | Those are Python-line paths, frozen at `0.2.0-rc.7`. Each Go kit pull request gets its own independent review. |
| `make ci-check`, strict `make public-check` and the secret scan on the final clean commit | Carried | The "Public-release gates on the final commit" row above; no run is involved. Hosted checks still need an explicitly approved push or pull request. |
| Fresh install and interruption or resume, on physical hosts: Ubuntu (part 1 of 2) | Carried when L1 is the spare machine; named as not shown when L1 is a VM | L1 shows the install, the interrupt and the resume. In a VM it does not show them on a physical host. |
| Fresh install and interruption or resume, on physical hosts: macOS (part 2 of 2) | Named as not shown | M1 shows the install, the interrupt and the resume on a virtual Mac, not on a physical one. |
| Repeat-run user-state preservation | Proposed for closure | Convergence on a repeat run belongs to EPC-024. Neither run repeats a completed setup. |
| Encrypted cold-unlock evidence | Proposed for closure | Neither run reboots into an encrypted unlock: M1 is a virtual Mac, and L1 may be a VM. The release text names disk encryption as not shown. |
| Named-user SSH access (part of the connectivity item) | Carried | L1: the agent account cannot SSH and named people can. |
| Viewer TCP and Screen Sharing (part 1 of 2 of the rest of the connectivity item) | Proposed for closure | No run in the matrix connects a remote viewer. The remote desktop unit epic (EPC-017) carries its own criteria. |
| Listener and address, SFTP file transfer, Orca connect and reconnect (part 2 of 2) | Proposed for closure | No run in the matrix connects a file-transfer client or reconnects Orca. Epic to be confirmed by the owner. |
| Provider real runs and container smoke (part 1 of 3 of one item) | Proposed for closure | These exercise the Python workload helper. Neither run covers them, and the workloads and agentctl epic (EPC-019) carries its own criteria. |
| Project browser preview (part 2 of 3) | Proposed for closure | The preview belongs to the Python workload helper. The browser tunnel row under "Proposed additions to the criteria" covers the tunnel only. Epic to be confirmed by the owner. |
| App restart, sleep and wake, independent recovery, host reboot (part 3 of 3) | Proposed for closure | Neither run is defined to restart an app, sleep or wake the host, or test independent recovery. Host reboot is covered only where the rc.7 Ubuntu reboot row carries it. Epic to be confirmed by the owner. |
| Optional package and app sources, and update and rollback ownership | Carried in part | Package selection and rollback ownership: L1 (APT) and M1 (Homebrew), through the revert report. Update ownership is proposed for closure: the update watch epic (EPC-027) carries it. |
| Human approves publication and the private fleet's new pin separately | Carried | The "owner tags, and GitHub builds and publishes" row above. The fleet pin changes afterwards, in a reviewed pull request in the private fleet ([After the release](maintenance/releasing.md#after-the-release)). |

#### From the rc.7 automation

| Item | Disposition | Run or reason |
|---|---|---|
| Independent review of the executor, privileged staging checks, SSH-install guard, account helper and live-verification semantics | Proposed for closure | That executor is the frozen Python line. The Go engine's pull requests get their own independent review. |
| Physical Ubuntu APT, postinst, masking and firewall failure recovery (part 1 of 3 of one rc.7 item) | Carried when L1 is the spare machine; named as not shown when L1 is a VM | L1: the harness-chosen interrupt, diagnosed and resumed. It tests recovery at one fault point, not every failure the item lists. In a VM it is no evidence for a physical machine. |
| Preserving an existing administrator's SSH through that recovery (part 2 of 3) | Named as not shown when L1 is a VM. When L1 is the spare machine: carried only if the L1 record shows it; otherwise proposed for closure | The agent-account SSH check in the rc.6 table is a different check and does not cover this. The EPC-030 task 3 criteria do not list it today, so it counts as carried only once the record of L1 on the spare machine shows an existing administrator's SSH access after the recovery. |
| Reboot qualification of the Ubuntu host (part 3 of 3) | Carried when L1 is the spare machine; proposed for closure when L1 is a VM | A VM reboot does not qualify physical hardware. The owner's choice of L1 hardware decides which. |
| Physical Mac native Homebrew owner (part 1 of 3 of one rc.7 item) | Named as not shown | M1 shows the Homebrew owner on a virtual Mac, not on a physical one. |
| Mac account create and repeat, secure-token consequences, MDM account verification (part 2 of 3) | Carried to M2 only if the owner runs M2; otherwise proposed for closure | These belong to the separate topology, which on macOS only M2 would cover, and the M2 note in the run matrix lists them. M1 is the single topology. |
| Mac container runtime and privacy paths (part 3 of 3) | Proposed for closure | The item tests the Python kit's macOS container and privacy setup. Neither L1 nor M1 is defined to exercise them. The release text names containers on a Mac as not shown. |
| Real project browser and container runs; real SSH or SFTP plus Orca and Screen Sharing reconnect | Carried in part | The browser path: the M1 browser tunnel row. Container runs, file transfer and the reconnects are proposed for closure, for the reasons given in the rc.6 table. |

#### Also unchecked, named by the EPC-030 draft

These sit in the Engineering section above, not in the two lists. The EPC-030
draft names NoMachine identity and four-session load as inherited items, so
they are dispositioned here with the two live-host items next to them.

| Item | Disposition | Run or reason |
|---|---|---|
| Ubuntu pilot hardware record, Secure Boot and MOK, kernel-update test (part 1 of 3 of one item) | Proposed for closure | They describe one pilot of the Python kit on specific hardware and firmware. Epic to be confirmed by the owner. If L1 is the spare machine, the owner can carry them to L1 instead. |
| NoMachine identity behaviour (part 2 of 3) | Proposed for closure | One result from a Python kit pilot. The remote desktop unit epic (EPC-017) carries its own criteria. If L1 is the spare machine, the owner can carry it to L1 instead. |
| Four-session load (part 3 of 3) | Proposed for closure | One result from a Python kit pilot. The resources unit epic (EPC-010) carries its own criteria. If L1 is the spare machine, the owner can carry it to L1 instead. |
| macOS guidance exercised on selected Apple hardware | Named as not shown | M1 follows the guidance on a virtual Mac. The first real Mac comes after the release. |
| Preview and rollback (part 1 of 4 of one item) | Carried | L1 and M1, through the plan and the revert report (criterion 3). |
| Repeat-apply (part 2 of 4) | Proposed for closure | Neither run repeats a completed setup. The convergence epic (EPC-024) carries its own criteria. |
| Backup and restore (part 3 of 4) | Proposed for closure | Neither run takes or restores a snapshot. The snapshots epic (EPC-020) carries its own criteria. |
| Recovery evidence (part 4 of 4) | Proposed for closure | Neither run is defined to test recovery beyond the L1 interrupt. Epic to be confirmed by the owner. |

## Release candidate 0.2.0-rc.6 follow-up

Historical checked items above describe the earlier publication. Re-establish
release-specific evidence on the final follow-up revision before publication:

- [ ] Existing private feedback tracker reconciled against the complete pilot
      observations; the dropped handoff alone is not the tracker.
- [ ] Independent review of the new readiness, plan and acceptance paths.
- [ ] `make ci-check`, strict `make public-check` and secret scan on the final
      clean commit; hosted checks require an explicitly approved push/PR.
- [ ] Separate Ubuntu and Mac physical-host fresh install, interruption/resume,
      repeat-run user-state preservation and encrypted cold-unlock evidence.
- [ ] Actual listener/address, viewer TCP, named-user SSH/SFTP file transfer,
      Orca connect/reconnect, named-user Screen Sharing or selected GUI results.
- [ ] Provider real runs, project browser preview, container smoke, app restart,
      host reboot, sleep/wake and independent recovery outcomes.
- [ ] Optional package/app source and update/rollback ownership reviewed; added
      APT/Homebrew selections are automated, custom sources remain separate.
- [ ] Human approves publication and the private fleet's new pin separately.

The local regression for source-versus-staged readiness covers an ignored archive
inside an unrelated clean parent checkout (OBS-037). Host-context checks cover
unknown and sandbox results (OBS-031). A disposable Git fixture exercises the
shipped hooks through feature worktree creation, linked-worktree commit and ref
packing. Ref packing reproduced a protected-branch/no-upstream failure and now
permits only zero-old-value logical no-op updates before the upstream guard
with `--no-prune`; ref moves and deletions remain guarded. Default pruning still
fails closed because its hook input is ambiguous with deletion. The original OBS-033 reproduction still requires the
private tracker details. The
resumable preview and evidence tests address the handoff's OBS-030/032/035;
transport/workload checks and project transfer documentation address
OBS-038 through OBS-043. These are handoff mappings, not tracker dispositions
or physical-host certification.

## Release candidate 0.2.0-rc.7 automation

The follow-up now includes actual owner-scope execution with preview, explicit
host/scope approval, live postconditions, automatic private receipts and failure
resume. Linux and Mac package sets are declarative; fresh Linux mise bootstrap
compares its download with fixed source hashes. Mac local accounts use hidden
vendor prompts, managed accounts are verified, and the shared workload helper
automates project-locked browser and digest-pinned rootless container probes on
Ubuntu/Podman and Mac/OrbStack. SSH/SFTP
transport checks are executable.

- [ ] Independent review of the new executor, privileged staging checks, fresh
      SSH-install guard, account helper and live-verification semantics.
- [ ] Physical Ubuntu APT/postinst/masking/firewall failure recovery and reboot
      qualification, including preservation of an existing administrator's SSH.
- [ ] Physical Mac `sysadminctl` create/repeat behavior, secure-token consequences,
      MDM account verification, native Homebrew owner and Colima/privacy paths.
- [ ] Real selected project Playwright/browser and digest-pinned container runs;
      real client/host SSH/SFTP plus Orca and Screen Sharing reconnect.

Disposable execution fixtures and mocked package/network tests establish software
control flow; they do not establish these physical-host results.

Local development validation: 212 automated tests, strict `make ci-check` and
`make public-check` pass. Native Apple Bash package/account previews and the
guided terminal were exercised without applying host changes. Signed mise
checksums were verified against the vendor public key. The pending live checks
above remain required before rollout.
