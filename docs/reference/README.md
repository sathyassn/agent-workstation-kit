# wskit manual

[Documentation home](../README.md)

The [section 1 manual](man/wskit.1) lists the public command paths, shared
and command-specific flags, and exit statuses for this source revision. Its
header uses `dev` so regeneration is independent of local Git metadata.
Run `wskit COMMAND --help` for help on a single command.

## Regenerate the manual

After changing the command tree or its help, run `go generate ./internal/cli`
from the checkout. `go test ./...` compares the checked-in page with a fresh
generation.

## Read the staged manual

Build the binary and generate its manual in a temporary release directory on
Linux or macOS. The manual shows the version printed by `wskit version`.

```sh
stage="$(mktemp -d)"
make stage-wskit-release WSKIT_STAGE_DIR="$stage"
PATH="$stage/bin:$PATH" man wskit
```

The binary is at `bin/wskit` and the manual is at `share/man/man1/wskit.1`
under the staging directory. If your environment overrides the manual search
path, use `man -M "$stage/share/man" wskit`.
