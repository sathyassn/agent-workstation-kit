package orcaseat

import (
	"slices"
	"strings"
)

// dropEnv names variables never passed to the Orca CLI: they redirect it to
// another Orca server, pick another CLI, or load code into a launcher script
// or runtime.
var dropEnv = []string{
	"ORCA_PAIRING_CODE", "ORCA_ENVIRONMENT", "ORCA_CLI_COMMAND",
	"BASH_ENV", "ENV", "SHELLOPTS", "BASHOPTS", "CDPATH", "GLOBIGNORE", "IFS", "PS4",
	"NODE_OPTIONS", "NODE_PATH", "NODE_REPL_EXTERNAL_MODULE", "ELECTRON_RUN_AS_NODE",
	"APPDIR", "APPIMAGE", "ARGV0", "OWD", "PERL5LIB", "PERL5OPT", "PERLLIB", "RUBYOPT", "RUBYLIB",
}

// dropEnvPrefixes names variable families never passed on: the Linux and
// macOS dynamic loaders, exported Bash functions and runtime options.
var dropEnvPrefixes = []string{"LD_", "DYLD_", "BASH_FUNC_", "PYTHON", "ELECTRON_", "NODE_"}

// fallbackPath is the PATH used when no absolute entry is left.
const fallbackPath = "/usr/bin:/bin"

// CleanEnv returns environ, in os.Environ form, without the variables the
// Orca CLI must not see, and with a PATH of absolute entries only: an empty
// or relative entry would search the caller's directory. Entries without
// "=" are dropped.
func CleanEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+1)
	path := ""
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" || dropped(key) {
			continue
		}
		if key == "PATH" {
			path = value
			continue
		}
		out = append(out, entry)
	}
	return append(out, "PATH="+absolutePath(path))
}

func dropped(key string) bool {
	if slices.Contains(dropEnv, key) {
		return true
	}
	for _, prefix := range dropEnvPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func absolutePath(path string) string {
	var keep []string
	for _, dir := range strings.Split(path, ":") {
		if strings.HasPrefix(dir, "/") {
			keep = append(keep, dir)
		}
	}
	if len(keep) == 0 {
		return fallbackPath
	}
	return strings.Join(keep, ":")
}
