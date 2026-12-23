# Releasing the kit

[Documentation home](../README.md) · [Changelog](../../CHANGELOG.md) · [Contributing](../../CONTRIBUTING.md)

A release turns the pending changelog entries into a tagged version that
private fleets can pin. The repository owner decides when to release; an agent
prepares the release pull request and never tags or publishes on its own. The
owner does two things: merge that pull request, then push the tag. For a Go
release, GitHub then builds the programs from the tag and publishes them with
their SHA-256 checksums. No personal key is involved.

```text
merged pull requests, each with its own changelog.d/ fragment
        |
        v
release PR: pick version -> assemble the fragments under it -> bump VERSION
        |                                (+ template kit.lock)
        v
owner merges -> owner tags vX.Y.Z[-alpha.N|-beta.N|-rc.N]
        |
        v
GitHub builds the Go programs and SHA256SUMS -> checks them in a draft
        |                                       -> publishes the release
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
- Record every change to the unit catalog, registries, and presets. For an
  interface slated for removal, add a `Deprecated` entry that names the
  replacement or migration path.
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

## Versions

| Release | `VERSION` | Git tag |
|---|---|---|
| Go, P1 through P2 | `1.0.0-alpha.N` | `v1.0.0-alpha.N` |
| Go, P3 composition | `1.0.0-beta.N` | `v1.0.0-beta.N` |
| Go, P4 acceptance | `1.0.0-rc.N` | `v1.0.0-rc.N` |
| Go, final | `1.0.0` | `v1.0.0` |
| Frozen Python and shell, fixes only | `0.2.0-rc.N` | `v0.2.0-rc.N` |

Use a positive integer `N` without leading zeroes.

- **The Python line is frozen.** `0.2.0-rc.7` is the last planned release of
  the Python and shell kit. It gets fixes only (`0.2.0-rc.8` and on) and is
  never released as a final `0.2.0`.
- **The Go `wskit` is 1.0.0**, a new major version (ADR 0005 and the
  [roadmap](../plan/roadmap.md)). The waves of P1 through P2 run in parallel.
  The Go release workflow below covers the `1.0.0` series.
- **From 1.0.0,** releases follow Semantic Versioning. Breaking config or CLI
  changes come only in a major version, after at least one minor release of
  deprecation warnings, and `wskit migrate` moves configs between schema
  versions. Call out the change in `Changed` or `Removed` and in the upgrade
  notes.
- **Every Go release carries checksums.** The tag build generates `SHA256SUMS`
  in text-mode format with one 64-character lowercase hex SHA-256 entry per
  bare asset filename (no leading `*` or directory prefix). It lies beside the
  programs in the same GitHub release.

## Release pull request

For `1.0.0-alpha.1`, use a branch such as `chore/release-alpha-1`; the commit
hook refuses dots in a branch name.

1. Preview the release section, then write it:

   ```bash
   make changelog-assemble VERSION=1.0.0-alpha.1 DATE=YYYY-MM-DD
   make changelog-assemble VERSION=1.0.0-alpha.1 DATE=YYYY-MM-DD APPLY=1
   ```

   The preview prints the section and writes nothing. With `APPLY=1` it:
   - adds `## [1.0.0-alpha.1] - YYYY-MM-DD` directly under `## [Unreleased]`;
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
   make changelog-assemble VERSION=1.0.0-alpha.1 DATE=YYYY-MM-DD APPLY=1
   ```
2. Write `1.0.0-alpha.1` to `VERSION` and to `templates/private-fleet/kit.lock`.
3. Set `tag=` in `scripts/bootstrap.sh` to the new tag, and the same tag in
   [the bootstrap runbook](../runbooks/bootstrap-wskit.md). The installer
   accepts only the release it names. `go test ./tests/workflows` fails when
   they and a `1.0.0` series `VERSION` differ.
4. Update the version mentioned in `README.md`.
5. [Rehearse the release](#rehearse-a-go-release) on the release branch.
6. Run `make ci-check` and `make public-check`; both must pass.
7. Open the pull request. Its body is the new changelog section.

## Rehearse a Go release

The rehearsal needs no GitHub. It clones the current commit into a new folder,
tags the clone with the version `scripts/bootstrap.sh` names, and runs the
commands of both workflow jobs there. A local stand-in for the GitHub CLI takes
the release. Then it installs from the result into a test home folder. It also
lets each step of the publication fail, and breaks the release in several ways:
only a complete, checked release may become public, and the installer must refuse
every broken release. Uncommitted changes are not part of it.

```bash
make release-rehearsal OUT=/absolute/path/to/a/new/folder
```

It ends with `READY:` and exit code 0. On `FAIL` it exits 1 and deletes the
folder. Like the workflow, it downloads the Go modules. Add `OFFLINE=1` to
download nothing and use only the module cache. The same commit gives the same
three checksums each time.

To try the release on another machine, copy the whole folder there and follow
its `README.txt`: `sh install.sh` previews and `sh install.sh --apply` installs.
Never publish a rehearsal. Its `wskit` reports the same version as the real
release, so delete `~/.local/bin/wskit` and `~/.local/bin/.wskit-bootstrap` on
the test machine before you install the real one.

The stand-in cannot show how the real GitHub behaves. Only a pushed tag does.

## Tag the release (owner)

Before the final `1.0.0`, complete the [release checklist](../13-public-release-checklist.md)
and meet the criteria below.

Use a clean checkout of the release pull request's merge commit. Replace
`RELEASE_PR_NUMBER` with the merged pull request number. The commands check
the commit and `VERSION`, then run both gates on that checkout before tagging.

```bash
(
  set -eu
  version=1.0.0-alpha.1
  tag="v$version"
  git fetch origin
  release_sha=$(gh pr view RELEASE_PR_NUMBER --json mergeCommit --jq .mergeCommit.oid)
  test "$(git rev-parse HEAD)" = "$release_sha"
  test -z "$(git status --porcelain)"
  test "$(git show "$release_sha:VERSION")" = "$version"
  make ci-check
  make public-check
  git tag -a "$tag" -m "agent-workstation-kit $version" "$release_sha"
  test "$(git rev-parse "refs/tags/$tag^{commit}")" = "$release_sha"
  git push origin "refs/tags/$tag"
)
```

## What GitHub does with the tag

The tag starts the workflow **Release wskit** (`.github/workflows/release.yml`).
It has two jobs:

| Job | Rights | What it does |
|---|---|---|
| Build | Reads the repository | Stops unless the tag has the right form, fits `VERSION`, and points at a commit on `main`. Verifies the Go modules, runs the fault-injection check, builds the three programs and writes `SHA256SUMS`. |
| Publish | Writes releases; runs no code from the repository | Checks the files, creates a draft, uploads the files, downloads them again and compares them. Only then it publishes the release. |

`-alpha.N`, `-beta.N` and `-rc.N` become GitHub pre-releases. `v1.0.0` becomes a
normal release.

After the run, open the releases page. The release must show
`wskit-linux-amd64`, `wskit-linux-arm64`, `wskit-darwin-arm64` and `SHA256SUMS`.

The workflow looks at the tag for the last time just before it publishes, so it
does not notice a tag that moves after that. Check after the publication that
the tag still names the merged commit.

### If the run fails

A failed run does not tell you whether the release is public. **Look at the
releases page first**, logged in as the owner, because only then drafts are
shown. The workflow never deletes a release or a draft; a person deletes a
leftover draft by hand. Do not start the run again before you know which case it
is:

| What the releases page shows for the tag | What happened | What to do |
|---|---|---|
| Nothing | The run failed before it made the draft | Read the error, then choose **Re-run failed jobs** |
| A draft | The run failed or stopped after it made the draft, or somebody made the draft by hand | Read the error and look at the draft. If the run left it, delete the draft but keep the tag, then choose **Re-run failed jobs** |
| A public release | The run published it but got an error back, or it is older than the run | Do not run it again. Check its date, the commit in its notes, its four files and the tag |

- **Re-run failed jobs** depends on what failed. If only the publish job failed,
  it publishes the build that is already there. If the build job failed, it
  builds again and then publishes.
- **Re-run all jobs** builds again. The new build has the attempt number in its
  name, and the publish job takes exactly the build it is told, so two builds
  are never mixed.
- A run for a tag that already has a release or a draft stops and changes
  nothing.
- If the source is wrong, fix it in a new pull request and release the next
  version. Do not move a pushed tag.

A frozen Python fix has no build workflow and no Go assets. The owner tags its
release pull request's merge commit as `v0.2.0-rc.N` with the tag step above.

## Check a Go download

`scripts/bootstrap.sh` does this for you; see
[Install the Go `wskit`](../runbooks/bootstrap-wskit.md). To check by hand,
download the three programs and `SHA256SUMS` from the same release into a new
folder and run there:

```bash
case "$(uname -s)" in
  Linux) sha256sum -c SHA256SUMS ;;
  Darwin) shasum -a 256 -c SHA256SUMS ;;
esac
```

Expect `OK` for each program. Then make the one for your system executable with
`chmod +x`. Its `version` command must print the tag.

The checksums find a damaged or mixed-up download. They lie in the same GitHub
release as the programs, so they do not protect against somebody who can change
that release.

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
