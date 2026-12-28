---
id: ADR-0008
title: Project folders leave the Mac search through the list Search Privacy
date: 2026-12-24
status: proposed
superseded_by: null
architecture_impact: Section 7b of the setup architecture no longer describes the first version of the indexing part.
---

[Previous decision](0007-health-check-reads-only.md) · [Documentation home](../README.md) · [Next decision](0009-a-person-installs-the-nomachine-server.md)

# ADR-0008: Project folders leave the Mac search through the list Search Privacy

## Context

Folders with projects change so often that the search of macOS (Spotlight)
keeps using processor time and memory for them. The plan for the `indexing`
part used a separate APFS volume and turned the search off for that volume. A
person cannot see that in System Settings, and it means moving all projects.

macOS has a list of folders that the search leaves out: System Settings,
Spotlight, Search Privacy. Apple documents this list for people. We found no
supported command that changes it.

| Way | Why it is or is not used |
|---|---|
| The list Search Privacy | Used. Works for one folder, needs no restart, and a person sees and undoes it in one place |
| Write the settings file behind the list | Not documented, can break the entries of a person, and needs more access rights for the terminal |
| `mdutil -i off` | Works for a whole volume only |
| A file `.metadata_never_index` in the folder | Reported not to work any more in a folder on current macOS |
| A folder name that ends in `.noindex` | Changes the path of every project |
| A separate APFS volume | Projects must move, and the change is not visible in System Settings |

## Decision

The first version uses the list Search Privacy and no separate volume. A person
adds and removes the entries. The kit does the rest:

- **Preview:** It names the exact folders to add. `mdutil -P` shows the real list,
  and only an administrator can read it.
- **Apply:** It records which folders the search left out before, and then hands the
  step over to a person. The run stays open as a hand-over until the folder is in
  the list. If the person adds the folder between the preview and the apply, the
  approval still holds.
  The apply checks the list only, and says so. The search forgets the files later.
- **Second apply:** It changes nothing when the folders are in the list.
- **Verify:** It compares the list and also asks the search itself. Files that the
  search still finds are a "no" without administrator rights. Finding no file proves
  nothing alone, because the account may not be allowed to see the files.
- **Undo:** It names every recorded folder that is in the list, deletes the record,
  and names the folders again. A person removes them, or keeps one that must stay out
  for another reason. The undo waits for none of them, because the kit cannot know
  for certain whose entry it is.

Smaller choices:

- An entry for a folder above a project folder counts as left out. It belongs to
  the person, so the undo does not ask for it.
- The home folder of an account and every folder directly below `/` are refused,
  because they hold more than projects.
- When the search is off for a volume, or a folder does not exist, there is nothing
  to do and the kit says so.
- When the disk with a folder is not connected, the undo ends and names the folder to
  look at. Otherwise nobody could undo the parts below it.
- When the disk is there and its list cannot be read, the apply, the check and the
  undo stop, and the record stays.
- A named folder can be a link. The record holds the real folder, and a link that
  leads somewhere else later is reported as a change.

The code for a separate volume stays in the repository without a connection to
`plan` and `apply`.

## Consequences

- One step needs a person at the screen, once for each Mac and once for its undo.
  A folder that holds all projects keeps this to one entry.
- The kit writes only its own record. It cannot lose an entry of a person.
- macOS still writes its history of file changes (FSEvents) for these folders. It
  can be turned off only for a whole volume.
- The kit reads the entry `Exclusions` in the output of `mdutil -P`. Apple does not
  document that name. If Apple changes the format or the name, or the output is cut
  off, the kit reports that the list cannot be read and changes nothing.
- A run on a real macOS must show that the list looks as expected, also when it is
  empty, and that the search forgets the files of an added folder.

## Sources

- [Apple: exclude files and folders from Spotlight searches](https://support.apple.com/guide/mac-help/mchl1bb43b84/mac)
- [Eclectic Light: which ways of excluding a folder still work](https://eclecticlight.co/2024/07/09/excluding-folders-and-files-from-time-machine-spotlight-and-icloud-drive/)
- The manual page `mdutil(1)` of macOS 27

## Architecture impact

Section 7b of the [setup architecture](../design/setup-architecture.md) describes
the separate volume as a later way, and names this decision for the first version.
