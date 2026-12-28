# Indexing unit: project folders stay out of the Mac search

[Documentation home](../README.md) · [macOS setup](../03-macos-setup.md) · [Decision 0008](../decisions/0008-mac-search-through-the-privacy-list.md)

Files in folders with projects change so often that the search of macOS
(Spotlight) keeps using processor time and memory for them. The `indexing` unit
(root scope, macOS only, depends on `baseline`) helps to leave these folders
out of the search.

macOS has a list for this: System Settings, Spotlight, Search Privacy. No
supported command changes it, so a person adds and removes the folders. The kit
names them, checks the list, and records which folders were left out before.

## What it changes

| | Changed by |
|---|---|
| The list Search Privacy | A person, in System Settings |
| `/private/var/db/agent-workstation-kit/indexing/search-privacy.json`, the record for the undo | The kit |

After that the search of macOS finds no file in these folders, also not in
Finder. Search tools of the terminal and of editors work as before.

macOS still keeps its own history of file changes (FSEvents) for these folders.
It can be turned off only for a whole volume, and the kit does not do that.

## Options

Name the folders once in the file for `--config`. Later commands remember them.
Replace `PATH` with the full path of the folder, as `pwd` prints it there. A path
cannot contain a comma.

```toml
[indexing]
project_folders = ["PATH"]
```

- One folder that holds all projects is best, because it needs one entry only. A
  named folder inside another one needs no entry of its own, and the preview says so.
- A name is taken as it is, also with a blank at its end. A line break or another
  control character is refused.
- A path can be a link. The kit records the real folder and checks that one. If the
  link leads somewhere else later, `status` and `verify` name the change, and another
  apply takes the new folder.
- A whole home folder and every folder directly below `/` are refused, because they
  hold more than projects.
- A folder that does not exist yet is named in the preview. Run the command again
  when it exists. If at least one other folder was there at the apply, `status` names
  the new one. If none was there, the kit recorded nothing, and `status` says "not
  applied".
- If the search is off for the whole volume, there is nothing to do and the kit
  says so.

## Commands

| Command | What it does |
|---|---|
| `wskit indexing apply` | Previews: shows each folder, the step in System Settings and the approval value |
| `wskit indexing verify` | Checks the list, and asks the search whether it still finds files |
| `wskit indexing status` | Says whether the unit is applied, and which folder is not in the list |
| `wskit indexing revert` | Previews the undo and names the folders that a person decides about |
| `wskit indexing explain` | Explains the unit. It needs no administrator |

Only an administrator can read the list. Without administrator rights the other
commands change nothing, exit with status 3, and print the command to run.

## Apply

An administrator first puts the program at the path below; see
[Install it for administrator steps](../runbooks/bootstrap-wskit.md#install-it-for-administrator-steps).
Apply the [baseline](baseline.md) before.

1. Preview. Replace `FILE` with the file that names the folders:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit indexing apply --config FILE
   ```

2. Approve. Replace `VALUE` with the approval value:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit indexing apply --apply --approve-plan VALUE
   ```

   The kit writes its record. If a folder is still in the search, the command
   ends with status 3, because the next step is yours.
3. Open System Settings, Spotlight, Search Privacy. Click +, and add the folders
   that stand after `add:` in the preview. The preview also names folders that need
   nothing, because they or a folder above them are in the list already. No restart is
   needed. Leave the entries that are there.
4. Check:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit indexing verify
   ```

The apply checks only that the folders are in the list, and it says so. It does not
ask the search. macOS can need a while to forget the files of a folder. Until then
`verify` says `deferred` and how many files the search still finds. Check again later.

A second apply changes nothing.

## Undo

1. Preview:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit indexing revert
   ```

   It names each folder of the record that is in the list, and says what to do with
   it. The kit cannot change the list, so it waits for none of them.
2. Approve:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit indexing revert --apply --approve-plan VALUE
   ```

   This removes the record of the kit, and names the folders once more.
3. Open System Settings, Spotlight, Search Privacy, and remove these folders. A
   folder that you want to keep out of the search for another reason stays in the
   list. Leave every other entry.

You can also do step 3 before step 2; the approval still holds. If somebody adds an
entry after the preview, the undo asks for another preview. If that happens while the
undo runs, it names only what the preview named, and the command that shows the list. The search then has
the folders again. macOS needs a while to read the files.

What the undo leaves:

- Every entry that a person does not remove.
- If the disk with a folder is not connected, its list cannot be read. The undo
  names the folder, so that a person can look at the list later.
- The empty folder of the record stays.

If the list of a connected disk cannot be read, the undo stops and says so. Nothing
is changed, and the record stays.

### Known limit: whose entry it is

The kit records whether the search left a folder out before the first apply. That
does not always say whose entry it is:

- Another disk can stand at the same place later, with an entry of its owner.
- You can want a folder out of the search for yourself, also after the kit asked for
  it.
- The search can have left a folder out through a folder above it. If somebody
  removed that entry and added this folder because the kit asked for it, the record
  still says "left out before".

So the kit removes no entry and does not guess. The undo names every one of these
folders, and you decide.

### Known limit: capital letters

- On a disk that ignores capital letters, the same folder written in two ways can give
  two records, and the undo can then name one entry twice with different advice.
- On such an external disk, an entry with other capital letters in the name of the
  disk is not recognised.

You change the list by hand and the kit deletes nothing there, so nothing is lost.

## After an interruption

Run `wskit indexing apply` as a preview. It says that the apply was interrupted,
and closes it with its own approval value. Then start again. The list in System
Settings is never part of an interruption, because the kit does not write it.

## Not proven yet

The automated tests use a made-up Mac. A run on a real macOS still has to show
that the list has the expected form, also when it is empty, that a terminal
without Full Disk Access can read it as administrator, and that the search forgets
the files of an added folder.
