# Tools: the exact versions of the kit's tools

[Documentation home](README.md) · [Development tooling](05-tooling.md) · [All parts](parts.md)

The part `tools` lets mise install the tools that coding agents work with: `gh`,
`glab`, Herdr, Python, Bun, pnpm, Codex, Claude Code and two versions of Node.js. Every
version is exact and stands in [`config/mise.toml`](../config/mise.toml), and nowhere
else. The part runs in the account that gets the tools, on Ubuntu and on a Mac.

## Before the first apply

- **mise 2026.10.17 or later.** An earlier one lets more packages run their install
  step. The preview says if mise is missing or too old, and what to do.
- **The part [`runtimes`](runtimes.md) first.** It sets the default Node.js.
- **The account must be signed in** while something is installed, as for
  [`runtimes`](runtimes.md): on Ubuntu with ssh or at the machine, on a Mac at the screen
  or through Screen Sharing. Otherwise the preview says that the apply is blocked, and
  `apply` changes nothing and exits with status 2.

## Commands

| Command | What it does |
|---|---|
| `wskit tools plan` | Shows what is missing. It changes nothing. |
| `wskit tools apply` | Shows the same. With `--apply` it writes the file and installs. |
| `wskit tools verify` | Compares the installed versions with the list and starts Claude Code once. |
| `wskit tools status` | Says whether everything is in place and whether an undo is possible. |
| `wskit tools revert` | Shows the undo. With `--apply` and `--approve-plan` it does it. |
| `wskit tools explain` | Says what the part is for. |

The part has no options. To change a version, change `config/mise.toml` in the kit.

Only `apply --apply` lets mise install something. For every other command mise gets
`MISE_AUTO_INSTALL=false`, works offline, and writes into a private folder that `wskit`
deletes afterwards.

If Claude Code does not answer within a minute, the preview says that it did not answer in
time, and `apply` changes nothing. That can be a busy computer: run the command again later.

## What it changes

- **It writes `~/.config/mise/conf.d/wskit-tools.toml`** with the content of the list,
  and makes the folder if it is missing. If the file exists with other content and
  `wskit` did not write it, nothing changes, in the first run and in every later one.
  `apply` exits with status 2 and names the file. Move it away first. The same is true
  for a block in `~/.gitconfig` that has the marks of `wskit` and other lines.
- **mise installs what is missing** into its own folder, `~/.local/share/mise`. A tool
  that is there in the right version stays as it is.
- **During the install mise sees only the list.** A project file, a variable or another
  file in the home folder cannot choose a version. Access tokens and `~/.npmrc` are not
  passed on. The proxy variables are.
- **Only Claude Code may run its install step,** because that step puts its program in
  place. Afterwards `claude --version` must print the version of the list. Otherwise the
  apply fails.
- **Git LFS: it adds one block to `~/.gitconfig`,** from `# BEGIN wskit-git-lfs` to
  `# END wskit-git-lfs`, with the lines that `git lfs install --skip-repo` writes. It
  does so only when Git LFS is installed and Git does not know these lines yet, and only
  for this account. If Git LFS is not installed, if some of the lines are there
  already, or if the file is a link, it leaves the file alone. `wskit tools verify` says
  which of these it is. No repository is touched.
- **`~/.config/mise/config.toml` wins.** What you or the part `runtimes` name there
  counts in your shell, also when the list has another version.

If the install fails, the file goes and what mise installed until then stays. Run the
same command again: it goes on with the rest. The same happens when you stop it: Ctrl-C, a
closed terminal and a shutdown of the machine all end mise, and `wskit` exits with status
130.

A shell finds the tools only if it activates mise. The [shell part](shell.md) does that
for zsh.

## Undo

The undo removes `wskit-tools.toml`. **The tools stay in the folder of mise,** and a
shell no longer finds them. The preview of the undo says so and names the tools of the
list. `mise prune` removes the versions that no file names any more. The folder
`~/.config/mise/conf.d` stays too.

From `~/.gitconfig` it takes out only the block of the kit. If you edited the rest of the
file since, your lines stay. If you changed the block itself, the undo changes nothing
and names the file.

## Tools without a fixed version

Homebrew and Ubuntu offer one version of each program, the one of that day. Their
programs come with [`packages-user`](packages-user.md) and [`packages`](packages.md).
