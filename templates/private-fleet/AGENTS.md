# Agent instructions for this fleet

This private repository holds the fleet's approved machine profiles and
policy. Agents read this file before acting here. The kit's own `AGENTS.md`,
in the kit checkout pinned by `kit.lock`, is the operating manual; this file
adds only what is specific to a fleet.

## Set up a fleet machine

Work from a reviewed kit checkout whose `VERSION` matches `kit.lock`, and
follow section 4 of the kit's `AGENTS.md`.

The Go `wskit` cannot plan from a fleet profile yet.
`wskit plan --config FILE` takes only a small planning file (keys
`purpose`, `tier`, `topology`, `add` and `remove`) and refuses a
`machines/HOST.toml` profile with exit 2. Epic EPC-025 in the kit's
roadmap adds profile support. Until a kit version with it is pinned in
`kit.lock`:

1. Set up the machine from its committed profile with the kit's recipe
   "Set up a new Ubuntu machine" or "Set up a new Mac". Those recipes read
   `machines/HOST.toml` through `fleetctl.py` and `setup-workstation.sh`.
2. Never write a planning file by hand to stand in for the profile. If the
   work needs the `wskit` loop for this machine, stop and report that it
   waits for EPC-025.

Once the pinned kit's changelog lists EPC-025, follow its recipe "Conduct
setup with wskit next" as that version states it.

## Rules for this fleet

- Plan only from a profile committed on the protected default branch. A
  profile change goes through a reviewed pull request first.
- Never commit secrets, recovery material, serial numbers or private
  evidence; see `README.md` for what this repository may hold.
- Never run a root step, type a secret, pass `--approve-plan` or approve a
  pull request yourself. Hand those steps to a person.
- Keep plans and journals out of this checkout and out of the kit checkout.
- Report what you learn that would help every fleet through the kit's
  feedback process, without organisation details.
