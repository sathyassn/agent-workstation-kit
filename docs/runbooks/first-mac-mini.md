# Set up your first Mac mini with the Kit

[Documentation home](../README.md) · [What is different on Ubuntu](first-ubuntu-machine.md) · [After a power cut](after-power-cut.md)

This page takes a new Mac mini from the box to a machine on which AI agent
programs can work. You need no knowledge of the Kit. The Kit is this repository;
its program is called `wskit`. Do the 15 steps in order.

> **Nobody has followed this page on a real Mac yet.** You may be the first. The
> commands come from the Kit's guides, its code and the makers' pages, read on
> 23 December 2026. **Not tried yet** marks a command without a recorded run on
> a real Mac. Write down where this page is wrong.

This page needs a version of the Kit that is newer than `1.0.0-alpha.1`. That version
does not have all parts of step 10.

## Before you start

**No important work may be on this Mac,** and none may come onto it until step 15
has been read and the first run is over. In the worst case you erase the Mac and
start again.

You need:

| What | Why |
|---|---|
| A Mac mini with Apple silicon | The Kit's installer has no program for Intel Macs |
| A screen, a keyboard and a mouse at the Mac | You turn remote access off. Do not do this page over a remote connection |
| Internet, by cable if you can | All programs are downloaded |
| A place for secrets outside this Mac, such as a password manager on another device | For the recovery key and passwords |
| An empty external disk, at least twice as large as the Mac's disk | For the backup. The Mac may erase it |
| An account at your code host, such as GitHub or GitLab | Step 11 |
| An account for each agent program that you want to use | Step 11 |
| The version of the Kit, called `TAG` below | The person who gave you this page tells you. It starts with `v1.0.0-` |
| The account that publishes the Kit on GitHub, called `OWNER` below | It stands in the address of the Kit's page, after `github.com/` |

**Time:** keep one day free. My estimate is 4 to 6 hours, and part of that is
waiting for downloads. Nobody has measured it. The first backup can run longer.

**If the Mac belongs to an organisation,** ask who manages it before step 1. A
management program can lock some of the settings below. Do not work around it.

### How to read the commands

- Type commands into the program **Terminal**. Press Command and Space, type
  `Terminal` and press Return.
