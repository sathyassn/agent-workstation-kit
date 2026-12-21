# Releasing the kit

[Documentation home](../README.md) · [Changelog](../../CHANGELOG.md) · [Contributing](../../CONTRIBUTING.md)

A release turns the pending changelog entries into a tagged version that
private fleets can pin. The repository owner decides when to release; an agent
prepares the release pull request and never tags or publishes on its own.

```text
merged pull requests, each with its own changelog.d/ fragment
        |
        v
release PR: pick version -> assemble the fragments under it -> bump VERSION
        |                                (+ template kit.lock)
        v
owner merges -> owner tags vX.Y.Z[-rc.N] -> owner publishes GitHub release
        |
        v
private fleets set kit.lock to the version (without the v)
```

## Set up a new GitHub repository

The repository owner runs `scripts/maintenance/owner-setup.sh before-merge`
from the reviewed workflow PR checkout, then repeats it with `--apply`.
After merging the workflow PR and seeing checks run on the default branch,
the owner previews `scripts/maintenance/owner-setup.sh after-workflows` and
repeats it with `--apply`. Confirm all required checks are active before the
first release. Follow the [repository owner setup checklist](../13-public-release-checklist.md#repository-owner-setup).

## Every pull request

- Add one file, `changelog.d/TSK-NNN.md`, with one short entry per change. The
  [fragment guide](../../changelog.d/README.md) has the template and the format.
- Do not add entries to `CHANGELOG.md`. Only the release pull request does.
- `make changelog-check` validates the fragments. `make repo-check` runs it too,
  and fails when a branch:
  - changes `scripts/`, `config/` or `templates/` without a new fragment entry;
  - adds an entry to any section of `CHANGELOG.md` other than the one a release
    creates; or
  - is a release that leaves fragments behind.
- A pull request may correct the text of an entry in a past release. Correct an
  entry still under `[Unreleased]` in the release pull request.
- Docs-only changes may add a fragment but do not have to.
- An open branch that already added an entry to `CHANGELOG.md` moves it to its
  own fragment and restores `CHANGELOG.md` from `main`.

## Pick the version

The kit is before 1.0, so:

| Change since the last release | Next version |
|---|---|
| New feature, new or changed command, flag, profile field or output | Minor: `0.2.x` to `0.3.0` |
| Fixes only | Patch: `0.2.0` to `0.2.1` |
| Live-machine evidence still pending (see the [release checklist](../13-public-release-checklist.md)) | Release candidate: `0.3.0-rc.1`, then `-rc.2`, and so on |

A breaking change is called out in the `Changed` or `Removed` group and in the
upgrade notes.

## Release pull request

On a branch such as `chore/release-0.3.0-rc.1`:

1. Preview the release section, then write it:

   ```bash
   make changelog-assemble VERSION=0.3.0-rc.1 DATE=YYYY-MM-DD
   make changelog-assemble VERSION=0.3.0-rc.1 DATE=YYYY-MM-DD APPLY=1
   ```

   The preview prints the section and writes nothing. With `APPLY=1` it:
   - adds `## [0.3.0-rc.1] - YYYY-MM-DD` directly under `## [Unreleased]`;
   - moves every `[Unreleased]` entry there, then the fragment entries in task
     order, and leaves `## [Unreleased]` empty;
   - drops the "Planned as release" line and deletes the fragments.

   Edit the wording of the new section afterwards if it needs it.

   A release section is always assembled from all of its sources, so the script
   refuses a version that `CHANGELOG.md` already has. To assemble it again, for
   example because `main` gained fragments before the release merged or a run
   stopped halfway, restore the sources from `main` first. Then redo any wording
   edits:

   ```bash
   git merge origin/main
   git restore --source=origin/main -- CHANGELOG.md changelog.d
   make changelog-assemble VERSION=0.3.0-rc.1 DATE=YYYY-MM-DD APPLY=1
   ```
2. Write `0.3.0-rc.1` to `VERSION` and to `templates/private-fleet/kit.lock`.
3. Update the version mentioned in `README.md`.
4. Run `make ci-check` and `make public-check`; both must pass.
5. Open the pull request. Its body is the new changelog section.

## Tag and publish (owner)

Run the strict `make public-check` before every release. Before a final (non-rc)
release, also complete the [release checklist](../13-public-release-checklist.md).

Tag the release pull request's own merge commit, not whatever `main` holds
later. Verify everything before anything is pushed:

```bash
git fetch origin
RELEASE_SHA=$(gh pr view RELEASE_PR_NUMBER --json mergeCommit --jq .mergeCommit.oid)
git show "$RELEASE_SHA:VERSION"            # must print 0.3.0-rc.1
git tag -a v0.3.0-rc.1 -m "agent-workstation-kit 0.3.0-rc.1" "$RELEASE_SHA"
test "$(git rev-parse 'v0.3.0-rc.1^{commit}')" = "$RELEASE_SHA"
git push origin v0.3.0-rc.1
gh release create v0.3.0-rc.1 --verify-tag --prerelease \
  --title "0.3.0-rc.1" --notes-file RELEASE_NOTES.md
```

- Stop if `VERSION` at that commit is not the release version, or if the `test`
  line fails; a pushed tag and a published release are hard to withdraw.
- `RELEASE_NOTES.md` is a temporary file holding the new changelog section; do
  not commit it.
- Use `--prerelease` for every `-rc.N` version and omit it for a final version.

## Versions

- **The Python line is frozen.** `0.2.0-rc.7` is the last planned release of
  the Python and shell kit. It gets fixes only (`0.2.0-rc.8` and on) and is
  never released as a final `0.2.0`.
- **The Go `wskit` is 1.0.0**, a new major version (ADR 0005 and the
  [roadmap](../plan/roadmap.md)). Pre-releases:
  - `1.0.0-alpha.N` from P1 through P2, whose waves run in parallel;
  - `1.0.0-beta.N` during P3, composition;
  - `1.0.0-rc.N` during P4, acceptance;
  - then `1.0.0`.
- **From 1.0.0,** releases follow Semantic Versioning. Breaking config or CLI
  changes come only in a major version, after one minor release of
  deprecation warnings, and `wskit migrate` moves configs between schema
  versions.
- Every release is signed: the owner generates `SHA256SUMS` in text-mode
  format with one 64-character lowercase hex SHA-256 entry per bare asset
  filename (no leading `*` or directory prefix) and signs it as
  `SHA256SUMS.sig` with the release key (`ssh-keygen -Y sign`) under the
  `wskit-release-<tag>` signing namespace (for example,
  `wskit-release-v1.0.0-alpha.1`).

## Criteria for 1.0.0

The final `1.0.0` is cut only when all of these hold (EPC-030):

- [ ] The epics for 1.0.0 in the roadmap are merged, each with its evidence.
      Checklist row: [criterion 1](../13-public-release-checklist.md#criterion-1-roadmap-epics-merged).
- [ ] An agent conducts one clean setup on a supported Linux machine and one
      on a supported macOS machine, from the interview to the stable point,
      with one deliberate interrupt it diagnoses and resumes, covering both
      account topologies and a `developer` run on a portable Mac.
      Checklist row: [criterion 2](../13-public-release-checklist.md#criterion-2-one-clean-setup-on-each-supported-os).
- [ ] `revert --to baseline` passes the match digest on each.
      Checklist row: [criterion 3](../13-public-release-checklist.md#criterion-3-revert-to-baseline).
- [ ] The doctor is green, and a docs-only walkthrough passes.
      Checklist row: [criterion 4](../13-public-release-checklist.md#criterion-4-doctor-green-and-a-docs-only-walkthrough).
- [ ] The [release checklist](../13-public-release-checklist.md) is complete.
      Checklist row: [criterion 5](../13-public-release-checklist.md#criterion-5-release-checklist-complete).

## After the release

- Private fleets change `kit.lock` to the new version in a reviewed pull
  request; `validate-fleet.py` checks it matches the kit checkout.
- Record the release wherever the owner tracks releases.
