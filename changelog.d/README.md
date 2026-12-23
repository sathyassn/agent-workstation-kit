# Changelog fragments

Each pull request that changes behaviour adds one file here and leaves
`CHANGELOG.md` alone. Two pull requests then never edit the same lines. The
release pull request moves every fragment into `CHANGELOG.md` and deletes the
files; the steps are in [releasing](../docs/maintenance/releasing.md).

## Add a fragment

1. Create `changelog.d/TSK-NNN.md`, named after your task.
   - A second pull request for the same task adds a suffix:
     `TSK-NNN-short-name.md`.
   - A change without a task uses lowercase words: `bump-checkout-action.md`.
2. Copy this template and keep only the groups you need:

   ```markdown
   ### Added

   - What a user of the kit can do now, in one entry per change (TSK-NNN).

   ### Fixed

   - What went wrong before and what happens now (TSK-NNN).
   ```

3. Check it:

   ```bash
   make changelog-check
   ```

## Format

| Part | Rule |
|---|---|
| Group | `### Added`, `### Changed`, `### Deprecated`, `### Removed`, `### Fixed`, `### Security` or `### Upgrade notes`; each at most once |
| Entry | One line that starts with `- `; it may wrap onto lines indented by two spaces directly below it |
| Reference | End each entry with the task ID, or with a full `https://` link to the pull request, such as `([#12](https://github.com/OWNER/REPO/pull/12))` |
| Links | Full `https://` addresses only, and no email addresses; name a file in this repository in backticks, because a relative link breaks when the entry moves |
| Square brackets | Only for a link with its address, because a label such as `[#12]` has no definition here; put literal brackets in backticks |

`make repo-check` runs the same check. It also fails when `scripts/`, `config/`
or `templates/` change without a new entry here, and when a pull request that is
not a release adds an entry to `CHANGELOG.md` itself.
