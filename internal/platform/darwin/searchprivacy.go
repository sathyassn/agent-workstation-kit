package darwin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	defaultSearchTimeout = 30 * time.Second

	// DataVolume is where the folders of people are on the startup disk.
	DataVolume = "/System/Volumes/Data"

	searchExclusionsKey = "Exclusions"
	mdutilNeedsRoot     = "must be root"

	// searchFilesQuery finds every file and no folder.
	searchFilesQuery = `kMDItemFSName == "*" && kMDItemContentType != "public.folder"`
)

// Sentinel errors of SearchPrivacy.
var (
	// ErrSearchListNeedsAdministrator reports that only an administrator can
	// read the list.
	ErrSearchListNeedsAdministrator = errors.New("only an administrator can read the list Search Privacy")
	// ErrSearchListUnreadable reports a list that the kit cannot read or does
	// not understand.
	ErrSearchListUnreadable = errors.New("the list Search Privacy cannot be read")
)

// SearchPrivacy reads what macOS leaves out of its search. It never changes
// the search: macOS has no supported command that changes the list.
type SearchPrivacy struct {
	Runner platform.CommandRunner
	// Mdutil and Mdfind override the paths of the two programs.
	Mdutil string
	Mdfind string
	// Timeout limits one call; zero is 30 seconds.
	Timeout time.Duration
}

// Excluded returns the entries of the list Search Privacy (System Settings,
// Spotlight) for one volume, as macOS wrote them.
func (s *SearchPrivacy) Excluded(ctx context.Context, volume string) ([]string, error) {
	res, err := s.run(ctx, orDefault(s.Mdutil, defaultMdutilBin), "-P", volume)
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.ToLower(res.Stdout+res.Stderr), mdutilNeedsRoot) {
		return nil, ErrSearchListNeedsAdministrator
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%w: mdutil -P %s exited %d: %s", ErrSearchListUnreadable, volume, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	config, err := parsePlistXML([]byte(res.Stdout))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrSearchListUnreadable, volume, err)
	}
	// A list without entries is still there. Without the key macOS may have given
	// it another name, and that must not look like an empty list.
	items, ok := config[searchExclusionsKey].([]any)
	if !ok {
		return nil, fmt.Errorf("%w: %s: mdutil shows no list named %s", ErrSearchListUnreadable, volume, searchExclusionsKey)
	}
	entries := make([]string, 0, len(items))
	for _, item := range items {
		entry, ok := item.(string)
		if !ok || entry == "" {
			return nil, fmt.Errorf("%w: %s: an entry is not a path", ErrSearchListUnreadable, volume)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// Off reports whether macOS keeps no search index at all for volume. It is
// false when macOS gives an answer that the kit does not know.
func (s *SearchPrivacy) Off(ctx context.Context, volume string) (bool, error) {
	res, err := s.run(ctx, orDefault(s.Mdutil, defaultMdutilBin), "-s", volume)
	if err != nil {
		return false, err
	}
	for line := range strings.Lines(res.Stdout + "\n" + res.Stderr) {
		// The path of the volume can hold any words, so it never counts.
		state := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, volume+":")))
		if strings.HasPrefix(state, spotlightDisabledMark) || strings.HasPrefix(state, spotlightAndSearchOff) ||
			strings.HasPrefix(state, "spotlight server is disabled") {
			return true, nil
		}
	}
	return false, nil
}

// Found returns how many files below folder the search finds. It sees only
// files that the account may read, so zero alone proves nothing.
func (s *SearchPrivacy) Found(ctx context.Context, folder string) (int, error) {
	res, err := s.run(ctx, orDefault(s.Mdfind, defaultMdfindBin), "-count", mdfindOnlyInFlag, folder, searchFilesQuery)
	if err != nil {
		return 0, err
	}
	count, convErr := strconv.Atoi(strings.TrimSpace(res.Stdout))
	if res.ExitCode != 0 || convErr != nil || count < 0 {
		return 0, fmt.Errorf("%w: mdfind exited %d: %s", platform.ErrProviderCommandFailed, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return count, nil
}

func (s *SearchPrivacy) run(ctx context.Context, argv ...string) (platform.ExecResult, error) {
	limit := s.Timeout
	if limit <= 0 {
		limit = defaultSearchTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	runner := s.Runner
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		runner = r
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	res, err := runner.Run(callCtx, platform.ExecSpec{Argv: argv, Env: launchctlEnv()})
	if err == nil {
		err = callCtx.Err()
	}
	if err != nil {
		return platform.ExecResult{}, fmt.Errorf("%s %s: %w", argv[0], argv[1], err)
	}
	return res, nil
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
