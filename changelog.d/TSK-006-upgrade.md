### Changed

- `scripts/bootstrap.sh` replaces an older `wskit` that it installed itself. It keeps a file that somebody else put there or changed, never goes back to an older version, and keeps the old program when the new one does not match its checksum, does not run or reports another version. A second run at the same time stops and changes nothing (TSK-006).

### Fixed

- A refused or stopped `scripts/bootstrap.sh` no longer leaves new empty folders in the home folder (TSK-006).
