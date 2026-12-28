package darwin

import (
	"errors"
	"io/fs"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// This file is the list of what macOS itself puts into a home folder when a program runs
// as an account that nobody signed in with. No template of a new home has these names.
//
// Each name is from a home on macOS 26.5.2, 25 December 2026. The kit had made these
// accounts, and nobody had signed in with them. A name that is not here counts as a file of
// a person, and then the account and its home stay. So does a settings file with one other
// key or value.

const (
	homeDesktop    = "Desktop"
	homeDocuments  = "Documents"
	homeDownloads  = "Downloads"
	homeLibrary    = "Library/"
	homeContainers = homeLibrary + "Containers/"
	containerData  = "/Data"
	textEncoding   = ".CFUserTextEncoding"
)

// machineID is the number of the Mac in the names of its own files.
const machineID = `[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}`

var (
	machineFolder = regexp.MustCompile(`^Library/Keychains/` + machineID + `$`)
	// keychain-2.db is not the login keychain. That one comes with a first sign-in, and it
	// is not in this list. This file is known by its name only: it is a database of macOS that
	// the kit does not read. Entries that a program saved as the account can be in it.
	machineFile = regexp.MustCompile(`^Library/Keychains/` + machineID + `/keychain-2\.db(-shm|-wal)?$`)
	// These hold the forms of dates and numbers, the input sources that a person chose, and
	// which settings macOS took over.
	inputByHost   = regexp.MustCompile(`^Library/Preferences/ByHost/com\.apple\.HIToolbox\.` + machineID + `\.plist$`)
	managedByHost = regexp.MustCompile(`^Library/Preferences/ByHost/com\.apple\.ManagedClient\.` + machineID + `\.plist$`)
)

// systemFolders are the folders of macOS below a home.
func systemFolders() []string {
	return []string{
		homeLibrary + "Application Scripts", homeLibrary + "Caches/com.apple.containermanagerd", homeLibrary + "ContainerManager",
		homeLibrary + "Containers", homeLibrary + "Keychains", homeLibrary + "Mail",
		homeLibrary + "Preferences/ByHost", homeLibrary + "Preferences/com.apple.LaunchServices",
	}
}

// seenSettings are all keys and values that macOS wrote into the settings file name of six
// homes, or nil for a file that it did not write. With one key more or another value, such
// as an input source or a shortcut that a person chose, the file is from a person.
func seenSettings(name string) map[string]any {
	switch {
	case name == homeLibrary+"Preferences/com.apple.HIToolbox.plist", inputByHost.MatchString(name):
		roman := map[string]any{"smRoman": int64(0)}
		return map[string]any{"AppleDateResID": roman, "AppleNumberResID": roman, "AppleTimeResID": roman}
	case managedByHost.MatchString(name):
		return map[string]any{"MigratedShareKitPayloads": true}
	case name == homeLibrary+"Preferences/com.apple.universalaccess.plist":
		// Shortcuts of the accessibility settings.
		shortcut := func(number, modifier int64, on bool) any {
			return map[string]any{wordEnabled: on, "key": int64(49), "modifier": modifier, "sybmolichotkey": number} // the spelling of macOS
		}
		const command, commandOption = 1 << 20, 1<<20 | 1<<19
		return map[string]any{"UserAssignableHotKeys": []any{
			shortcut(60, command, false), shortcut(64, command, true), shortcut(61, commandOption, false), shortcut(65, commandOption, true),
		}}
	}
	return nil
}

// createhomedir puts the settings of two templates into one file and adds the language and
// region of the Mac. So the file is like no template. Beside it macOS notes which program
// set the region. On macOS 26.5.2 the two were in each of the six homes:
//
//	.GlobalPreferences.plist    AppleAntiAliasingThreshold 4, AppleMiniaturizeOnDoubleClick false, AppleLocale en_US
//	.GlobalPreferences_m.plist  AppleLocale en_US, Sig_AppleLocale DirectoryTools(2571): 2026-12-25 09:04:17 (EST)
const (
	globalSettings = homeLibrary + "Preferences/.GlobalPreferences.plist"
	regionNote     = homeLibrary + "Preferences/.GlobalPreferences_m.plist"
	regionKey      = "AppleLocale"
	regionSetBy    = "Sig_AppleLocale"
)

var (
	regionForm = regexp.MustCompile(`^[a-z]{2,3}(-[A-Z][a-z]{3})?_([A-Z]{2}|[0-9]{3})$`)
	// setByMacOS is the whole note of createhomedir, as macOS 26.5.2 wrote it in English. A
	// person sets the region with another program. After any other text, also a date in another
	// form, the account stays.
	setByMacOS = regexp.MustCompile(`^DirectoryTools\([0-9]{1,10}\): [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} \([A-Z]{0,5}([+-][0-9:]{1,6})?\)$`)
)

// SettingsOfSystem knows the settings files that macOS wrote, by each key and value in them.
// One key more, another value, or a file that is no list with keys is from a person. So is a
// file in the text form: macOS writes these files in the binary form, and a text can hold
// more than its keys and values, such as a comment or the same key twice. Some templates are
// texts.
func (accountSystem) SettingsOfSystem(name string, read func(name string) ([]byte, error), templates func() ([][]byte, error)) (bool, error) {
	if seen := seenSettings(name); seen != nil {
		data, err := read(name)
		if err != nil {
			return false, err
		}
		settings, err := parseBinaryPlist(data)
		return err == nil && reflect.DeepEqual(settings, seen), nil
	}
	if name != globalSettings && name != regionNote {
		return false, nil
	}
	note, err := read(regionNote)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	region, ours := regionOfSystem(note)
	if name == regionNote {
		return ours, nil
	}
	data, err := read(name)
	if err != nil {
		return false, err
	}
	settings, err := parseBinaryPlist(data)
	if err != nil {
		return false, nil //nolint:nilerr // a file that macOS did not write like this
	}
	origins, err := templates()
	if err != nil {
		return false, err
	}
	var known []map[string]any
	for _, origin := range origins {
		if one, err := parsePlist(origin); err == nil {
			known = append(known, one)
		}
	}
	for key, value := range settings {
		if key == regionKey && ours && value == region {
			continue
		}
		if !slices.ContainsFunc(known, func(one map[string]any) bool {
			want, there := one[key]
			return there && reflect.DeepEqual(want, value)
		}) {
			return false, nil
		}
	}
	return true, nil
}

// regionOfSystem returns the region in a note that createhomedir wrote and nobody changed.
func regionOfSystem(note []byte) (region any, ours bool) {
	settings, err := parseBinaryPlist(note)
	if err != nil || len(settings) != 2 {
		return nil, false
	}
	value, isText := settings[regionKey].(string)
	by, isNote := settings[regionSetBy].(string)
	return value, isText && isNote && regionForm.MatchString(value) && setByMacOS.MatchString(by)
}

// containers are the programs of macOS that got a folder of their own.
func containers() []string {
	return []string{"com.apple.ImageIO.imageimporter", "com.apple.PDFKit.PDFImporter"}
}

// containerFolders are the names in the folder Data of a container. They are folders, or
// links that lead back to the home.
func containerFolders() []string {
	return []string{
		homeDesktop, homeDocuments, homeDownloads, "Library", "Movies", "Music", "Pictures", "SystemData", "tmp",
		"Library/Application Scripts", "Library/Application Support", "Library/Application Support/AddressBook",
		"Library/Application Support/SyncServices", "Library/Application Support/iCloud", "Library/Audio", "Library/Caches",
		"Library/Calendars", "Library/ColorPickers", "Library/ColorSync", "Library/Colors", "Library/Components", //nolint:misspell // the name on a Mac
		"Library/Compositions", "Library/Dictionaries", "Library/Favorites", "Library/Filters", "Library/FontCollections", //nolint:misspell // as above
		"Library/Fonts", "Library/Images", "Library/Images/People", "Library/Input Methods", "Library/KeyBindings",
		"Library/Keyboard Layouts", "Library/Keychains", "Library/Logs", "Library/Mail", "Library/PDF Services",
		"Library/Preferences", "Library/QuickLook", "Library/Saved Application State", "Library/Sounds", "Library/Spelling",
	}
}

// containerFiles are the files in the folder Data of a container. They are known by their
// names only, as is the list that macOS keeps about the container itself. They hold settings
// of that program of macOS.
func containerFiles() []string {
	return []string{textEncoding, "Library/Preferences/com.apple.security.plist", "Library/Preferences/com.apple.security_common.plist"}
}

// MadeBySystem reports a name of that list. kind is the type of the file.
func (accountSystem) MadeBySystem(name string, kind fs.FileMode) bool {
	folder, link := kind.IsDir(), kind&fs.ModeSymlink != 0
	switch {
	case folder && (slices.Contains(systemFolders(), name) || machineFolder.MatchString(name)):
		return true
	case kind.IsRegular() && machineFile.MatchString(name):
		return true
	}
	for _, program := range containers() {
		own := homeContainers + program
		if folder && (name == own || name == own+containerData || name == homeLibrary+"Application Scripts/"+program) {
			return true
		}
		if kind.IsRegular() && name == own+"/.com.apple.containermanagerd.metadata.plist" {
			return true
		}
		inside, ok := strings.CutPrefix(name, own+containerData+"/")
		if !ok {
			continue
		}
		return ((folder || link) && (slices.Contains(containerFolders(), inside) || inside == path.Join("Library/Application Scripts", program))) ||
			((kind.IsRegular() || link) && slices.Contains(containerFiles(), inside))
	}
	return false
}

// Closed are folders that macOS keeps closed to a terminal without full disk access. On
// macOS 26.5.2 it answered "Operation not permitted" for each, also to root over SSH.
func (accountSystem) Closed() []string {
	return []string{homeDesktop, homeDocuments, homeDownloads}
}

// KeptRunning knows the one program that macOS 26.5.2 ran as an account of the kit while
// nobody was signed in.
func (accountSystem) KeptRunning(program string) bool { return program == "/usr/sbin/distnoted" }
