package accounts

import (
	"fmt"
	"strings"
)

const (
	dsclBin      = "/usr/bin/dscl"
	dsclCreate   = "-create"
	defaultShell = "/bin/zsh"
)

// BuildCreateAccountCommands returns the exact OS-native commands to create a
// local account without ever passing or prompting for a password (EPC-014 AC-1):
//   - macOS: uses /usr/bin/dscl to create the user with
//     AuthenticationAuthority ";DisabledUser;" and Password "*" (never invokes
//     sysadminctl -password or prompts on stdin).
//   - Linux: uses /usr/sbin/useradd (and /usr/bin/passwd -l when disabled).
func BuildCreateAccountCommands(osName, username string, disabledPassword bool, groups []string) ([][]string, error) {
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
		record := "/Users/" + username
		cmds := [][]string{
			{dsclBin, ".", dsclCreate, record},
			{dsclBin, ".", dsclCreate, record, "UserShell", defaultShell},
			{dsclBin, ".", dsclCreate, record, "NFSHomeDirectory", "/Users/" + username},
		}
		if disabledPassword {
			cmds = append(cmds,
				[]string{dsclBin, ".", dsclCreate, record, "AuthenticationAuthority", ";DisabledUser;"},
				[]string{dsclBin, ".", dsclCreate, record, "Password", "*"},
			)
		}
		for _, g := range groups {
			cmds = append(cmds, []string{"/usr/sbin/dseditgroup", "-o", "edit", "-a", username, "-t", "user", g})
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
