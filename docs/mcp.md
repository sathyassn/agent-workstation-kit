# The part `mcp`: extra services for agents

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

An MCP server gives an agent program one more ability, for example a browser or the
documentation of a library. With `wskit mcp` you choose a server once, and Claude Code,
Codex, Grok and `agy` of this account all have it. A server that you added yourself
stays as it is.

The part (`EPC-012`) works for one account, on Ubuntu and on a Mac. It is newer than
`1.0.0-alpha.1`: in that version every `wskit mcp` command changes nothing and exits
with status 2.

## The servers

| Name | What it gives | Where it runs | Sign-in |
|---|---|---|---|
| `context7` | Up-to-date documentation of libraries | On this machine, through `npx` | None |
| `playwright` | A browser that the agent controls | On this machine, through `npx` | None |
| `github` | Repositories, issues and pull requests on GitHub | At GitHub | A person, in each program |

The list is `registry/mcp.toml`, and it is a part of `wskit`. A server that runs on this
machine has an exact version there. `wskit` installs no server: the agent program starts
`npx`, and that loads the server the first time. So these servers need Node.js, for
example from the part `runtimes`.

## Commands

Run them as the account that uses the agent programs, not as root:

| Command | What it does |
|---|---|
| `wskit mcp add context7` | Shows what one more server changes; with `--apply` it makes the changes |
| `wskit mcp remove context7` | The same for taking a server out |
| `wskit mcp plan` | Shows what is missing for the servers that you chose |
| `wskit mcp apply` | The same preview; with `--apply` it makes the changes and checks the result |
| `wskit mcp verify` | Checks that every program has the servers of the last apply |
| `wskit mcp status` | Says whether everything is in place and whether it can be undone |
| `wskit mcp revert` | Shows what goes back; with `--apply --approve-plan VALUE` it does that |
| `wskit mcp explain` | Says what the part does and why |

You can also name the servers in a file, and give it to `plan`, `apply` or `verify` with
`--config`:

```toml
[mcp]
servers = ["context7", "github"]
```

The file names all servers: one that is not in it goes out. Later commands need no
`--config`, because `apply` keeps your choice in
`~/.local/state/agent-workstation-kit/mcp.toml`, or below `XDG_STATE_HOME`.

## What it changes

| Program | The servers | It counts as set up when this folder is there |
|---|---|---|
| Claude Code | `~/.claude.json` | `~/.claude` |
| Codex | `~/.codex/config.toml` | `~/.codex` |
| Grok | `~/.grok/config.toml` | `~/.grok` |
| `agy` | `~/.gemini/config/mcp_config.json` | `~/.gemini/antigravity-cli` |

- **Only its own entries.** `wskit` changes the entry of a server and nothing else in
  the file. Your settings, comments and other servers stay.
- **A program that is not set up** is left out, and the preview names it. Start it once
  and run `wskit mcp apply` again.
- **A server of yours with the same name** and other settings stops the change with exit
  status 2, before anything is written. If it is the same as that of the kit, it stays
  yours, also after an undo. The same means the names of that program too: the address is
  `serverUrl` for `agy` and `url` for the others, and Claude Code needs `type` with it.
- **A server that you turned off** in Codex or `agy` stays off. `verify` and `status` name
  it, because the program does not load it.
- **A file that `wskit` cannot read as a whole** stops the change too. The message names
  the file and the line, and does not show what is in it.
- **No token.** `wskit` writes no token and shows none. Its journal keeps only a
  checksum of an entry that it does not know.
- **A program that runs** gets a new server at its next start. Claude Code writes
  `~/.claude.json` while it runs. Close it before an apply or an undo, so that the two
  do not write at the same moment.

A session that an agent manager such as Orca starts can have settings folders of its own,
through `CLAUDE_CONFIG_DIR`, `CODEX_HOME` or `GROK_HOME`. `wskit` does not change those
folders. Grok also reads the servers in `~/.claude.json`; its own file goes first.

