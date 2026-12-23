### Changed

- `scripts/bootstrap.sh` replaces an older `wskit` that it installed itself. It keeps a file that somebody else put there or changed, never goes back to an older version, and keeps the old program when the new one does not match its checksum or does not run (TSK-006).

### Fixed

- A refused or stopped `scripts/bootstrap.sh` no longer leaves new empty folders in the home folder (TSK-006).