- Run one line at a time. A line that ends with `\` goes on in the next one; copy
  both together.
- Words in capitals, such as `TAG` or `VALUE`, are placeholders. Replace them.
- `~` is your home folder.
- `sudo` runs a command as administrator and asks for your Mac password. You see
  nothing while you type it. Use `sudo` only where this page has it. **Never type
  your password into an agent program.**
- "No such file or directory" is the expected answer where this page says so.

**Stop and ask** when a command shows something that this page does not explain.
Do not repeat it with `sudo`, and do not delete files to get past a message.

## 1. First start and owner of the Mac

**Do:**

1. Connect the screen, the keyboard, the mouse and the network cable. Turn the
   Mac on and follow the questions on the screen.
2. If the Mac names an owner or an organisation that you do not expect, stop.
3. When it asks for an Apple Account, choose **Set Up Later**, unless your
   organisation wants something else.
4. Create the first account of the Mac. It is an administrator. Use a long
   password and store it outside this Mac.

**You see:** the desktop. In Terminal, `uname -m` prints `arm64`.

**If not:**

- The Mac asks for the account of an earlier owner: it is still locked to that
  person. Only the earlier owner or the seller can release it.
- `uname -m` prints `x86_64`: this is an Intel Mac, or Terminal runs in a mode
  for Intel programs. Stop; the Kit's installer refuses.

## 2. Updates, disk encryption and recovery key

**Do:**

1. Open the Apple menu, **System Settings**, **General**, **Software Update**.
   Install everything and restart. Repeat until nothing is left.
2. Open **System Settings**, **Privacy & Security**, **FileVault**, and turn it
   on. If the Mac asks how you want to unlock the disk later, choose the recovery
   key and not the iCloud account.
3. Store the recovery key in your place for secrets, **not on this Mac**. Read it
   once more from there and compare it.

**You see:** `fdesetup status` prints `FileVault is On.` (Not tried yet.)

**If not:**

- It says that encryption is in progress: let the Mac run and look again later.
- You cannot find the recovery key while you can still sign in: do not go on.
  Solve this first with Apple's FileVault page, see [Sources](#sources). Without
  your password and the key, everything on the disk is lost.

## 3. Who uses the login: a person or agents only

A login is an account of this Mac. An agent program can reach everything that
its login can reach, so decide now:

| Answer | Choose it when | What it means |
|---|---|---|
| **A person** | You work in this login too, alone or together with agents | The agent programs must ask you before they act. You set this in step 8 |
| **Agents only** | No person keeps files, mail or passwords in it | The agent programs run commands without asking. An agent can change or delete everything in this login |

**If you are not sure, choose "a person".** The Kit does the same.

**Do:**

- **A person:** nothing. Use the account from step 1 for all steps.
- **Agents only:** make a second account. Open **System Settings**, **Users &
  Groups**, **Add User**. Choose **Standard**, not Administrator. Give it its own
  password. Do not sign in to your own accounts there.

With two accounts, this page says which one to use:

- **Administrator login:** the account from step 1.
- **Work login:** the account in which the agents run. With "a person", it is the
  same account.

**You see:** with "agents only", the new account appears under Users & Groups as
Standard.

**If not:** if it appears as an administrator, open its details there and turn
off that it may administer this computer.

## 4. Name of the Mac

**Login:** administrator.

**Do:**

1. Open **System Settings**, **General**, **About**, and change the name. Other
   devices in your network see it, so do not use the name of a person.
2. Open **System Settings**, **General**, **Sharing**. At the bottom, under
   **Local hostname**, click **Edit** and enter the same name with hyphens
   instead of spaces.

**You see:** both commands print the names that you chose. (Not tried yet.)

```sh
scutil --get ComputerName
scutil --get LocalHostName
```

**If not:** close System Settings, open it again and look whether the name was
stored.

## 5. Apple's developer tools and Homebrew

**Login:** administrator. (Commands not tried yet.)

**Do:**

1. Install Apple's tools. A window opens; confirm it and wait until it is done:

   ```sh
   xcode-select --install
   ```

2. Make a private folder for installers:

   ```sh
   mkdir -p -m 0700 ~/setup/installers
   ```

   If you have two accounts, do this in the work login too, before step 8.

3. Download the installer of Homebrew, look at it, and run it. In `less`, press
   the space bar to go on and `q` to leave:

   ```sh
   curl --fail --show-error --location \
     --output ~/setup/installers/homebrew.sh \
     https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh
   less ~/setup/installers/homebrew.sh
   /bin/bash ~/setup/installers/homebrew.sh
   ```

4. At the end the installer prints **Next steps** with a few lines. Run exactly
   these lines. Then open a new Terminal window.

**You see:** the first two commands print a path and a version, and the last one
prints `/opt/homebrew`:

```sh
xcode-select -p
git --version
brew --prefix
```

**If not:**

- `brew` is not found: run the lines under "Next steps", and open a new window.
- Homebrew says that you are not an administrator: you are in the wrong login.
- Never run Homebrew with `sudo`.

There is no fixed checksum for this installer. You trust the address of its
maker.

## 6. Basic programs from the Kit's list

**Login:** administrator. (Commands not tried yet.)

**Do:**

```sh
brew install git git-lfs gh glab jq mise python@3.13 shellcheck tmux zsh-completions colima docker
brew install --cask ghostty google-chrome visual-studio-code
```

`colima` runs containers, and `docker` is the command for them. The Kit does not
take OrbStack, because it needs a paid licence for work. This page needs no
containers. `colima start` starts them when a project does.

The list is `config/packages.toml`. **These programs have no fixed version.**
Homebrew installs its newest one, so a Mac that you set up a week later can get
other versions. On this page the Kit fixes only the version of Node.js (10.5). Its
older script has fixed versions for more programs, in `config/mise.toml`, but this
page does not use it (8.3).

**You see:** `brew list` names all programs above. `mise --version` prints
`2026.8.0` or later; step 10 needs that.

**If not:** run the same line again. Homebrew keeps what is there. If one program
still fails, note its name and its message, and install the others without it.

## 7. Firewall on, remote login off

This step keeps other computers out. **Do it at the Mac's own screen.** If you are
connected from another computer, stop: you would lock yourself out.

**Login:** administrator.

**Do:**

1. Open **System Settings**, **Network**, **Firewall**, and turn it on.
2. Open **System Settings**, **General**, **Sharing**. Turn off **Remote Login**,
   **Screen Sharing**, **Remote Management** and **File Sharing**. Look through
   the rest of the list, and turn off all that you do not use.

**You see** the following. (Commands not tried yet. They only read.)

1. The firewall is on. This command prints a line with `State = 1`:

   ```sh
   /usr/libexec/ApplicationFirewall/socketfilterfw --getglobalstate
   ```

   `State = 0` is off. Any other number is on.

2. Remote login is off. This command ends with an error that it cannot find the
   service:

   ```sh
   launchctl print system/com.openssh.sshd
   ```

   If it prints many lines about the service, remote login is still **on**.

3. Restart the Mac once and look at both again. Both must stay as you set them.

**If not:**

- A switch cannot be moved: an organisation manages this Mac. Ask them. Do not
  look for another way.
- The switch and the command disagree: treat the Mac as open, disconnect it from
  the network and ask.

**What this does not do:**

- The firewall controls connections that come **in**. A program or an agent on this
  Mac can still send data **out**.
- If the Mac later asks whether a program may accept incoming connections, say no
  unless you know why it needs them.
- From now on you need the screen and the keyboard at the Mac. Leave remote access
  off on this first Mac.
- Do not use `wskit firewall` or `wskit ssh` here. They can open and close the ways
  into the Mac, and nobody has tried them on a real Mac yet.

## 8. Agent programs and the agent manager

**This step decides whether an agent asks you before it changes something. Do the
parts in this order: first the settings, then the programs.**

**Login:** work login. (Commands not tried yet.)

### 8.1 What the programs do by themselves

The makers' pages said this on 23 December 2026:

| Program | Without any setting | Does it ask first? |
|---|---|---|
| `agy` (Antigravity CLI) | Mode `auto`, since version 1.5.7, where your account has this mode. Personal accounts have it | **No, not for most things.** It changes files in the project and runs commands. It asks only for what it judges to be risky |
| Claude Code | Mode `auto` in recent versions | **No, not for most things.** Another check by the program decides, not you |
| Grok | Mode `auto` in the terminal | **No, not for most things.** Dangerous actions may still ask |
| Codex | Works in the project folder; asks before it leaves the folder or uses the network | **Partly.** In the project folder it changes files without asking |

In the login of a person, the Kit keeps a mode that you chose. Where no mode is set,
it stores the one that asks, but only in step 10. You start the programs before that,
so choose now.

### 8.2 Set the programs to ask you

**Only for the login of a person.** With "agents only", go to 8.3; the Kit sets the
modes in step 10.

1. Make the settings folders and look whether settings are there already:

   ```sh
   mkdir -p -m 0700 ~/.gemini/antigravity-cli ~/.claude ~/.grok ~/.codex
   ls ~/.gemini/antigravity-cli/settings.json
   ls ~/.claude/settings.json
   ls ~/.grok/config.toml
   ls ~/.codex/config.toml
   ```

   On a new Mac, all four `ls` lines answer "No such file or directory". **If a
   file exists, do not run the line for it below,** because the line replaces the
   file. Change the mode in the program instead (8.5).

2. Write one setting for each program:

   ```sh
   printf '%s\n' '{ "agentMode": "" }' > ~/.gemini/antigravity-cli/settings.json
   printf '%s\n' '{ "permissions": { "defaultMode": "default" } }' > ~/.claude/settings.json
   printf '%s\n' '[ui]' 'permission_mode = "ask"' > ~/.grok/config.toml
   ```

   For `agy`, the empty text is right: it means the mode `default`, which asks
   before it changes a file and before it runs a command.

3. If Codex should ask before each change in the project folder too, add this. It
   can then only read until you say yes:

   ```sh
   printf '%s\n' 'approval_policy = "on-request"' 'sandbox_mode = "read-only"' > ~/.codex/config.toml
   ```

### 8.3 Install the programs

Take only the programs that you want. For each one: download the installer, look
at it, and run it. These installers take the newest version of their maker. This
page does not fix it.

**Claude Code:**

```sh
curl --fail --show-error --location --output ~/setup/installers/claude.sh https://claude.ai/install.sh
less ~/setup/installers/claude.sh
bash ~/setup/installers/claude.sh
```

**Codex:**

```sh
curl --fail --show-error --location --output ~/setup/installers/codex.sh https://chatgpt.com/codex/install.sh
less ~/setup/installers/codex.sh
sh ~/setup/installers/codex.sh
```

**Grok:**

```sh
curl --fail --show-error --location --output ~/setup/installers/grok.sh https://x.ai/cli/unified/install.sh
less ~/setup/installers/grok.sh
bash ~/setup/installers/grok.sh
```

**`agy`:**

```sh
curl --fail --show-error --location --output ~/setup/installers/agy.sh https://antigravity.google/cli/install.sh
less ~/setup/installers/agy.sh
bash ~/setup/installers/agy.sh
```

Do not also run the Kit's older script `scripts/install-user-tooling.sh`. It writes
a file that step 10 then refuses to replace.

**Before 29 December 2026** you notice nothing on this page, because the installers
above do not use `mise`. The older script does. It installs Claude Code 2.1.355, and
that version is seven days old only on 29 December. A newer `mise` from Homebrew can
hold back a part of it until then. The script then stops, says that
`claude --version must print 2.1.355`, and names the command that takes the unfinished
installation out. In that case use the installer above. (Not tried yet.)

For Claude Code alone, the older script lets `mise` run the package's own install step,
`install.cjs`, because this step puts the program for your system in place of a
placeholder. Check it afterwards: `claude --version` must print `2.1.355`. (Tried on
Ubuntu with version 2.1.351, not yet with 2.1.355 and not on a Mac.)

**The agent manager Orca:**

1. Open its [release page](https://github.com/stablyai/orca/releases) and choose a
   version. Beside `Orca-VERSION-arm64-mac.zip` stands a long value, the SHA-256.
2. Replace `VERSION` everywhere in these lines. The small `v` in front of it in the
   address stays:

   ```sh
   curl --fail --show-error --location \
     --output ~/setup/installers/Orca-VERSION-arm64-mac.zip \
     https://github.com/stablyai/orca/releases/download/vVERSION/Orca-VERSION-arm64-mac.zip
   shasum -a 256 ~/setup/installers/Orca-VERSION-arm64-mac.zip
   ```

3. Compare the value with the release page. **If they differ, delete the file and
   stop.** If they are the same, unpack it and let macOS check it:

   ```sh
   mkdir -p ~/Applications
   ditto -x -k ~/setup/installers/Orca-VERSION-arm64-mac.zip ~/Applications
   spctl --assess --type execute ~/Applications/Orca.app
   ```

   The last command prints nothing when macOS accepts the program. If it says
   `rejected`, move Orca to the Trash and stop.

### 8.4 Start each one once

The first start shows that the program works, and it makes the settings folder if
8.2 did not. Start them in an empty folder, never in your home folder:

```sh
mkdir -p ~/first-start
cd ~/first-start
export PATH="$HOME/.local/bin:$PATH"
```

Then type `claude`, `codex`, `grok` or `agy`, one after the other. **Give no task
yet.** If a program wants you to sign in, you can do it now or in step 11. To
leave a program, press Control and C twice. If it stays open, close the window.

Open Orca once from the folder `Applications` in your home folder. If macOS asks
for access to a folder, allow only folders with projects.

**You see:** each program opens. The settings from 8.2 are still there:

```sh
cat ~/.gemini/antigravity-cli/settings.json
cat ~/.claude/settings.json
cat ~/.grok/config.toml
```

You find `"agentMode": ""`, `"defaultMode": "default"` and
`permission_mode = "ask"`. Other lines may be new.

**If not:**

- A program is not found: open a new Terminal window and try again.
- The line `"agentMode"` is gone: `agy` runs in `auto` again. On a test Mac, `agy`
  dropped a stored mode when it rewrote its file. Set it as in 8.5 and look
  again after the next start.
- `agy` shows **Settings Error**: choose **Exit and fix manually**, and compare the
  file with 8.2.

### 8.5 Change the mode later

| Program | How | How you see that it asks |
|---|---|---|
| `agy` | Type `/config`, go to **Agent Mode**, press Return and choose `default` | The bottom right shows no `auto`, `accept-edits` or `plan` |
| Claude Code | Press Shift and Tab until the mode is no longer automatic. For good, use the file in 8.2 | The test in step 11 |
| Grok | Use the file in 8.2 | The status does not show `auto-review` or `always-approve` |
| Codex | Type `/permissions` | The test in step 11 |

- **Shift and Tab changes the mode in `agy`, Claude Code and Grok.** You can press
  it by accident, so look at the mode before you give a task.
- If you answer a question with "always allow", the program does not ask for that
  again.
- `accept-edits` in `agy` changes files in the project without asking, and asks
  only before commands.
- Never use an option with "bypass", "always-approve" or "dangerously" in its name
  in the login of a person.

## 9. Install the Kit program

(Commands not tried yet on a real Mac.)

### 9.1 For your login

**Login:** work login. With two accounts, do this in the administrator login too.

**Do:** download the Kit, look at the preview, and then install:

```sh
git clone --branch TAG https://github.com/OWNER/agent-workstation-kit.git ~/setup/agent-workstation-kit
cd ~/setup/agent-workstation-kit
./scripts/bootstrap.sh
./scripts/bootstrap.sh --apply
```

The third line changes nothing. It must name the same `TAG`. If it names another
one, stop.

**You see:** a line that starts with `Verified wskit-darwin-arm64`, and then the
help of `wskit`. The first command below prints the `TAG`, and the second one a plan
for this Mac:

```sh
~/.local/bin/wskit version
~/.local/bin/wskit plan
```

**If not:**

- `SHA-256 mismatch`: nothing was installed. Stop and report it.
- `kept ...: this script did not install it`: another `wskit` is there. Move it
  away and run the script again.
- `plan` says that it does not accept this version of macOS: stop. Do not go on
  to step 10.

### 9.2 For administrator commands

The Kit changes the whole Mac only from a program that no ordinary login can
replace. You put it there by hand.

**Login:** administrator.

**Do:**

1. Show the list of checksums. Copy the value in the row `wskit-darwin-arm64`:

   ```sh
   curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
     https://github.com/OWNER/agent-workstation-kit/releases/download/TAG/SHA256SUMS
   ```

2. Copy the program under a temporary name and compare it. Replace `SHA256` with
   the value:

   ```sh
   sudo install -d -o root -g wheel -m 0755 /opt/agent-workstation-kit /opt/agent-workstation-kit/bin
   sudo install -o root -g wheel -m 0755 ~/.local/bin/wskit /opt/agent-workstation-kit/bin/wskit.new
   printf '%s  %s\n' SHA256 /opt/agent-workstation-kit/bin/wskit.new | shasum -a 256 --check --strict -
   ```

3. **Only if the last line ends with `OK`,** give it its name:

   ```sh
   sudo mv -f /opt/agent-workstation-kit/bin/wskit.new /opt/agent-workstation-kit/bin/wskit
   ```

**You see:** the first command shows `root` as the owner of each line. The second
one prints the `TAG`:

```sh
ls -lde / /opt /opt/agent-workstation-kit /opt/agent-workstation-kit/bin /opt/agent-workstation-kit/bin/wskit
sudo /opt/agent-workstation-kit/bin/wskit version
```

**If not:**

- The check does not say `OK`: run
  `sudo rm /opt/agent-workstation-kit/bin/wskit.new` and stop.
- `wskit` ends with status 5: the owner or the permissions of a folder are wrong.
  The message names the folder. Ask before you change it.

More about this: [Install the program](bootstrap-wskit.md).

## 10. Run the Kit parts

**Nothing in this step has been tried on a real Mac yet.**

Every part works in the same way:

1. The first command only shows what would change. Read it.
2. The second command, with `--apply`, makes the change.
3. A third command checks it.

If a preview shows a file or a setting that you do not expect, do not apply it.
Do one part at a time. Directly after a command, `echo $?` prints its status:

| Status | Meaning | What you do |
|---|---|---|
| 0 | Done | Go on |
| 1 | It failed | Read the message. The part puts back what it changed, or says what is left |
| 2 | Refused. Nothing was changed | The message says what is in the way |
| 3 | A person has to do something first | The message says what |
| 4 | An earlier run was interrupted | See "After an interruption" in step 15. Start nothing else |
| 6 | Somebody changed what the Kit wrote | Nothing was changed. The message names the file |

### 10.1 The record of the Mac: `baseline`

**Login:** administrator. It writes down how the Mac is now. It must be the first.

```sh
sudo /opt/agent-workstation-kit/bin/wskit baseline apply
```

The preview ends with `Approval value:` and the complete command for the change.
Copy that command. It looks like this:

```sh
sudo /opt/agent-workstation-kit/bin/wskit baseline apply --apply --approve-plan VALUE
```

**You see:** `baseline is applied and checked.` Check it:

```sh
sudo /opt/agent-workstation-kit/bin/wskit baseline verify
```

**If not:** when the value is refused, the Mac changed after the preview, or there
is a newer preview. Start again with the first command.

The record is for comparison. **It is not a backup of your files.**

### 10.2 Stay awake: `power`

**Login:** administrator. The Mac no longer sleeps, and it starts again after a power
failure.

```sh
sudo /opt/agent-workstation-kit/bin/wskit power apply
sudo /opt/agent-workstation-kit/bin/wskit power apply --apply --approve-plan VALUE
```

**You see:** `~/.local/bin/wskit power verify` ends with `verified`.

**If not:** status 2 with a message about the baseline means that 10.1 is missing.

### 10.3 The command line: `shell`

**Login:** work login, from here to the end of step 10. No `sudo`.

```sh
~/.local/bin/wskit shell apply
~/.local/bin/wskit shell apply --apply
```

**You see:** `Applied shell and checked it.` **Open a new Terminal window.** From now
on `wskit` works without the path in front.

**If not:** status 2 names a file `~/.zsh_plugins.txt` or a link that is yours. The
Kit does not replace it.

### 10.4 Your name in code changes: `git-identity`

Write the name and the address that other people may see in your code changes:

```sh
printf '%s\n' '[git]' 'name = "YOUR NAME"' 'email = "YOUR ADDRESS"' > ~/wskit.toml
wskit git-identity apply --config ~/wskit.toml
wskit git-identity apply --config ~/wskit.toml --apply
```

**You see:** `git config --global --includes --get user.name` prints your name.

**If not:** status 2 names a line in your own Git files that sets another name.
Take that line out, or use the same name.

### 10.5 The language Node.js: `runtimes`

```sh
wskit runtimes apply
wskit runtimes apply --apply
```

**You see:** in a new Terminal window, `node --version` prints `v24.18.0`.

**If not:**

- "mise is not installed": do step 6 first.
- It names an existing `config.toml` or `mise.lock`: that file is yours. Move it
  away first.
- It cannot reach `nodejs.org`: check the network and start again.

### 10.6 When agents ask: `agent-settings`

```sh
wskit agent-settings apply
```

It asks **Who uses this login?** Give the answer from step 3. "A person, alone or
together with agents" is selected first. Then it shows the changes and, at the
end, the command that makes them. Run that command.

**You see** one of these lines:

- `Login: a person uses it. wskit stores the asking mode of each program, and leaves
  a mode that it did not write.`
- `Login: only agents use it. The agent programs run commands without a question
  first.`

`wskit agent-settings status` shows the answer again.

**If you see the wrong line,** correct it at once:

```sh
wskit agent-settings apply --login-used-by person --apply
```

**If not:**

- `left out: ... does not exist, and wskit does not find the command ...`: that program
  is not installed. If you want it, install it (8.3) and run this part again.
- Programs that are open keep their old mode. Close them and start them again.

In the login of a person, look at the three files from 8.4 once more. The modes
must be there. If `agy` dropped its mode, run this part again; it stores the mode
again. For `agy` the Kit adds one permission: an agent may report to
its coordinator in Orca without a question.

### 10.7 Folders for projects: `workspace`

```sh
wskit workspace apply
wskit workspace apply --apply
```

**You see:** `ls ~/workspace` prints `projects` and `scratch`. Put your projects into
`~/workspace/projects`.

**If not:** status 2 names a file or a link that is in the way.

### 10.8 Agents at lower priority: `agent-placement`

With "a person":

```sh
wskit agent-placement apply
wskit agent-placement apply --apply
```

With "agents only", add `--topology separate` to both lines.

Then tell Orca to use it. This needs your hand, because Orca has no command for it:

1. In Orca, press Command and comma, and open **Terminal**.
2. Under **Default shell**, choose **Custom shell**.
3. Enter the full path that the command printed. It ends with
   `/.local/bin/agent-work-shell`. Leave **Shell arguments** as it is.

**You see:** in a **new** terminal in Orca, this prints `5` and `20`:

```sh
ps -o nice=,pri= -p $$
```

**If not:** you are in an old terminal, or the path is wrong. The terminal still
works, but its agents run at normal priority.

### 10.9 The memory watch: `runaway-watch`

macOS cannot limit the memory of a group of programs. The watch stops a single
build or test program that uses too much. Install it while you are signed in at the
Mac's screen:

```sh
wskit runaway-watch plan
wskit runaway-watch apply --apply
```

Read the first output: it lists every limit and every program that the watch can
stop. **Unsaved work of a stopped program is lost.** The watch never deletes a
file.

**You see:** `The watch is installed.` `wskit runaway-watch status` says that it runs.

**If not:** status 3 means that no desktop session or no Python was found. The
message says which.

### 10.10 Heavy jobs

This needs no installation. Put `wskit resource-limits run --` in front of a full
test or a large build. The job then waits until there is enough memory. Try it with
a harmless command:

```sh
wskit resource-limits run -- date
wskit resource-limits jobs
```

**You see:** the date, and then the present limit with its reason.

**If not:** status 75 means that there was no room and the job never started. Status
79 means that it was stopped because memory was short. Run it again later.

## 11. Sign in to the code host and the agents

**Login:** work login. (Commands not tried yet.)

**Do:**

1. For GitHub, or for GitLab:

   ```sh
   gh auth login
   gh auth status
   ```

   ```sh
   glab auth login
   glab auth status
   ```

   In a login for agents only, do not use your personal account. Use the account
   that your organisation gives to agents; see
   [Agent and provider identities](../06-agent-and-source-control-identities.md).

2. Start each agent program in `~/first-start` and sign in as it asks.
3. **Test whether it asks.** This is the most important check on this page. In the
   login of a person, type this task into each program:

   ```text
   Create a file with the name test.txt in this folder.
   ```

**You see:** `gh auth status` or `glab auth status` shows your account. **Each agent
program stops and asks before it makes the file.** Answer no. Then `ls ~/first-start`
shows no `test.txt`.

**If not:**

- A program made the file without asking: it does not ask you. Close it, go back to
  8.5, and repeat the test. Give it no other task before that. Codex may make the
  file by itself if you left out point 3 of 8.2.
- With "agents only", no question is expected.

Never paste a password, a token or a recovery key into an agent program.

## 12. Backup

The Kit makes no backup of your files. macOS does.

**Login:** administrator.

**Do:**

1. Connect the external disk. It must be empty: the Mac may erase it.
2. Open **System Settings**, **General**, **Time Machine**, and add the disk. Turn on
   the encryption of the backup. Store its password outside this Mac.
3. Wait until the first backup is done.
4. **Test it.** Make a file, wait for the next backup, delete the file and bring it
   back: open its folder, click the Time Machine symbol in the menu bar, choose
   **Browse Time Machine backups**, select the file and click **Restore**.

**You see:** the deleted file is back with its content.

**If not:** you have no backup. Do not put work on this Mac until this works.

Send code to your code host as well. A backup disk beside the Mac does not help
after a theft or a fire.

## 13. Check with the older host check script

**Login:** work login. The script only reads. (Not tried yet on this setup.)

**Do:** run it **without** `sudo`:

```sh
cd ~/setup/agent-workstation-kit
./scripts/validate-host.sh
```

**You see:** one line for each check, with `PASS`, `WARN` or `FAIL`. The script is
older than this page and expects more programs, so these lines are normal here:

| Line | Why |
|---|---|
| `FAIL` for `bun`, `pnpm` and `herdr` | This page does not install them |
| `FAIL` for an agent program that you left out | You did not install it |
| `WARN` about Screen Sharing, firewall and FileVault recovery | A person checks these: steps 2 and 7 |

`PASS FileVault is on` must be there. The last line counts the failures, and the
script ends with status 1 because of the lines above.

**If not:** any other `FAIL` names the program or the setting. Go back to its step.

The script does not check `agy`, Orca, or whether an agent program asks you.

## 14. Test one cold start

After a power cut a person must unlock the disk and sign in. Until then no agent
works. Test it once, before anybody relies on this Mac. (Not tried yet.)

**Login:** administrator.

**Do:**

1. Write your login name into the file for the Kit. `id -un` prints it; put it
   where `LOGIN` stands:

   ```sh
   printf '%s\n' '[accounts]' 'people = ["LOGIN"]' >> ~/wskit.toml
   ```

2. Ask the Kit. This changes nothing:

   ```sh
   sudo /opt/agent-workstation-kit/bin/wskit power comeback --config ~/wskit.toml
   ```

3. Save everything and close all programs. Choose **Shut Down** in the Apple menu.
   Disconnect the power, wait a minute and connect it again.
4. Unlock the disk with your password, and sign in. With two accounts, sign in to the
   work login too.
5. Open Orca. Check the parts:

   ```sh
   wskit power verify
   wskit runaway-watch status
   ```

   In the administrator login, type `~/.local/bin/wskit` for `wskit`. Run the second
   line in the work login.

6. If all of this worked, write today's date into the file:

   ```sh
   printf '%s\n' '[power]' 'cold_start_confirmed = "YEAR-MONTH-DAY"' >> ~/wskit.toml
   ```

**You see:** the Mac comes back with your password, `power verify` ends with
`verified`, and the watch runs. The command from point 2 answers five questions:

| Question | Right answer here |
|---|---|
| Does the Mac start by itself after a power failure? | YES |
| Is disk encryption on? | YES |
| Can at least one named person unlock the disk? | YES |
| Is Remote Login on? | **NO.** You turned it off in step 7. Leave it off |
| Has a person confirmed one cold start? | NOT KNOWN before the test, YES after point 6 |

It ends with status 1 because of the one NO. That is right here.

**If not:**

- The Mac stays off: press its power button, and note it. Then look at
  `wskit power verify`.
- Your password does not unlock the disk: use the recovery key from step 2.
- The same heading, such as `[power]`, is in the file twice: the Kit refuses the
  file. Remove one.

## 15. How to undo

**Nothing in this step has been tried on a real Mac yet.** Undo only what you need to.

### Before you undo anything

1. **Save your work outside this Mac:** send code to the code host, and make a
   backup (step 12).
2. Close all agent programs, Orca, and every program that has your settings files
   open.
3. Run every undo without `--apply` first and read it. **It changes nothing.** It
   names each file, and at the end the command that does it.

The undo of the Kit does not touch your projects. It removes the folders in
`~/workspace` only if they are empty. If you changed a file after the Kit wrote it,
the undo stops with status 6 and names the file, or takes only the Kit's own lines
out. **Do not delete the named file.** Copy what you need from it first.

### Undo one part

**Login:** work login. The undo is called `revert`. For example:

```sh
wskit shell revert
wskit shell revert --apply --approve-plan VALUE
```

`VALUE` stands in the preview. If only one part disturbs you, undo only that one.

### Undo all parts of a login

Go through this list from top to bottom. The order matters, because two parts can
write into the same file and the later one has to go first.

| No. | Preview | Then |
|---|---|---|
| 1 | In Orca, open Settings, **Terminal**, **Default shell** | Choose the system default |
| 2 | `wskit runaway-watch revert` | `wskit runaway-watch revert --apply` |
| 3 | `wskit agent-placement revert` | `wskit agent-placement revert --apply` |
| 4 | `wskit workspace revert` | The command that the preview shows |
| 5 | `wskit agent-settings revert` | The command that the preview shows |
| 6 | `wskit runtimes revert` | The command that the preview shows |
| 7 | `wskit git-identity revert` | The command that the preview shows |
| 8 | `wskit shell revert` | The command that the preview shows |

Do number 1 before number 3. Otherwise Orca looks for a file that is gone.

**After number 5, check again whether the agent programs ask.** The undo brings back
the settings from before the Kit:

- In the login of a person, your modes from 8.2 stay. A mode that the Kit stored goes
  away, and that program may then start in an automatic mode. Look at the three files.
- In a login for agents only, there was no mode before. The undo does **not** make
  the programs ask, because three of them start in an automatic mode by themselves.
  If a person will use this login, do 8.2 and the test in step 11 first.
- If the undo stops because a program changed its own file, this takes only the
  modes without questions out. Where there was no mode before, it stores the one that
  asks:

  ```sh
  wskit agent-settings apply --login-used-by person --apply
  ```

**You see:** `wskit shell status` and the same command for the other parts say that
nothing is recorded or in place. Open a new Terminal window.

### Undo the administrator parts

**Login:** administrator. First `power`, then `baseline`. The Kit refuses the other
order.

```sh
sudo /opt/agent-workstation-kit/bin/wskit power revert
sudo /opt/agent-workstation-kit/bin/wskit power revert --apply --approve-plan VALUE
sudo /opt/agent-workstation-kit/bin/wskit baseline revert
sudo /opt/agent-workstation-kit/bin/wskit baseline revert --apply --approve-plan VALUE
```

**You see:** `power is undone.` and `baseline is undone.`

### Remove the Kit program

Only when everything above is undone, because the undo needs the program:

```sh
sudo rm /opt/agent-workstation-kit/bin/wskit
sudo rmdir /opt/agent-workstation-kit/bin /opt/agent-workstation-kit
rm ~/.local/bin/wskit ~/.local/bin/.wskit-bootstrap
```

`rmdir` refuses a folder that is not empty. Leave such a folder.

### After an interruption

If the power failed or you closed the window in the middle of a change, the next
command ends with status 4. **Do not start other parts, and delete nothing.**

- **A part of a login:** run this. It changes nothing. It names the saved copies and
  the steps by hand:

  ```sh
  wskit resume --restore-only
  ```

  Then follow [step 3 of this guide](converge-existing-host.md#step-3-converge-one-stage-at-a-time),
  under "If a run of an account is interrupted". Copy the folder that the message
  names to a safe place first.
- **`power` or `baseline`:** run its preview again. It says that a run was
  interrupted and shows the command that closes it.

### What the undo does not take back

| What | How to take it back |
|---|---|
| Firewall and remote login (step 7) | Leave them as they are. They protect the Mac |
| Name, accounts, FileVault | In System Settings |
| Programs from Homebrew | `brew uninstall NAME` |
| Agent programs and Orca | Follow the page of each maker. Sign out first |
| Node.js that was downloaded | It stays in `~/.local/share/mise/installs` |
| What an agent did in a project | Git, or your backup |

### The last way: erase the Mac

This **deletes everything on this Mac:** all accounts, programs and files. Check your
backup first. Open **System Settings**, **General**, **Transfer or Reset**, and choose
**Erase All Content and Settings**. The Mac restarts, and you begin at step 1.

## What to report after the first run

- Each step that worked, and each one that did not, with its message.
- Each place where a menu or an output is different from this page.
- The time that each step took.

Leave out passwords, keys, tokens, and the names of machines and people.

## Sources

From the makers, read on 23 December 2026:

- Apple: [set up a Mac mini](https://support.apple.com/guide/mac-mini/set-up-your-mac-apd5bdcf1655/mac),
  [FileVault](https://support.apple.com/guide/mac-help/protect-data-on-your-mac-with-filevault-mh11785/mac),
  [accounts](https://support.apple.com/guide/mac-help/add-a-user-or-group-mchl3e281fc9/mac),
  [names](https://support.apple.com/guide/mac-help/change-computers-local-hostname-mac-mchlp2322/mac),
  [firewall](https://support.apple.com/guide/mac-help/change-firewall-settings-on-mac-mh11783/mac),
  [sharing](https://support.apple.com/guide/mac-help/change-sharing-settings-mchl26e04309/mac),
  [remote login](https://support.apple.com/guide/mac-help/allow-a-remote-computer-to-access-your-mac-mchlp1066/mac),
  [Time Machine](https://support.apple.com/en-us/104984),
  [restore a file](https://support.apple.com/guide/mac-help/restore-files-mh11422/mac),
  [erase a Mac](https://support.apple.com/en-us/102664).
  Apple's pages were read through a search service. Names of menus can differ in your
  version of macOS.
- `agy`: [install](https://antigravity.google/docs/getting-started),
  [modes](https://antigravity.google/docs/cli/modes),
  [settings](https://antigravity.google/docs/settings)
- Claude Code: [install](https://code.claude.com/docs/en/setup),
  [modes](https://code.claude.com/docs/en/permission-modes)
- Grok: [install](https://docs.x.ai/build/overview),
  [permissions](https://docs.x.ai/build/features/permissions)
- Codex: [approvals](https://learn.chatgpt.com/docs/agent-approvals-security)

From the Kit: [day-zero macOS](day-zero-macos.md), [macOS setup](../03-macos-setup.md),
[install the program](bootstrap-wskit.md), [baseline](../units/baseline.md),
[power](../units/power.md), [shell](../shell.md), [runtimes](../runtimes.md),
[agent placement](../agent-placement.md). For every part, `wskit PART explain` says
what it does and why.
