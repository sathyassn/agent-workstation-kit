# Accounts: who works on the machine

[Documentation home](README.md) · [Accounts and access](04-accounts-and-access.md)

The part `accounts` (`EPC-014`) checks the accounts that the agents and the people use. An
administrator runs it. It needs the [baseline](units/baseline.md).

In this version `wskit` makes and changes no login, home folder, group or membership, and on
Ubuntu no rule for polkit, also not in an undo or after an interruption. An administrator sets
them up by hand, as [Set up the accounts by hand](#set-up-the-accounts-by-hand) says. The part
reads them, and what it cannot establish stops its preview. The apply writes only the record of
`wskit`. Then the parts that need the accounts go on, for example `agentctl`, `workloads`,
`ssh`, `shell` and `git-identity`.

It works only with separate accounts (`topology = "separate"`). On a machine with one
account for everything it does nothing and says so.

## What the part checks

| What | On Ubuntu | On a Mac |
|---|---|---|
| Account of the agents | It is there | The same |
| Accounts of the people | They are there | The same |
| Groups `AGENT-operators` and `AGENT-viewers` | They are there, with exactly the members of the options | The same |
| Home folders of all these accounts, of the administrator and of each login with only a role in a group | They belong to their account, and only the owner can open them (`0700`). No other login has the same number | The same, and no entry of an access list lets somebody else in |
| Rule for polkit | When polkit is installed (its program or its service file): the folder `/etc/polkit-1/rules.d` is there, and in it `10-wskit-agent.rules` with exactly the text below | None |

- **Operators** can run every command as the agent account, but not as an
  administrator. **Viewers** only watch its sessions. The part `agentctl` uses both
  groups.
- **Members** count as the system counts them: those on the list of the group, on both
  systems also each login that has the group as its main group, and on a Mac also each login
  in a group inside of it. One member more than the options name stops the preview, and the
  preview names the login. When the system does not say for every login whether it is in
  the group, the preview stops too.
- **Access lists on a Mac:** a home folder can have an access list beside its rights, and an
  entry there can let another login in, also with `0700`. `wskit` does not interpret entries.
  Only an empty list, or exactly the one usual entry `group:everyone deny delete` alone,
  passes. Every other entry stops the preview, which names the home folder and shows the
  entry. When macOS does not show the list, the preview stops.
- **agentctl** gives its rights through sudo to everybody in the two groups. Before it writes
  its rule, it compares both groups with the options that the last apply of `accounts` kept,
  with the same check. A login too many, a wanted login that is not in the group, or no kept
  options stop its preview. `agentctl verify` and `agentctl status` make the same comparison
  later: a login too many fails them, with its name.
- **The rule for polkit** refuses changes of the network, services, packages, accounts,
  disks, power and time to the agent account. Other accounts keep the rules of the system.
  The rule holds the name of a login, and that name can go to another login between a look
  and a write, so `wskit` writes it no longer.
- **Administrator rights:** the administrator must be there already. An agent account that
  has administrator rights through one of its groups blocks the preview. The main group of an
  account counts like its other groups.
- **Passwords:** the part never sets, asks for or stores one.

## Options

```toml
topology = "separate"

[accounts]
setup = "admin-01"
agent = "agent-01"
people = ["alice", "bob"]
operators = ["alice"]
viewers = ["bob"]
```

| Option | Meaning | Without it |
|---|---|---|
| `setup` | The account that sets the machine up | See `admin` |
| `admin` | The administrator | The account in `setup`. Without both, the command ends with status 2 |
| `agent` | The account of the agents, with at most 22 characters | `agent` |
| `people` | The named people | The account in `setup` |
| `operators` | Who may work as the agent account | All `people` who are not viewers |
| `viewers` | Who may only watch | Nobody |

The part remembers the options of the last apply. The next commands need no file.

## Set up the accounts by hand

An administrator does these steps before the apply. `AGENT` stands for the name in `agent`.

1. Before you make any account, look at the place where its home folder would be: the folder
   with the name of the login in `/home` on Ubuntu, or in `/Users` on a Mac. If a folder is
   there, it is somebody's. `ls -ldn` on that folder shows its owner number; look at what is
   in it too. Decide about it first, because a new account with that
   name would get the folder and its files. The preview stops for such a folder as well.
2. Make the account of the agents, as a standard account without administrator rights. On a
   Mac, open System Settings, Users & Groups, and add a user. On Ubuntu, open Settings, Users,
   and add a user. Without a desktop, an administrator makes it with the tools of Ubuntu.
3. Make an account in the same way for each name in `people`, and for each name in
   `operators` or `viewers`, that has none yet.
4. On Ubuntu, give each of these accounts the shell zsh, as its login shell. An account that
   `adduser` makes gets bash, and the part `shell` sets up only zsh. Settings, Users has no
   field for the shell, so an administrator sets it with the tools of Ubuntu, for example
   `chsh`. On a Mac, zsh is the shell of a new account already.
5. Make the groups `AGENT-operators` and `AGENT-viewers`. On a Mac, add each group in System
   Settings, Users & Groups. Ubuntu has no settings page for groups, so an administrator makes
   them with the tools of Ubuntu.
6. Add each name in `operators` to `AGENT-operators`, and each name in `viewers` to
   `AGENT-viewers`. Without `operators`, every name in `people` that is not a viewer goes into
   `AGENT-operators`. Nobody else may be in the two groups, also not through the main group or,
   on a Mac, through a group inside of them.
7. Set the rights of each of these home folders, also the one of the administrator and of each
   login that has only a role in `operators` or `viewers`, so that only its owner can open it
   (`0700`). On a Mac, the Finder shows them under Get Info, Sharing & Permissions.
   `ls -led ~NAME` shows the access list of the home folder of the login NAME. Leave it empty, or with only the
   usual entry `group:everyone deny delete`; take out every other one. Each of these logins
   has a number of its own: `id -u NAME` shows it. When another login has the same number, it
   owns the same files, and the preview stops and names both.
8. On Ubuntu with polkit, put the rule below in place as
   `/etc/polkit-1/rules.d/10-wskit-agent.rules`, with `AGENT` replaced by the name of the
   account of the agents. The file belongs to `root`, nobody else may write it, and others
   may read it (`0644`). The same holds for each folder above it: `/`, `/etc`,
   `/etc/polkit-1` and `/etc/polkit-1/rules.d` belong to `root`, nobody else may write them,
   and none of them is a link. The preview stops for another owner, for rights that let
   others write, and for a link, of the file or of one of these folders. `wskit` asks polkit
   itself whether it is installed, by its program or its service file. When polkit is
   installed and `/etc/polkit-1/rules.d` is missing or not a folder, the preview stops and
   names the folder.
9. Run the preview of the part again. When everything is there, it is not blocked.

The rule for polkit:

```javascript
// An administrator puts this file in place by hand. wskit only checks it.
//
// The account AGENT cannot change the network, DNS, services, packages, accounts,
// disks, power or time through polkit. All other accounts keep the rules of the system.
polkit.addRule(function (action, subject) {
  if (subject.user !== "AGENT") {
    return polkit.Result.NOT_HANDLED;
  }
  var denied = [
    "org.freedesktop.NetworkManager.",
    "org.freedesktop.network1.",
    "org.freedesktop.resolve1.",
    "org.freedesktop.systemd1.",
    "org.freedesktop.packagekit.",
    "io.snapcraft.",
    "org.freedesktop.accounts.",
    "org.freedesktop.udisks2.",
    "org.freedesktop.login1.",
    "org.freedesktop.timedate1."
  ];
  for (var i = 0; i < denied.length; i++) {
    if (action.id.indexOf(denied[i]) === 0) {
      return polkit.Result.NO;
    }
  }
  return polkit.Result.NOT_HANDLED;
});
```

The file must hold exactly this text, byte for byte, with one line end after the last line.
`wskit` reads no comment and no line of it: one more line, one more space or another comment
stops the preview. The texts that earlier versions of `wskit` wrote pass too, also byte for
byte. They differ only in the first line, which is
`// Written by wskit (accounts). The undo of accounts removes it.` or
`// wskit wrote this file. An undo leaves it.`. Remove the file only together with the account
of the agents.

Limit of this version: when an earlier version of `wskit` wrote the file and somebody changed
it by hand later, `accounts status` can still name the file as changed, beside the reason why
the preview stops.

## Apply

The first command shows the change and an approval value. The second one makes the
change. Replace `VALUE` with the approval value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit accounts apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit accounts apply --apply --approve-plan VALUE
```

When an account, a group, a membership, a home folder or its rights are missing or different,
the preview is blocked with one list. The list says in words what is missing, and that an
administrator sets it up in the settings of the system, as this page says. It shows no command
that changes anything. Do the steps above and run the preview again.

When everything is there, the apply writes only the record of `wskit`. It asks for an approval
value also then.

The preview also stops with a reason in these cases:

- The administrator is missing or is not an administrator, or the agent account has a group
  that leads to administrator rights.
- The home folder of an account belongs to somebody else, for example to `root`: with `0700`,
  the account could not open its own files any more. The preview names both accounts.
- An account is missing, but a folder stands where its home folder would be: a folder with
  the name of the login in `/home` on Ubuntu or in `/Users` on a Mac. This holds for every name of the options: the administrator,
  the agent account, the people and the logins that have only a role in a group. The preview
  names the owner of the folder by its number, and the account with that number if there is
  one. Look first whose home folder it is. Use it
  again for a new account, or remove it, only after you checked its owner number and what is
  in it.
- On Ubuntu, the account of the agents gets a new name while the account that the rule for
  polkit names is still there.
- On a Mac, an earlier version of `wskit` could leave a new login after an interruption. While
  macOS does not show that the sign-in of such a login is off or that a person gave it a
  password, the preview stops. It shows one command that only reads, to look at the sign-in:
  `dscl . -read` with the record of that login and the attribute `AuthenticationAuthority`.
  The preview writes the command out with the name of the login.

## Verify and status

`accounts verify`, `accounts status` and the check at the end of an apply look again at
everything that the preview looks at, with the options of the last apply. A person can change
an account, a group or a home folder at any time. When something is missing or different, or
the preview would stop for another reason, `verify` fails and `status` names it, with the same
check and the same sentences as the preview.

Limit of this version: when an apply was cut off before its check, `accounts status` can still
say that the part is applied. It does not say "The last apply did not finish", because the
record of the part does not show whether the check ran. While an apply runs, `status` does not
say "pending" either. Read `status` only after an apply has ended with its check. After an
interruption, run the same apply command again, as [After an interruption](#after-an-interruption)
says, and then `accounts verify`.

## What the check cannot tell

- **Who has a name:** the part looks at accounts and groups by their names. It cannot tell
  whether the account with a name is the one that a person meant.
- **Passwords and sign-in:** it does not check whether an account has a password or whether
  somebody can sign in with it.
- **The shell:** it does not check which shell an account has. On Ubuntu, an account that
  `adduser` makes gets the shell bash, and the part `shell` sets up only zsh. Step 4 of
  [Set up the accounts by hand](#set-up-the-accounts-by-hand) says how to give it zsh.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit accounts revert
sudo /opt/agent-workstation-kit/bin/wskit accounts revert --apply --approve-plan VALUE
```

- The undo writes to no account, home folder, group or membership. Every account, group and
  membership stays, and every home folder keeps its rights.
- The rule for polkit stays. When an earlier version of `wskit` wrote it, the preview of the
  undo names it. An administrator removes it by hand, together with the account of the agents.
- An earlier version of `wskit` made accounts. Each account that it made stays after an undo
  of its apply too. `accounts status` names each account that an undo left, and a folder that
  stands where the home folder of such an account was after the account is gone. The list is
  in the file `kept-accounts` in `/var/lib/agent-workstation-kit/`, on a Mac in
  `/private/var/db/agent-workstation-kit/`.

A person decides about each account that stays. This list has names only. Another
administrator can have made a new login with the same name, and it can have the same number
and home folder too. If you do not know for certain that a login is the one that wskit made,
leave it alone. When you know it, look into its home folder and save what somebody needs.
Only then remove the account where the system manages accounts:

- **Mac:** System Settings, Users & Groups.
- **Ubuntu:** the list of users in Settings, Users. Without a desktop, an administrator
  removes the account with the tools of Ubuntu.

## After an interruption

Run the same command again. It says what to do and puts back what the interrupted run
changed. Until then, other parts for administrators wait.

The way back writes to no account, home folder, group or membership, and not to the rule for
polkit. That holds also for a run of an earlier version of `wskit` that made accounts: each
such account stays, and the command names it. Approve it: `wskit` puts back everything else
and closes the run. When something stays, the command ends with status 1 and names it. Other
parts for administrators work again.

The run stays open when a later step of the way back fails. The command then ends with status
4 and names that step.

## Sources

- [polkit](https://www.freedesktop.org/software/polkit/docs/latest/polkit.8.html)
- [adduser](https://manpages.ubuntu.com/manpages/noble/en/man8/adduser.8.html)
- `man ls` and `man chmod` on a Mac, for access lists