## Connectors of the claude.ai account

Claude Code can load the connectors that a person added to their claude.ai account, for
example a mailbox. An agent then has them too.

| Login | What `apply` does |
|---|---|
| Only agents use it | It turns the connectors off in `~/.claude/settings.json` |
| A person uses it, or nobody answered the question | It leaves them as they are. If `wskit` had turned them off, it turns them on again |

The second case happens when agents alone used the login before and a person uses it now.
The preview then says that the connectors come back, and how to keep them off.

The answer is the one of [`wskit agent-settings`](agent-settings.md). To decide it
yourself, use the file for `--config`: `allow_chat_connectors = false` under `[mcp]`
turns the connectors off in every login, and `true` leaves them alone. Name the servers
in the same file, because it holds the whole choice. When `disableClaudeAiConnectors` is
in the settings of Claude Code already, your value stays, and the preview says so.

## Sign in

`wskit` cannot sign in and cannot see whether somebody did. After an `apply`, it prints
the step for each program:

| Program | A person does this once for each server |
|---|---|
| Claude Code | `claude mcp login github` |
| Codex | `codex mcp login github` |
| Grok | Start `grok`, open `/mcps`, select the server and press `i` |
| `agy` | Start `agy`, open `/mcp`, select the server and choose Authenticate |

Over SSH, add `--no-browser` for Claude Code and Codex.

**Nobody has tested the sign-in to GitHub yet.** If a program asks for a token instead,
leave `github` out. A token must not stand in a settings file.

At its monthly limit, `context7` can offer a sign-in in the browser. It then keeps a key
in `~/.config/context7/mcp-key`. `wskit` does not touch that file.

## Undo

`wskit mcp revert` takes out what `wskit` wrote, and leaves what the programs and you
wrote in the meantime. The preview names what stays:

- an entry that somebody changed since;
- a file, or the folder of `agy`, that holds something else by now;
- a sign-in. Sign out in the program itself.

Undo `mcp` before `agent-settings`. Both write into some of the same files, and
`agent-settings` puts a file back only when it is as it left it.

After an interrupted run, every command that changes something exits with status 4.
`wskit resume --restore-only` then names the steps that lead back:

- For Codex and Grok you make the change yourself, in an editor. The step names the file
  and the table, such as `[mcp_servers.context7]`. None of these steps has a command that
  writes to a TOML file of a program.
  - To put a server back, write the lines that the step shows into that table, and take out
    the settings that it names. Everything else stays: the other settings of that table,
    such as `enabled` or a time limit, its tool tables, and every other table, such as that
    of the next server.
  - To take a server out, take out its table and each table below it. Every other table
    stays.
- For Claude Code and `agy` the step is a command with `jq`. It can write the file with
  other spaces. A step that puts a server back sets only its command or its address, and
  what you added to the server stays.
- A step that takes a server out takes the whole server, with what you added to it. The
  undo does the same, because a server without a command and an address is not valid.
- A file that was new goes only when nothing else is in it.
- After the steps, run `wskit resume --restore-only` again. It names what is still not as
  before, also a file that it cannot read after a slip. When the run is closed, check a
  server that you put back with `wskit mcp verify`.

## Exit status

| Status | Meaning |
|---|---|
| 1 | `verify` found something that is not in place, or a write failed and everything went back |
| 2 | Nothing was changed: a wrong option, an unknown server, a server of yours with the same name, or a file that cannot be read |
| 4 | An earlier run was interrupted |
| 6 | Nothing was changed: somebody edited an entry or `mcp.toml` since the last apply |

## What is not proven

- No agent program has read the entries yet. The tests check the files, and the form of
  the entries comes from the documentation of each program.
- No sign-in was made.
- Nobody has tested what happens when a running Claude Code writes `~/.claude.json` at
  the same moment as `wskit`.
