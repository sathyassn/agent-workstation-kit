package accounts

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	dsclBin             = "/usr/bin/dscl"
	dseditgroupBin      = "/usr/sbin/dseditgroup"
	dseditgroupEdit     = "edit"
	dseditgroupUser     = "user"
	createHomeDirBin    = "/usr/sbin/createhomedir"
	dsclCreate          = "-create"
	dsclDelete          = "-delete"
	defaultShell        = "/bin/zsh"
	defaultMacOSUID     = 550
	defaultMacOSStaffID = "20"
)

// BuildCreateAccountCommands returns the exact OS-native commands to create a
// local account without ever passing or prompting for a password (EPC-014 AC-1).
func BuildCreateAccountCommands(osName, username string, disabledPassword bool, groups []string) ([][]string, error) {
	return BuildCreateAccountCommandsWithUID(osName, username, disabledPassword, groups, defaultMacOSUID)
}

// BuildCreateAccountCommandsWithUID builds the OS-native account creation
// command sequence using macUID (>= 501) on macOS:
//   - macOS: creates /Users/<name>, disables AuthenticationAuthority and
//     Password BEFORE finalising UniqueID/PrimaryGroupID/home so a partial
//     failure never leaves an open passwordless account, then sets UniqueID,
//     PrimaryGroupID (staff=20), RealName, UserShell, NFSHomeDirectory, runs
//     createhomedir, and adds groups via dseditgroup (never invokes
//     sysadminctl -password or prompts on stdin).
//   - Linux: uses /usr/sbin/useradd (and /usr/bin/passwd -l when disabled).
func BuildCreateAccountCommandsWithUID(osName, username string, disabledPassword bool, groups []string, macUID int) ([][]string, error) {
	if err := validateUsername(ConfigKeyWorking, username); err != nil {
		return nil, err
	}
	for _, g := range groups {
		if !groupNamePattern.MatchString(g) {
			return nil, &ValidationError{Field: ConfigKeyGroups, Message: fmt.Sprintf("invalid group name %q", g)}
		}
	}

	switch osName {
	case OSMacOS:
		if macUID < 501 {
			return nil, &ValidationError{Field: ConfigKeyWorking, Message: fmt.Sprintf("macOS UniqueID %d must be >= 501", macUID)}
		}
		record := "/Users/" + username
		cmds := [][]string{
			{dsclBin, ".", dsclCreate, record},
		}
		// Disable password BEFORE setting UniqueID/PrimaryGroupID/home so a
		// partial failure can never expose a loginable passwordless account.
		if disabledPassword {
			cmds = append(cmds,
				[]string{dsclBin, ".", dsclCreate, record, "AuthenticationAuthority", ";DisabledUser;"},
				[]string{dsclBin, ".", dsclCreate, record, "Password", "*"},
			)
		}
		cmds = append(cmds,
			[]string{dsclBin, ".", dsclCreate, record, "UniqueID", strconv.Itoa(macUID)},
			[]string{dsclBin, ".", dsclCreate, record, "PrimaryGroupID", defaultMacOSStaffID},
			[]string{dsclBin, ".", dsclCreate, record, "RealName", username},
			[]string{dsclBin, ".", dsclCreate, record, "UserShell", defaultShell},
			[]string{dsclBin, ".", dsclCreate, record, "NFSHomeDirectory", "/Users/" + username},
			[]string{createHomeDirBin, "-c", "-u", username},
		)
		for _, g := range groups {
			cmds = append(cmds, []string{dseditgroupBin, "-o", dseditgroupEdit, "-a", username, "-t", dseditgroupUser, g})
		}
		return cmds, nil

	case OSLinux:
		add := []string{"/usr/sbin/useradd", "--create-home", "--shell", defaultShell}
		if len(groups) > 0 {
			add = append(add, "--groups", strings.Join(groups, ","))
		}
		add = append(add, username)
		cmds := [][]string{add}
		if disabledPassword {
			cmds = append(cmds, []string{"/usr/bin/passwd", "-l", username})
		}
		return cmds, nil

	default:
		return nil, &ValidationError{Field: ConfigKeyTopology, Message: fmt.Sprintf("unsupported os %q", osName)}
	}
}

// BuildEnsureGroupsCommands returns the OS-native commands to add username to groups.
func BuildEnsureGroupsCommands(osName, username string, groups []string) ([][]string, error) {
	if err := validateUsername(ConfigKeyWorking, username); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}
	for _, g := range groups {
		if !groupNamePattern.MatchString(g) {
			return nil, &ValidationError{Field: ConfigKeyGroups, Message: fmt.Sprintf("invalid group name %q", g)}
		}
	}
	switch osName {
	case OSMacOS:
		cmds := make([][]string, 0, len(groups))
		for _, g := range groups {
			cmds = append(cmds, []string{dseditgroupBin, "-o", dseditgroupEdit, "-a", username, "-t", dseditgroupUser, g})
		}
		return cmds, nil
	case OSLinux:
		return [][]string{{"/usr/sbin/usermod", "-aG", strings.Join(groups, ","), username}}, nil
	default:
		return nil, &ValidationError{Field: ConfigKeyTopology, Message: fmt.Sprintf("unsupported os %q", osName)}
	}
}

// BuildRemoveGroupsCommands returns the OS-native commands to remove username from groups.
func BuildRemoveGroupsCommands(osName, username string, groups []string) ([][]string, error) {
	if err := validateUsername(ConfigKeyWorking, username); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}
	for _, g := range groups {
		if !groupNamePattern.MatchString(g) {
			return nil, &ValidationError{Field: ConfigKeyGroups, Message: fmt.Sprintf("invalid group name %q", g)}
		}
	}
	switch osName {
	case OSMacOS:
		cmds := make([][]string, 0, len(groups))
		for _, g := range groups {
			cmds = append(cmds, []string{dseditgroupBin, "-o", dseditgroupEdit, "-d", username, "-t", dseditgroupUser, g})
		}
		return cmds, nil
	case OSLinux:
		cmds := make([][]string, 0, len(groups))
		for _, g := range groups {
			cmds = append(cmds, []string{"/usr/bin/gpasswd", "-d", username, g})
		}
		return cmds, nil
	default:
		return nil, &ValidationError{Field: ConfigKeyTopology, Message: fmt.Sprintf("unsupported os %q", osName)}
	}
}

// BuildDeleteAccountCommands returns the OS-native commands to delete username
// (or clean up a partial macOS dscl record on creation failure).
func BuildDeleteAccountCommands(osName, username string) ([][]string, error) {
	if err := validateUsername(ConfigKeyWorking, username); err != nil {
		return nil, err
	}
	switch osName {
	case OSMacOS:
		return [][]string{{dsclBin, ".", dsclDelete, "/Users/" + username}}, nil
	case OSLinux:
		return [][]string{{"/usr/sbin/userdel", "-r", username}}, nil
	default:
		return nil, &ValidationError{Field: ConfigKeyTopology, Message: fmt.Sprintf("unsupported os %q", osName)}
	}
}
