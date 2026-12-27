# Workspace unit: agent workspace layout and repositories

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `workspace` unit (`EPC-021`, user/agent scope, depends on `tools` and
`git-identity`) sets up the agent workspace directory layout and configured Git
repositories from profile inputs on Linux and macOS.

What the commands do so far: they make the project folders of one account, and
take them back. They clone no repository. This is newer than `1.0.0-alpha.1`: in
that version every `wskit workspace` command changes nothing and exits with
status 2.

## Make the project folders

Run the commands as the account that gets the folders, not as root:

| Command | What it does |
|---|---|
| `wskit workspace plan` | Shows which folders are missing |
| `wskit workspace apply` | The same preview; with `--apply` it makes them and checks the result |
| `wskit workspace verify` | Checks that every folder of the last apply is there and that the account can use it |
| `wskit workspace status` | Says whether the folders are there and whether they can be undone |
| `wskit workspace revert` | Shows what goes back; with `--apply --approve-plan VALUE` it does that |
| `wskit workspace explain` | Says what the part does and why |

Without options it makes `~/workspace` with `projects` and `scratch` in it. For
other folders, name them in a file and give it to `plan`, `apply` or `verify`
with `--config`:

```toml
[workspace]
root = "~/work"
subdirs = ["projects", "clients/lab"]
```

- **What the file does not name** has its default. `subdirs = []` means no folders
  in the root.
- **Later commands** need no `--config`. `apply` writes the root and the folders
  into `~/.local/state/agent-workstation-kit/workspace.toml`, or below
  `XDG_STATE_HOME`, and the other commands read them there.
- **New folders** are private (mode `0700`). A folder that is there already stays
  as it is, with its permissions.
- **Other folders in a second apply** are added. The ones from before stay until an
  undo.
- **A folder that you removed** is made again by the next `apply`.

`apply` changes nothing and exits with status 2 when:

- a file or a link is in the way, or the root is behind a link;
- the account cannot use a folder that is there already: it has to be able to list
  it, to enter it and to write into it;
- there is a `workspace.toml` that `wskit` did not write, also with `--config`.
  What counts is the journal of the kit, not what the file holds;
- an earlier undo left `workspace.toml`, because somebody had changed it after
  `wskit` wrote it. That happens when an apply fails and `wskit` puts the file
  back. The message says so. Move the file away and start again;
- a name is not allowed.

It exits with status 6 when somebody edited `workspace.toml` since the last apply.

`verify` compares `workspace.toml` with the last apply in the journal of the kit.
When the journal knows of no apply, for example because somebody moved it away,
`verify` says that the folders `cannot be confirmed` and fails.
`wskit git-identity verify` then fails too, because it asks Git in these folders. A
message about an error in `workspace.toml` names the line and not what stands there.

### How to undo the folders

```sh
wskit workspace revert
wskit workspace revert --apply --approve-plan VALUE
```

- It removes only folders that `wskit` made and that are empty. The preview names
  each folder that stays, and why.
- A folder that you replaced with a link or a file stays as it is.
- Only the undo that belongs to an apply removes its folders. What that undo left,
  and what you make at the same place later, no other undo touches, also when it is
  empty.
- **Known limit:** `wskit` knows a folder by its place, not by its identity. If you
  remove an empty folder of the kit before the undo and make an empty one of your
  own at the same place, the undo removes yours. A folder with something in it always
  stays.
- After an interruption, `wskit resume` names the folders that the run made and the
  steps to go on by hand. Until then every change exits with status 4.

`wskit revert --to baseline` undoes this part too.

## What the code behind it can do

The rest of this page describes code that no command uses yet, because its undo
works only in the command that applied it.

- **Workspace root and subdirectories:** Creates `workspace.root` (default
  `~/workspace`) and `workspace.subdirs` (default `projects,scratch`) with mode
  `0700`. Every existing ancestor is checked without following symlinks;
  symlinks along managed paths are refused.
- **Configured Git repositories (`workspace.repos`):** Clones missing
  repositories using a trusted absolute `git` binary with isolated environment
  (`GIT_TERMINAL_PROMPT=0`, `GIT_CONFIG_NOSYSTEM=1`,
  `GIT_SSH_COMMAND="ssh -o BatchMode=yes"`, forwarding `HOME` and
  `SSH_AUTH_SOCK` when set for non-interactive SSH agent or user credential
  helper auth) and `--` argument separation. Disallowed protocols (`ext::`,
  plain `http://`), embedded credentials/passwords (plain `ssh://user@host/...`
  usernames are permitted), flag-injection prefixes, and overlapping repository
  paths are refused. Existing repositories are verified for matching `origin`
  URL and branch without clobbering user data.
- **Ownership manifest (`~/.config/wskit/workspace.toml`):** Records which
  directories and repositories were created by `wskit` so pre-existing user
  directories and repositories are never deleted on revert.

How that code verifies and undoes:

- **Verify:** It confirms that the manifest, workspace directories, and
  configured repositories match the plan.
- **Undo:** Before mutating anything, revert checks symlink
  ancestors, computes the receipt delta (removing only repos and directories
  created by that apply when reverting a replacement receipt), and verifies
  every target repository is provably clean (`git status --porcelain --ignored`,
  `git stash list`, and `git rev-list --branches --not --remotes` must all exit
  0 with empty output; any dirty state or git error fails closed with
  `ErrRepoDirty`). Clean repositories are renamed to a sibling tombstone before
  deletion (swept cleanly on interrupted-revert resume), non-empty directories
  are preserved with a warning, and the manifest is restored or removed last.
