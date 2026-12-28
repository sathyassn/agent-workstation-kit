# Git identity unit: the name and address in commits

[Documentation home](README.md) · [Workspace unit](workspace.md)

The `git-identity` unit sets the name and the email address that Git writes into
the commits of one account. It works the same on Ubuntu and on a Mac. It is newer
than `1.0.0-alpha.1`: in that version its commands change nothing.

## Set the name and the address

1. Write both into a file, for example `~/wskit.toml`:

   ```toml
   [git]
   name = "Lab Agent"
   email = "agent@example.com"
   ```

2. Look at the preview. It shows the name and the address:

   ```sh
   wskit git-identity apply --config ~/wskit.toml
   ```

3. Apply it:

   ```sh
   wskit git-identity apply --config ~/wskit.toml --apply
   ```

`wskit` never guesses a name. Without `--config`, `apply` keeps the values that it
wrote before. If there are none, it changes nothing and exits with status 2.

## What it writes

| File | Content |
|---|---|
| `~/.gitconfig-wskit` | `user.name` and `user.email`. This file belongs to the kit. |
| `~/.gitconfig` | One block, from `# BEGIN wskit-git-identity` to `# END wskit-git-identity`, that makes Git read the first file. Your own lines stay as they are. |

`wskit` reads and writes these files itself.

## How it knows which name Git uses

A file that another one includes can set another name, and an include can hold only
for some folders. So `plan`, `apply`, `verify` and `status` ask Git which name and
address it uses, and from which file. They ask in the home folder and in each
folder that `wskit workspace` made or uses.

- **If the answer is not the file of the kit,** the output names the folder and the
  file that the value comes from. Then `verify` fails, `status` says `not in
  place`, and `apply` changes nothing. That is so also when the other file sets the
  same name.
- **If an include with a condition follows the block,** such as `includeIf
  "gitdir:~/work/"`, the output names its file and its line. Git can test such a
  condition only in a folder where it holds.
- **Which folders these are** comes from the last apply of `wskit workspace` in the
  journal. `workspace.toml` in the state folder names them only while it is as that
  apply left it. If somebody changed it, took it away or made it unreadable,
  `verify` fails and names the file, `status` says `not in place`, and `apply`
  changes nothing. Git is still asked in the folders that `wskit` made. The same
  happens when a link is in its place, also one to the same contents, and when the
  file is there and the journal knows of no apply. `wskit workspace verify` checks
  that file in the same way.
- **A Git that is older than 2.26** cannot name the file that a value comes from.
  Then `wskit` compares the name and the address themselves in each folder. If one
  is different, `verify` fails and names the folder. Before the block is there,
  such a Git does not show what would override it: the check after the first
  `apply` finds that, and the files go back to what they were.
- **Without Git** `wskit` checks only the two files that Git reads for the account.
  If one of them includes another file after the block, with or without a
  condition, `verify` fails, because nobody can say then which name counts. For a
  condition the output says `not checked`.
- **The output never repeats what stands in your files.** It names the file and the
  line, or only the file when the line is not known. A condition such as
  `hasconfig:remote.*.url:` can hold an address with a password in it. When Git
  reports an error of its own, `wskit` takes only the file and the line from it.
- **On a Mac without the developer tools** `wskit` does not start `/usr/bin/git`,
  because that opens their installer.

## Commands

Run them as the account that you want to change, not as root:

| Command | What it does |
|---|---|
| `wskit git-identity plan` | Shows what would change |
| `wskit git-identity apply` | The same preview; with `--apply` it makes the changes and checks them |
| `wskit git-identity verify` | Checks both files against the last apply in the journal, and which name and address Git uses |
| `wskit git-identity status` | Says whether the part is in place and whether it can be undone |
| `wskit git-identity revert` | Shows what goes back; with `--apply --approve-plan VALUE` it does that |
| `wskit git-identity explain` | Says what the part does and why |

`plan`, `apply` and `verify` take `--config`. The others refuse it.

`verify` says that the name `cannot be confirmed` when the journal of the kit knows
of no apply, for example because somebody moved the journal away. The files alone
do not show who wrote them.

## When it changes nothing

`apply` exits with status 2 and names the file, and the line where there is one,
when:

- **you already set another name or address** in `~/.gitconfig` or in
  `~/.config/git/config`. `XDG_CONFIG_HOME` can name another folder than
  `~/.config`. Take that line out, or give `wskit` the same value.
- **your file makes Git read another file** with `include` or `includeIf`, before
  the block or in `~/.config/git/config`. That file can set another name for some
  folders, and the block would override it. Set the name and the address by hand.
- **something is there that `wskit` did not write:** a `~/.gitconfig-wskit`, or a
  block with the marker lines of the kit in `~/.gitconfig`. What counts is the
  journal of the kit, not what the block holds. Keep what you need from it, and
  take it out.
- **an earlier undo left one of the two files,** because somebody had changed it
  after `wskit` wrote it. That happens when an apply fails and `wskit` puts the
  files back. The message says so, and it names the lines of the block. Move
  `~/.gitconfig-wskit` away, or take the block out, and start again.
- **Git takes the name or the address from another file,** or an `author.name`, an
  `author.email` or one of the two for `committer` is set. Git uses those in place
  of `user.name` and `user.email`.
- **one of the two files is a symbolic link.**
- **Git cannot read the file** because of an error in it.

It exits with status 6 when somebody changed the block or `~/.gitconfig-wskit`
since the last apply. For `~/.gitconfig-wskit` the preview says so already: it
names the file and shows no name and no address, with and without `--config`. Take
the change back first.

It does not look into the repositories in your project folders, or at variables such
as `GIT_AUTHOR_NAME`. Each of these can still give a commit another name.

## How to undo

`wskit git-identity revert` brings back exactly what was there before the first
apply. `VALUE` comes from the preview:

```sh
wskit git-identity revert
wskit git-identity revert --apply --approve-plan VALUE
```

- **If you edited `~/.gitconfig` since,** it takes only the block out. Every other
  line stays as it is now.
- **If you changed the block or `~/.gitconfig-wskit`,** it changes nothing, names
  the file and exits with status 6. Take your change out first.
- **After an interruption,** `wskit resume` names the saved copies and the steps to
  go on by hand. Until then every change exits with status 4.

`wskit revert --to baseline` undoes this part too.
