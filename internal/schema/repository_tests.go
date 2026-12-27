package schema

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The rules below are repeated in scripts/fleetctl.py, which reads the same
// profile. TestPythonGoProfileValidatorParity compares the two.
var (
	repositoryAddressRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(?:/[A-Za-z0-9_.~-]+)+$`)
	repositoryTestRe      = regexp.MustCompile(`^[A-Za-z0-9_./][A-Za-z0-9_./:=,@%+-]*(?: [A-Za-z0-9_./:=,@%+-]+)*$`)
	repositoryTestLimitRe = regexp.MustCompile(`^[1-9][0-9]{0,5}[smh]$`)
)

const (
	gitSuffix = ".git"

	msgRepositoryTests      = "must map a repository address such as github.com/acme/widgets (no scheme, no .git) to a command of plain words with one space between them; put quotes, variables, pipes or a secret in a script of the repository instead"
	msgRepositoryTestLimits = "must map a repository address such as github.com/acme/widgets (no scheme, no .git) to a whole number with s, m or h, for example 90m"
)

// ParseRepositoryTestTimeLimit reads a time limit such as 45s, 90m or 2h.
func ParseRepositoryTestTimeLimit(raw string) (time.Duration, error) {
	if !repositoryTestLimitRe.MatchString(raw) {
		return 0, fmt.Errorf("%w: time limit %q must be a whole number with s, m or h, for example 90m", ErrInvalidValue, raw)
	}
	limit, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: time limit %q: %w", ErrInvalidValue, raw, err)
	}
	return limit, nil
}

// validateRepositoryTestField checks tooling.repository_tests or
// tooling.repository_test_time_limits.
func validateRepositoryTestField(k Key, val any) []Issue {
	valid, message := validRepositoryTest, msgRepositoryTests
	if k == KeyToolingRepositoryTestTimeLimits {
		valid, message = repositoryTestLimitRe.MatchString, msgRepositoryTestLimits
	}
	entries, ok := asStringMap(val)
	for address, entry := range entries {
		ok = ok && repositoryAddressRe.MatchString(address) && !strings.HasSuffix(address, gitSuffix) && valid(entry)
	}
	if !ok {
		return []Issue{{Path: k.String(), Message: message}}
	}
	return nil
}

func validRepositoryTest(command string) bool {
	return repositoryTestRe.MatchString(command) && !slices.ContainsFunc(strings.Fields(command), looksLikeCredential)
}
