# Indexing unit: macOS development-volume Spotlight and FSEvents suppression

[Documentation home](../README.md) · [macOS setup](../03-macos-setup.md) · [Primary sources](../11-primary-sources.md)

The `indexing` unit (`EPC-033`, `TSK-033`, root scope, depends on `baseline`)
keeps macOS Spotlight indexing and the FSEvents on-disk log off a dedicated
APFS development volume, where heavy churn in Git repositories, worktrees, and
`node_modules` causes `mds_stores` and `fseventsd` to consume CPU and memory
for days.

## Available in this version

The kit cannot apply `indexing` yet, so `wskit plan` shows it on macOS as
skipped with the reason "Not available in this version". The sections below
describe the unit as built; its plan and apply take effect once the two
commands are wired.

| Command | In this version |
|---|---|
| `wskit indexing explain` | Works |
| `wskit indexing verify` | Works |
| `wskit indexing status` | Works |
| `wskit indexing revert` | Works; it has something to undo only where an earlier apply left a receipt |
| `wskit indexing plan` | Not wired yet: exit 2, "not implemented yet" |
| `wskit indexing apply` | Not wired yet: exit 2, "not implemented yet" |

## Default policy and opt-out

- **Default on, once available:** `registry/presets.toml` enables `indexing`
  for both `developer` and `agent-host` at every tier (`minimal`, `standard`,
  `full`), with `macos_development_volumes = "off"` and
  `keep_spotlight = false`. Until plan and apply are wired, the macOS entry in
  `registry/capabilities.toml` keeps it out of every plan.
- **Opt-out:** Set `indexing.macos_development_volumes = "on"` (or remove
  `indexing` from the plan) to skip future applies. To undo changes already
  applied, preview with `wskit indexing revert` and execute with staged root
  approval (`sudo /opt/agent-workstation-kit/bin/wskit indexing revert --apply --approve-plan SHORT-DIGEST`).
- **Keep Spotlight:** Set `indexing.keep_spotlight = "true"` to disable only
  the FSEvents on-disk log (`.fseventsd/no_log`) while leaving Spotlight and
  Time Machine untouched on both apply and revert.
- **Linux hosts:** Skipped cleanly on Linux; the GNOME localsearch (`tracker3`)
  check is tracked separately under `EPC-033` AC-7.

## Target safety rules

- **System volume never accepted:** `/`, `/System`, `/System/Volumes/*`, any
  volume carrying a macOS system or Data role, any symlink under `/Volumes`,
  and any volume outside the active boot APFS container (resolved via
  `diskutil info -plist /` and cross-checked with `/System/Volumes/Data`) are
  unconditionally refused.
- **Confirmation, adoption evidence, or approved creation:** A detected APFS
  development volume holding `.git`, `.worktrees`, or `node_modules` requires
  explicit confirmation (`indexing.volume_confirmed = "true"`) before apply;
  marker-free personal volumes without an existing kit receipt or creation
  provenance are refused. When none exists, setting
  `indexing.create_volume = "true"` creates a dedicated APFS volume in the
  active boot container and binds its new `APFSVolumeUUID`.
- **File Provider refusal:** Before planning or applying volume-level changes,
  the unit inspects the candidate volume for `.CloudStorage` and
  `Library/CloudStorage` (case-insensitively) and domains reported by
  `fileproviderctl dump`, resolving reported roots by filesystem identity. Any
  volume holding File Provider cloud sync data is refused fail-closed, every
  cloud sync root found is listed in the plan preview (and retained even if a
  scan is incomplete), and the volume is left unchanged. Incomplete scans,
  ambiguous root casing, domain-only entries lacking a path, or unsupported
  `fileproviderctl` commands fail closed.

## What apply changes

On an approved dedicated APFS development volume (and only on that volume):

1. Captures the pre-first-apply state in a durable first-apply receipt under
   `/private/var/db/agent-workstation-kit/indexing/indexing-first-receipt.json`
   (mode `0600`) and tracks managed settings separately in
   `indexing-managed-state.json`. Re-applies verify volume identity
   (`Container` and `APFSVolumeUUID`) and never overwrite the first receipt.
