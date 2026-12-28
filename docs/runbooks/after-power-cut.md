# After a power cut: bring a Mac that runs agents back

[Documentation home](../README.md) · [Power unit](../units/power.md) · [Remote Mac](remote-mac.md)

Use this for a Mac that stands in one place, has disk encryption (FileVault)
on, and runs agents in a signed-in desktop.

**A person must unlock the disk and sign in after each power cut.** The kit
cannot do this. With FileVault on, macOS turns automatic sign-in off, and the
data volume stays locked until a named person unlocks it. Until then no agent,
no Orca, no browser and no mesh VPN runs.

## Before the first power cut

1. Run the check. It changes nothing:

   ```bash
   wskit power comeback --config CONFIG.toml
   ```

   Only an administrator can read who may unlock the disk. For that answer, a
   person runs the staged binary:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit power comeback --config CONFIG.toml
   ```

2. Close every answer that is `NO` or `NOT KNOWN`:

   | Fact | How a person closes it |
   |---|---|
   | The Mac starts by itself after a power failure | Apply the [power unit](../units/power.md), or use System Settings, Energy |
   | Disk encryption is on | System Settings, Privacy & Security, FileVault |
   | A named person can unlock the disk | Add that person in the FileVault settings, and name them under `accounts.people` in the configuration |
   | Remote Login is on | System Settings, General, Sharing; allow named people only |
   | A person confirmed one cold start | Do the test in the next section |

3. Keep the FileVault recovery key in the approved vault, outside this Mac.

## Test one cold start

Do this once with a person at the Mac, before anyone relies on it:

1. Stop the agents and save all work.
2. Shut the Mac down, disconnect the power, wait a minute and connect it again.
3. Follow "The order after a power cut" below to the end.
4. Write the date into the configuration. Only a person does this, and only
   after a test that worked:

   ```toml
   [power]
   cold_start_confirmed = "2026-01-31"
   ```

`wskit` reads this date and never writes it. Test again after a macOS upgrade,
because an upgrade can change how the Mac starts.

## The order after a power cut

1. **Power returns.** The Mac starts by itself when that setting is on. When it
   does not start, a person presses the power button.
2. **A named person unlocks the disk.** There are two ways:
   - At the Mac: choose a named account on the start screen and type its
     password.
   - Over SSH, from a computer on the same local network. Apple supports this
     on a Mac with Apple silicon and macOS 26 or later, when Remote Login is on
     and the network is reachable before the unlock. The mesh VPN does not run
     yet, so its address does not work. Log in with the password of an account
     that may unlock the disk. The connection closes when the disk is unlocked,
     and macOS then finishes its start. This does not open a desktop.
3. **A person signs in to the agent desktop**, at the Mac or through Screen
   Sharing. If somebody unlocked the disk at the Mac with a named account, that
   account may now be signed in; sign in to the agent account as well.
4. **Check that the agents can work:**
   - Orca, the browser and the container program run in the agent desktop.
   - The mesh VPN shows this Mac as connected.
   - `wskit power verify` ends with `verified`.
5. **Start the agents again**, and look first at the work that the power cut
   interrupted.

## When it does not work

| What you see | What to do |
|---|---|
| The Mac stays off | Press the power button. Then run `wskit power verify` and look at the start setting. |
| SSH does not answer before the unlock | Go to the Mac. The network may need a sign-in, or this Mac or macOS version cannot unlock over SSH. |
| Nobody can unlock the disk | Use the recovery key from the vault, at the Mac. |
| The agent account does not appear in the list | The kit creates an agent account on macOS without a usable password, and such an account cannot sign in. See [the accounts unit](../accounts.md). A person decides whether the account gets a password. |

## Sources

- [Intro to FileVault](https://support.apple.com/guide/deployment/intro-to-filevault-dep82064ec40/web)
- [Managing FileVault in macOS](https://support.apple.com/guide/security/managing-filevault-sec8447f5049/web)
- [Change Energy settings on a Mac desktop computer](https://support.apple.com/guide/mac-help/change-energy-settings-mchlp1168/mac)
- The manual page `apple_ssh_and_filevault` on macOS 26 or later
