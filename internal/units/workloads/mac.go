package workloads

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/ownfile"
)

const (
	startLabel = "wskit.workloads.colima"
	// StartFilename is the file, below the home folder, that starts Colima at the
	// sign-in of the account.
	StartFilename = "Library/LaunchAgents/" + startLabel + ".plist"
	// brewStartFilename is the same from Homebrew's own command, brew services.
	brewStartFilename = "Library/LaunchAgents/homebrew.mxcl.colima.plist"
	logFilename       = "Library/Logs/" + startLabel + ".log"

	colimaTool = "colima"
	dockerTool = "docker"
)

// brewFolders are where Homebrew puts its programs, on Apple processors and on
// Intel.
func brewFolders() []string { return []string{"/opt/homebrew/bin", "/usr/local/bin"} }

// NewOnMac returns the part for the account with this home folder.
func NewOnMac(home string, host platform.HostReader) *ownfile.Unit {
	m := mac{home: home, host: host}
	return ownfile.New(ownfile.Options{
		Unit: contract.UnitWorkloads, DependsOn: []contract.UnitID{contract.UnitAccounts},
		Path: filepath.Join(home, StartFilename), MakeFolder: true, Want: m.want,
	})
}

type mac struct {
	home string
	host platform.HostReader
}

func (m mac) want(ctx context.Context, _ contract.Inputs, _ []byte) (ownfile.Want, error) {
	if err := ctx.Err(); err != nil {
		return ownfile.Want{}, fmt.Errorf("workloads: %w", err)
	}
	var w ownfile.Want
	folder := brewFolders()[0]
	for _, tool := range []string{colimaTool, dockerTool} {
		found, err := m.find(tool)
		if err != nil {
			return ownfile.Want{}, err
		}
		if found == "" {
			w.Blocked = append(w.Blocked, tool+" is missing. The account that owns Homebrew installs it with `wskit packages-user apply`")
		} else if tool == colimaTool {
			folder = found
		}
		c := contract.CheckResult{Name: contract.CheckName("brew:" + tool), OK: found != "", Detail: "installed"}
		if !c.OK {
			c.Detail = "not installed"
		}
		w.Checks = append(w.Checks, c)
	}
	_, err := os.Lstat(filepath.Join(m.home, brewStartFilename))
	if err == nil {
		w.Blocked = append(w.Blocked, "Homebrew starts Colima at the sign-in already, and two of them get in each other's way. Turn that one off first: brew services stop colima")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ownfile.Want{}, fmt.Errorf("workloads: look at %s: %w", brewStartFilename, err)
	}
	if w.Data, err = startFile(m.home, folder); err != nil {
		return ownfile.Want{}, err
	}
	w.Notes = []string{
		"  Colima starts at the next sign-in of this account. To start it now: colima start --activate=false",
		"  The first start downloads a virtual machine and takes some minutes.",
		"  After the first start, tell docker once to use it: docker context use colima",
		"  Containers can read and change files in the home folder of this account.",
	}
	w.Stays = []string{"the virtual machine of Colima with its containers. `colima stop` stops it, and `colima delete --data` removes it with everything in it"}
	return w, nil
}

// find returns the folder of a program of Homebrew, or "".
func (m mac) find(tool string) (string, error) {
	for _, folder := range brewFolders() {
		info, err := os.Stat(m.host.Path(filepath.Join(folder, tool)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("workloads: look for %s: %w", tool, err)
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return folder, nil
		}
	}
	return "", nil
}

// startFile is the job for launchd. In the foreground, Colima stops its virtual
// machine properly when the account signs out, which can take a while. Without
// --activate=false, Colima would replace the person's choice of docker at each
// sign-in.
func startFile(home, folder string) ([]byte, error) {
	messages, program := filepath.Join(home, logFilename), filepath.Join(folder, colimaTool)
	path := folder + ":/usr/bin:/bin:/usr/sbin:/sbin"
	for _, text := range []*string{&messages, &program, &path} {
		safe, err := darwin.PlistLine(*text)
		if err != nil {
			return nil, fmt.Errorf("workloads: write %q into a file: %w", *text, err)
		}
		*text = safe
	}
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Written by wskit (workloads). The undo of workloads removes it. -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>start</string>
		<string>--foreground</string>
		<string>--activate=false</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>%s</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>ExitTimeOut</key>
	<integer>60</integer>
	<key>StandardOutPath</key>
	<string>%[4]s</string>
	<key>StandardErrorPath</key>
	<string>%[4]s</string>
</dict>
</plist>
`, startLabel, program, path, messages), nil
}