2. Unless `keep_spotlight` is true, turns Spotlight indexing off with
   `mdutil -i off <volume>`, revalidates APFS volume identity, and removes the
   `.Spotlight-V100` index directory with `mdutil -X <volume>`. Removing the
   index directory is listed under `CannotUndo` because macOS rebuilds it when
   Spotlight is re-enabled.
3. Writes `<volume>/.fseventsd/no_log` without following symlinks (using a
   no-replace link on initial creation) and restarts `fseventsd` once
   (`launchctl kickstart -k system/com.apple.fseventsd`). Live file watching
   keeps working.
4. Unless `keep_spotlight` is true, adds a volume-level Time Machine exclusion
   with `tmutil addexclusion -v <volume>` when `tmutil destinationinfo` reports
   a configured backup destination.

## Without a dedicated development volume

When no dedicated APFS development volume is adopted or approved for creation,
the unit makes no volume-level changes:

- It emits a `System Settings -> Siri & Spotlight -> Spotlight Privacy`
  hand-over listing the configured development folders and noting that FSEvents
  history cannot be disabled per folder on macOS.
- It places `.noindex` marker files only inside trusted, root-owned kit cache
  or build-output roots (`indexing.kit_cache_dirs`, refusing user-writable
  `/Users` paths and group/world-writable directories), using a no-replace link
  so concurrent or pre-existing files are never overwritten, claimed, or deleted
  on rollback, recording parent and file identities for verified
  descriptor-relative deletion on revert (keeping the current proven generation
  in managed state while keeping the first-apply receipt immutable), and
  refusing any overlap (including case-aliased and symlinked paths) with user
  development folders in either direction.
- Verification (`wskit indexing verify --workspace <dir>`) creates a temporary
  non-hidden probe file in the code workspace alongside a control probe in an
  indexed directory, confirming Spotlight is live and does not return the
  workspace probe via `mdfind` or `mdls`. Passing `--workspace` allows the
  hand-over account to verify exclusion without reading root-only state.

## Revert, status, and qualification gap

- **Revert (`sudo /opt/agent-workstation-kit/bin/wskit indexing revert` / `sudo /opt/agent-workstation-kit/bin/wskit indexing revert --apply --approve-plan SHORT-DIGEST`):**
  Previews by default (and stages the revert bundle displaying `SHORT-DIGEST`
  when run as root); mutating undo requires staged root approval binding the
  verified journal receipt, operation, and trusted state files, and runs in a
  supervised, resumable root journal transaction (`OpRevert` /
  `StatusReverting`) with durable step completion that never reapplies on
  resume. Restores only the settings this unit managed
  (Spotlight, `.fseventsd/no_log` removed if absent before first apply or
  restored to its original bytes and exact mode including `0000`, and Time
  Machine volume exclusion via `tmutil removeexclusion -v <volume>`) back to
  each key's immutable first-touch baseline. Pending `fseventsd` restarts are
  persisted durably across crashes during both explicit revert and engine
  rollback, marker deletions validate trusted state and parent/file identities
  descriptor-relative without following symlinks before removing any file, and
  receipts are removed only after restored state is verified. If a previously
  configured Time Machine destination disappears before revert, revert refuses
  incomplete undo and keeps the receipt.
- **Status (`wskit indexing status`) and Explain (`wskit indexing explain`):**
  Status checks APFS volume identity and drift across all managed settings
  (FSEvents, Spotlight, `.Spotlight-V100`, and Time Machine, or kit-created
  `.noindex` markers).
- **Physical qualification:** Automated tests verify all behaviours with fake
  macOS tools (`diskutil`, `fileproviderctl`, `mdutil`, `mdfind`, `mdls`,
  `tmutil`, `launchctl`). Physical Apple Silicon macOS host qualification is
  still required before a final release.
