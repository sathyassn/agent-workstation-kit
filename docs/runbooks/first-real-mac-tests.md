# Order of the tests on the first real Mac mini

[Documentation home](../README.md) · [Remote Mac](remote-mac.md) · [After a power cut](after-power-cut.md) · [Release checklist](../13-public-release-checklist.md#real-macs-after-the-release)

This page is for the first real Mac that runs the Kit, a Mac mini with Apple silicon. It
comes after the publication of 1.0.0 on 4 January 2027 (goal). The tests go from the
smallest risk to the largest, over four days. The fifth day is for repairs. When all steps
have passed, the line "First real Mac" in the release checklist can be closed. A portable
Mac needs its own test.

Nobody has done these steps on a real Mac yet.

| Day | Steps | What can go wrong at worst | Time |
|---|---|---|---|
| 1 | 0 to 8: read, record, set up one account | A test account has to be deleted | 5 to 7 hours |
| 2 | 9 to 14: names, search, sleep, containers, accounts, private network | A setting has to be put back by hand | 5 to 6 hours |
| 3 | 15 to 20: firewall, SSH, Screen Sharing, office VPN, power cuts | Nobody gets in from outside, or the disk has to be unlocked with the recovery key | 4 to 5 hours |
| 4 | 21 to 23: undo everything, erase the Mac, the whole way with `wskit setup` | The Mac is set up again | 5 to 8 hours |
| 5 | Repairs, and the failed steps again | | One day |

**The times are estimates.** Only the waiting times are known from the pages of the parts:
10 minutes for the safety timer, and up to 15 minutes until the search of macOS forgets the
files. Downloads can take longer. Write down the real time of each step.

## Before the first day

- **The Mac is empty.** No work, no private files and no sign-in of a person that matters.
  The last way back is always to erase it.
- **One person sits at its screen** for all of days 1 to 3, with a keyboard at the Mac.
- **You need** a second computer in the private network, a device that is not in it, an
  external disk for a backup, a place for secrets outside this Mac, and, for step 18, the
  sign-in for an office VPN.
- **The programs come from the published release.** Compare the downloaded program with
  `SHA256SUMS`, as in [Check a Go download](../maintenance/releasing.md#check-a-go-download).
- **Read the pages of the parts** first. This page gives the order. The commands and their
  details are in the page of each part.

In the steps, `W` stands for `sudo /opt/agent-workstation-kit/bin/wskit`. **Apply NAME**
means: run `W NAME apply`, read the preview, and run the command with `--apply` and
`--approve-plan` that it shows. If the part needs options, add `--config FILE` to the first
command. **Undo NAME** means the same with `revert`. The parts of an
account run as `wskit NAME apply` and `wskit NAME apply --apply`, without `sudo`. Their undo
is the command that the preview of `wskit NAME revert` shows. The pages of the newer parts
are [Setup](../setup.md), [Homebrew programs](../packages-user.md), [Tools](../tools.md),
[Runaway watch](../runaway-watch.md), [Orca](../units/orca.md),
[Safety timer](../safety-timer.md) and [VPN](../vpn.md).

After each apply, do three things: `verify`, the same apply once more (it must say that
there is nothing to change), and a look at what you expected to see.

## Reasons to stop

Stop the whole test, change nothing more, and report it, when one of these happens:

- A file or a setting of a person is gone or changed, and no preview said so.
- A command changes the Mac without `--apply`, or accepts a wrong approval value. The one
  exception is `wskit agent-placement verify --move`.
- You are shut out, and after 11 minutes you are still not in again.
- The account of the agents gets in over SSH, or gets administrator rights.
- An agent program in the login of a person runs a command without a question.
- A password, a key or a token appears in an output or a log.
- The same step fails a second time in the same way.

Any other failure stops only its own step. Undo that part, write down the exact words, and
go on with the next step that does not need it.

## Day 1: read, record, one account

### 0. Prepare the Mac

- **Do:** Install all updates of macOS. Create the administrator account. Turn on the
  disk encryption and store the recovery key outside the Mac. Restart, unlock the disk, and
  read the recovery key once from its place. Make a backup on the external disk. Create a
  second account, "test login", as Standard in System Settings.
- **Shows:** nothing about the Kit. It makes every later step safe.
- **Time:** 1 to 2 hours.
- **Way back:** erase the Mac.
- **Stop when:** you cannot read the recovery key, or the Mac names an owner that you do not
  know.

### 1. Install the program and only look

- **Do:** In both accounts: `./scripts/bootstrap.sh`, then with `--apply`. Put the program
  for the administrator in place as in [Install `wskit`](bootstrap-wskit.md). Then
  `wskit version`, `wskit plan`, `wskit setup` and `wskit doctor`, and `W setup`.
- **Shows:** the published files work on a real Mac, `wskit` accepts this macOS, and the
  previews change nothing.
- **Time:** 20 minutes.
- **Way back:** delete the program, as in [Install `wskit`](bootstrap-wskit.md).
- **Stop when:** the checksum or the tag does not fit, or a preview changes a file.

### 2. The record: `baseline`

- **Do:** Apply `baseline`. Undo it. Apply it again.
- **Shows:** the first change as administrator, the approval value, and an undo on a real
  Mac. Compare the record with the programs and accounts that you see.
- **Time:** 15 minutes.
- **Way back:** undo `baseline`. See [Baseline](../units/baseline.md).
- **Stop when:** `verify` fails directly after the apply. Every later part of the machine
  needs this record.

### 3. Files of one account: `shell`, `git-identity`, `workspace`

- **Do:** In the test login. Put two lines of your own into `~/.zshrc` first. Apply the
  three parts, open a new terminal, undo them in the opposite order, and apply them again.
- **Shows:** your lines stay, and the undo brings back the files from before.
- **Time:** 30 minutes.
- **Way back:** undo each part, or delete the test login.
- **Stop when:** one of your two lines is gone, or a new terminal does not open.

### 4. Programs from Homebrew: `packages-user`

- **Do:** In the administrator account, install Homebrew from the page of its maker. Apply
  `packages-user` there.
- **Shows:** Homebrew installs the whole list. Write down each program that fails.
- **Time:** 30 to 60 minutes.
- **Way back:** the undo leaves the programs. Remove one with `brew uninstall NAME`.
- **Stop when:** Homebrew changes or removes a program that the preview did not name.

### 5. Exact versions: `runtimes` and `tools`

- **Do:** In the test login, apply `runtimes`, then `tools`. Open a new terminal and compare
  the versions of Node.js, Codex and Claude Code with `config/mise.toml`.
- **Shows:** mise from Homebrew installs every version of the list on a real Mac.
- **Time:** 30 minutes.
- **Way back:** undo `tools`, then `runtimes`. The downloaded versions stay in the folder of
  mise.
- **Stop when:** `verify` names another version than the list.

### 6. Who uses the login: `agent-settings`

- **Do:** In the test login, apply `agent-settings` with the answer "a person". Start each
  agent program for the first time in an empty folder, sign in with a test account, and give
  it the task "Create a file with the name test.txt in this folder". Then change the answer
  to "only agents", start the programs again and repeat the task. At the end go back to "a
  person" and test once more.
- **Shows:** which programs really ask, and whether `agy` keeps its mode at the first start.
- **Time:** 45 minutes.
- **Way back:** answer "a person" again. The undo alone brings back the settings from before,
  and some programs then run commands without a question.
- **Stop when:** with the answer "a person", a program runs a command without a question.
  Codex may create a file in the project folder without one, because its asking mode allows
  that.

### 7. Load: `agent-placement`, `orca`, `runaway-watch` and heavy jobs

- **Do:** In the test login, signed in at the screen. Apply `agent-placement` and `orca`, set
  the shell in Orca by hand, and read the priority in a new terminal with
  `ps -o nice=,pri= -p $$`. It must print `5` and `20`. Apply `runaway-watch`. Start a
  harmless program of its list that takes more memory than the limit, with nothing else
  open, and look at `wskit runaway-watch status`. Run a small job with
  `wskit resource-limits run`.
- **Shows:** the lower priority in Orca, and that the watch stops only the test program.
- **Time:** 1 hour.
- **Way back:** set the shell in Orca back first, then undo `runaway-watch`, `orca` and
  `agent-placement`.
- **Stop when:** the watch stops a program that is not in its list, or a new terminal ends at
  once.

### 8. An interrupted run of an account

- **Do:** Undo `tools` and remove one version with `mise uninstall`. Start the apply again,
  and close the terminal window while mise downloads. Then repeat it, and end `wskit` with
  `kill -KILL`. Follow the message of `wskit resume --restore-only`.
- **Shows:** after a closed window the files are as before. After the kill, the steps by hand
  are right and enough.
- **Time:** 30 minutes.
- **Way back:** the steps by hand in
  [Converge an existing host](converge-existing-host.md), step 3. Otherwise delete the test
  login.
- **Stop when:** the steps leave a file that is neither the old nor the new version.

## Day 2: the machine, without closing a way in

Remote Login, Screen Sharing and Remote Management are off on this day.

### 9. Names: `machine-identity`

- **Do:** Apply `machine-identity`, restart, run `verify`, undo it, and apply it again.
- **Shows:** the three names stay after a restart, and the undo brings back the old ones.
- **Time:** 20 minutes.
- **Way back:** undo it, or change the names in System Settings. See
  [Machine identity](../machine-identity.md).
- **Stop when:** the undo leaves another name than before.

### 10. The search: `indexing`

- **Do:** First save the list while it is empty:
  `sudo mdutil -P /System/Volumes/Data > ~/empty-list.plist`. The terminal must not have Full
  Disk Access. Put a file with a rare word into the project folder and wait until the search
  finds it. Add another folder to Search Privacy by hand. Then apply `indexing`, add the
  project folder as the preview says, and run `verify` until it no longer says `deferred`.
  Undo it, and remove only the project folder.
- **Shows:** the real form of the list, also when it is empty, and that the search forgets
  the files and finds them again.
- **Time:** 45 minutes, up to 30 of them waiting.
- **Way back:** remove the folder in System Settings. The Kit does not write into this list.
  See [Indexing](../units/indexing.md).
- **Stop when:** the list cannot be read or has another form. Keep the saved file for the
  repair day.

### 11. Awake: `power`

- **Do:** Write down the output of `pmset -g custom`. Set the sleep to a few minutes by hand,
  and see that the Mac sleeps. Apply `power`. Leave the Mac alone for an hour, with a command
  that writes the time into a file each minute. Then run `wskit power verify`.
- **Shows:** the Mac stays awake: the file has every minute. A virtual Mac cannot show this.
- **Time:** 1 hour 30 minutes, 1 hour of it waiting.
- **Way back:** undo `power`. It brings back the few minutes that you set. Then set the sleep
  from your note again, and compare `pmset -g custom` with it. See
  [Power](../units/power.md).
- **Stop when:** a value that the preview did not name has changed.

### 12. Containers: `workloads`

- **Do:** In the test login, at the screen. Apply `workloads`, start Colima for the first
  time as in [Workloads](../workloads.md), and run `docker run --rm hello-world`. Sign out
  while a container runs, sign in again, wait two minutes, and look at `colima status`.
- **Shows:** a container on a real Mac, the start at the sign-in and the stop at the
  sign-out. A virtual Mac cannot run Colima.
- **Time:** 45 minutes.
- **Way back:** undo `workloads`. `colima delete --data` removes the virtual machine with
  everything in it.
- **Stop when:** Colima keeps the Mac from signing out, or uses the memory that the Mac needs.

### 13. Accounts: `accounts`

- **Do:** Write the file for `--config` as in [Accounts](../accounts.md), with an account for
  the agents, the administrator and one person. Apply `accounts`. Try to sign in as the new
  person before a password is set, set one as the preview says, and sign in. Look at the
  rights of the home folders, and with `sudo fdesetup list` at who can unlock the disk. Then
  undo the part. The account that was used must stay, and the unused one must go.
- **Shows:** accounts on a real Mac, the first sign-in after an administrator set the
  password, and what this means for the disk encryption.
- **Time:** 1 hour.
- **Way back:** undo it. Save the files of an account that stays, and remove it in System
  Settings.
- **Stop when:** the administrator can no longer sign in or unlock the disk, the account of
  the agents is an administrator, or the undo removes a home folder with files.

Apply `accounts` again before you go on. The next steps need it.

### 14. The private network: `mesh-vpn`

- **Do:** Install the service of Tailscale without the app, as in
  [Mesh VPN](../mesh-vpn.md). Apply `mesh-vpn`, sign in as a person, and run `verify`.
  Restart, and run it again. Reach the Mac from the second computer. Preview the undo while
  the connection is up. It must change nothing and name the step of a person.
- **Shows:** the service on a real Mac, a real sign-in, and the connection after a restart.
- **Time:** 30 minutes.
- **Way back:** `sudo tailscale down` at the Mac, then undo `mesh-vpn`. Remove the Mac in the
  list of the private network.
- **Stop when:** `wskit` shows an address, a name or an ID of the network, or its undo cuts a
  connection that is up.

## Day 3: the ways in, and power cuts

Stay at the screen of the Mac. For steps 15 and 16, there is a second way back beside the
safety timer: log in at the screen and run `W disarm`. It shows how the last change ended, and when the time is
over, it puts a change back that is not back yet.

### 15. The firewall: `firewall`

- **Do:** Write down the state of the firewall and of its stealth mode. Apply `firewall`, and
  **do not confirm**. Wait 11 minutes. Everything must be as before. Apply it again, and
  confirm as the command says: sign out, sign in again at the screen, and run the `disarm`
  command there. Restart, and run `verify`.
- **Shows:** the safety timer on a real Mac, with a change that goes back and one that stays.
  A login at the screen counts as a new connection.
- **Time:** 45 minutes, 11 of them waiting.
- **Way back:** wait for the timer, or undo `firewall` and confirm at the screen. See
  [Firewall](../firewall.md).
- **Stop when:** the change does not go back by itself. **Do not do step 16 then,** because it
  relies on the timer.

### 16. SSH: `ssh`

- **Do:** Put the public key of the second computer into the administrator account, the
  account of the person and the account of the agents. Apply `ssh`, and do not confirm. Wait
  11 minutes, and compare the files in `/private/etc/ssh` with those from before. Apply it
  again, and confirm over SSH from the second computer. Then try from there: the
  administrator and the person get in with the key; nobody gets in with a password; `root`
  and the account of the agents do not get in, although the key is there. Restart, and try
  again. Keep one SSH session open while you undo the part, and write down whether macOS ends
  it. At the end, take the key out of the account of the agents.
- **Shows:** a login over the private network after the change, the way back without a
  confirmation, and that the agents stay out.
- **Time:** 1 hour.
- **Way back:** wait for the timer. Otherwise undo `ssh` and confirm at the screen. See
  [SSH](../ssh.md).
- **Stop when:** the account of the agents gets in, or the administrator does not.

### 17. Screen Sharing

- **Do:** With the firewall of step 15 on, turn on Screen Sharing in System Settings, for the
  named person only. Connect from the second computer over the private network, and work for
  10 minutes: type, scroll, play a video. Note the delay that you feel and the quality of the
  picture. Then try from the device outside the private network, and write down whether it
  reaches the Mac. The firewall of macOS cannot tell networks apart, so it may. The Kit does
  not set up Screen Sharing on a Mac.
- **Shows:** speed and picture on a real Mac, and whether the firewall lets it through.
- **Time:** 30 minutes.
- **Way back:** turn Screen Sharing off.
- **Stop when:** somebody who is not named gets in.

### 18. The office VPN: `vpn`

- **Do:** Add the connection of the office in System Settings, and connect it. Name one host
  behind it, apply `vpn`, and run `verify`. Disconnect the VPN, and run `verify` again.
- **Shows:** a real sign-in, and that the Kit sees whether the route to the host goes through
  a tunnel. On a Mac the Kit changes nothing in the network, so the safety timer does not
  run.
- **Time:** 30 minutes.
- **Way back:** undo `vpn`, and remove the connection in System Settings.
- **Stop when:** `verify` succeeds while the VPN is off, or `wskit` shows an address or the
  sign-in.

### 19. One planned cold start

- **Do:** Do "Test one cold start" in [After a power cut](after-power-cut.md): save
  everything, shut the Mac down, take the power away for a minute, and give it back. Unlock
  the disk and sign in. Then `wskit power verify`, `wskit doctor` and `W doctor`.
- **Shows:** which steps a person must do until the agents run again.
- **Time:** 30 minutes.
- **Way back:** the recovery key from step 0.
- **Stop when:** the password does not unlock the disk. Use the recovery key, and end the day.

### 20. Real power cuts

- **Do:** Make a new backup first. Close all programs. Pull the plug while the Mac runs and
  does nothing, wait a minute, and put it back. The Mac must start without the power button.
  Then remove one version with `mise uninstall`, start `wskit tools apply --apply`, and pull
  the plug while mise downloads. After the start, do what `wskit tools status` says. Finally,
  start `W machine-identity apply` with another name, approve it, and pull the plug at once.
- **Shows:** the start after a power failure, and an apply that a real power cut ends, for a
  part of an account and for a part of the machine.
- **Time:** 45 minutes.
- **Way back:** the commands that `wskit` names. Otherwise the backup, or erase the Mac.
- **Stop when:** macOS does not start, or a file is neither the old nor the new version. Do
  not pull the plug more often than these three times.

## Day 4: everything back, and once more in one go

### 21. Undo everything

- **Do:** Undo each part before the one that it needs: `vpn`, `ssh`, `firewall`, `mesh-vpn`,
  then the parts of each account, then `accounts`, `power`, `indexing`,
  `machine-identity`, and `baseline` last. Confirm the undo of `ssh` and `firewall` at the
  screen. Compare names, accounts, `pmset -g custom`, the firewall, `/private/etc/ssh` and
  the files of the account with your notes from before.
- **Shows:** the undo of all parts on a real Mac, and what stays.
- **Time:** 1 hour.
- **Way back:** erase the Mac. That is the next step anyway.
- **Stop when:** something is different and no page and no preview says that it stays. Save
  it before you erase the Mac.

### 22. The two commands of `wskit setup`, and the password question

TO-CHECK: this step describes two commands, one for the account and one for the machine.
Compare it with the finished program and with `docs/setup.md` before the test, and take this
paragraph out.

- **Do:** Erase the Mac with **Erase All Content and Settings**. Do steps 0 and 1 again. Then,
  in the administrator account, in a normal terminal and never inside an agent program:
  1. **The account:** run `wskit setup --apply`. It must apply only parts of the account, and
     name `sudo /opt/agent-workstation-kit/bin/wskit setup --apply` as a next command.
  2. **The password question:** run that command, and look at who asks. It must be the normal
     question of `sudo`, and the password must not show while you type.
  3. **A wrong password:** type a wrong one until `sudo` gives up. The parts of the account
     must stay in place, and no part of the machine may have changed. Look with
     `wskit doctor` and `W doctor`.
  4. **The machine:** run the command with `sudo` again, with the right password when it asks.
     It must show the preview of the first part of the machine.
  5. **The account again:** run `wskit setup --apply` once more. It must pass the finished
     parts of the account without a change.
- **Shows:** each command does its own side, and a wrong password does no harm.
- **Time:** 2 to 3 hours, most of it for steps 0 and 1.
- **Way back:** undo single parts, or erase the Mac.
- **Stop when:** a part of the machine changes without the right password or without its
  approval value, or the password appears in an output or a log.

### 23. The whole way to the end

- **Do:** Go on from step 22 only with the commands that setup prints, and do the steps of a
  person that it names. If you use separate accounts, start it in each account for the parts of
  that account. Press Ctrl-C once at a question, and go on with the same command. At the end
  run `wskit setup --apply` and `W setup --apply` once more. Nothing may change. Restart, and
  run `W doctor`, and `wskit doctor` in each account.
- **Shows:** a new Mac becomes a workstation with the published version and its pages alone.
- **Time:** 2 to 4 hours, with the downloads.
- **Way back:** undo single parts, or erase the Mac.
- **Stop when:** setup names no next step and a part is still open.

## Day 5: repairs

- Sort the findings: first what can lose data or shut somebody out, then what is wrong, then
  what is only unclear.
- Repair each one with a test that fails without the repair. A repaired part goes through its
  own step again, and through every step that relies on it.
- Correct the pages where the Mac showed something else.
- If a finding needs more than this day, name it in the known limits, and leave the part out
  of the setup of real Macs until it is repaired.

## Notes to write down

For each step: passed or not, the exact words of a failure, the time, and the version of
macOS and of `wskit`. Leave out passwords, keys, addresses, and the names of people and
machines. Then change the list "What no real Mac has shown yet" of the release: take out
what has passed.
