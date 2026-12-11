package accounts

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys for the accounts unit.
const (
	ConfigKeyTopology contract.ConfigKey = "accounts.topology"
	ConfigKeyWorking  contract.ConfigKey = "accounts.working"
	ConfigKeyAdmin    contract.ConfigKey = "accounts.admin"
	ConfigKeySignIn   contract.ConfigKey = "accounts.signin"
	ConfigKeyGroups   contract.ConfigKey = "accounts.groups"
)

// Platform names, state paths, and manifest filenames.
const (
	OSLinux = "linux"
	OSMacOS = "macos"

	DefaultStateDir   = "/var/lib/agent-workstation-kit"
	DefaultArchiveDir = "/var/backups/agent-workstation-kit/homes"
	ManifestFilename  = "accounts-state.json"
)

// Topology selects whether the workstation uses a separate working account
// plus an admin account, or a single account (EPC-014 AC-6).
type Topology string

// Supported account topologies.
const (
	TopologySeparate Topology = "separate"
	TopologySingle   Topology = "single"
)

// Valid reports whether t is a supported Topology.
func (t Topology) Valid() bool {
	return t == TopologySeparate || t == TopologySingle
}

var (
	usernamePattern  = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	groupNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

const rootAccountName = "root"

func isReservedUser(name string) bool {
	switch name {
	case rootAccountName, "daemon", "nobody", "bin", "sys":
		return true
	default:
		return false
	}
}

func isPrivilegedGroup(name string) bool {
	switch name {
	case rootAccountName, "sudo", "wheel", "admin", "docker", "lxd", "libvirt", "kvm", "disk", "shadow", "adm", "podman", "incus":
		return true
	default:
		return false
	}
}

// Config holds the validated accounts unit configuration.
type Config struct {
	Topology      Topology
	WorkingUser   string
	AdminUser     string
	SignInAccount string
	ExtraGroups   []string
}

// ParseConfig validates account topology, usernames, sign-in account, and groups.
func ParseConfig(cfg map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	topo := TopologySeparate
	var nonDefaults []contract.ConfigKey
	if rawTopo, ok := cfg[ConfigKeyTopology]; ok {
		trimmed := Topology(strings.TrimSpace(rawTopo))
		if !trimmed.Valid() {
			return Config{}, nil, &ValidationError{
				Field:   ConfigKeyTopology,
				Message: fmt.Sprintf("invalid topology %q (want %q or %q)", rawTopo, TopologySeparate, TopologySingle),
			}
		}
		topo = trimmed
		if topo != TopologySeparate {
			nonDefaults = append(nonDefaults, ConfigKeyTopology)
		}
	}

	working := strings.TrimSpace(cfg[ConfigKeyWorking])
	if err := validateUsername(ConfigKeyWorking, working); err != nil {
		return Config{}, nil, err
	}

	admin := strings.TrimSpace(cfg[ConfigKeyAdmin])
	if topo == TopologySingle {
		if admin == "" {
			admin = working
		}
		if admin != working {
			return Config{}, nil, &ValidationError{
				Field:   ConfigKeyAdmin,
				Message: fmt.Sprintf("single topology requires admin (%q) to equal working (%q)", admin, working),
			}
		}
	} else {
		if err := validateUsername(ConfigKeyAdmin, admin); err != nil {
			return Config{}, nil, err
		}
		if admin == working {
			return Config{}, nil, &ValidationError{
				Field:   ConfigKeyAdmin,
				Message: fmt.Sprintf("separate topology requires distinct working and admin accounts (both %q)", working),
			}
		}
	}

	signIn := strings.TrimSpace(cfg[ConfigKeySignIn])
	if signIn == "" {
		signIn = admin
	} else if err := validateUsername(ConfigKeySignIn, signIn); err != nil {
		return Config{}, nil, err
	}

	var groups []string
	if rawGroups, ok := cfg[ConfigKeyGroups]; ok && strings.TrimSpace(rawGroups) != "" {
		seen := map[string]bool{}
		for _, part := range strings.Split(rawGroups, ",") {
			g := strings.TrimSpace(part)
			if !groupNamePattern.MatchString(g) {
				return Config{}, nil, &ValidationError{Field: ConfigKeyGroups, Message: fmt.Sprintf("invalid group name %q", g)}
			}
			if topo == TopologySeparate && isPrivilegedGroup(g) {
				return Config{}, nil, &ValidationError{
					Field:   ConfigKeyGroups,
					Message: fmt.Sprintf("privileged group %q is not allowed for the working account in separate topology", g),
				}
			}
			if !seen[g] {
				seen[g] = true
				groups = append(groups, g)
			}
		}
		nonDefaults = append(nonDefaults, ConfigKeyGroups)
	}

	return Config{
		Topology:      topo,
		WorkingUser:   working,
		AdminUser:     admin,
		SignInAccount: signIn,
		ExtraGroups:   groups,
	}, nonDefaults, nil
}

func validateUsername(field contract.ConfigKey, name string) error {
	if !usernamePattern.MatchString(name) {
		return &ValidationError{Field: field, Message: fmt.Sprintf("invalid POSIX username %q", name)}
	}
	if isReservedUser(name) {
		return &ValidationError{Field: field, Message: fmt.Sprintf("reserved system account %q is not allowed", name)}
	}
	return nil
}

// AdminHandover returns the human hand-over command for running an admin step
// on osName. On Linux, admin hand-overs use `su -P` (EPC-014 AC-3) so the
// elevated shell runs in its own PTY without TIOCSTI injection into the caller.
func AdminHandover(osName, adminAccount, command string) string {
	if osName == OSLinux {
		return fmt.Sprintf("su -P %s -c %q", adminAccount, command)
	}
	return fmt.Sprintf("sudo -u %s -- %s", adminAccount, command)
}

// PasswordChangeWarning returns the operator warning required when an admin
// sets or resets a person's password (EPC-014 AC-8): the existing login keyring
// (Linux) or login keychain (macOS) keeps its old password until updated.
func PasswordChangeWarning(osName, account string) string {
	if osName == OSMacOS {
		return fmt.Sprintf(
			"Warning (%s): setting the account password does not update the existing macOS login keychain; it keeps its old password until changed in Keychain Access or with `security set-keychain-password ~/Library/Keychains/login.keychain-db`.",
			account,
		)
	}
	return fmt.Sprintf(
		"Warning (%s): setting the account password does not update the existing Linux login keyring; it keeps its old password until changed in Passwords and Keys (seahorse) or by resetting ~/.local/share/keyrings/login.keyring.",
		account,
	)
}

// PasswordSetHandover formats the operator hand-over for setting an account's
// password, placing the keyring/keychain warning BEFORE the password command
// so the operator sees it before acting (EPC-014 AC-3, AC-8).
func PasswordSetHandover(osName, adminAccount, targetAccount string) string {
	warn := PasswordChangeWarning(osName, targetAccount)
	if osName == OSMacOS {
		return warn + "\nCommand: sudo dscl . -passwd /Users/" + targetAccount
	}
	cmd := AdminHandover(osName, adminAccount, "sudo passwd "+targetAccount)
	return warn + "\nCommand: " + cmd
}
