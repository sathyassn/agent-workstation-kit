package workflows

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/fleet/lock"
)

func readRepoFile(t *testing.T, elem ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, elem...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// What the commands of the two jobs do is tested by running them, in
// tests/rehearse_release.py. This test pins what a local run cannot show.
func TestReleaseWorkflowContract(t *testing.T) {
	t.Parallel()

	text := readRepoFile(t, ".github", "workflows", "release.yml")
	wantOn := strings.Join([]string{
		"  push:",
		"    tags:",
		"      - 'v1.0.0'",
		"      - 'v1.0.0-*'",
	}, "\n")
	if got := workflowSection(t, "release.yml", "on"); got != wantOn {
		t.Errorf("release.yml on block =\n%s\nwant:\n%s", got, wantOn)
	}
	if got := workflowSection(t, "release.yml", "permissions"); got != "  contents: read" {
		t.Errorf("release.yml permissions =\n%s\nwant:\n  contents: read", got)
	}

	build, publish, found := strings.Cut(text, "\n  publish:\n")
	if !found {
		t.Fatal("release.yml has no publish job")
	}
	// The build runs code from the repository and its modules, so it gets no
	// token and no right to write.
	for _, token := range []string{": write", "secrets.", "github.token", "GITHUB_TOKEN", "GH_TOKEN"} {
		if strings.Contains(build, token) {
			t.Errorf("the build job of release.yml must not contain %q", token)
		}
	}
	for _, token := range []string{
		"          fetch-depth: 0\n",
		"          persist-credentials: false\n",
		"git merge-base --is-ancestor \"$GITHUB_SHA\" refs/remotes/origin/main",
		"          CGO_ENABLED: '0'\n",
		"go mod verify",
		"make go-release-check",
		"          if-no-files-found: error\n",
	} {
		if !strings.Contains(build, token) {
			t.Errorf("the build job of release.yml lacks %q", token)
		}
	}
	// The publish job may write, so it runs no action and no repository code.
	// It deletes nothing: what it finds by tag may be somebody else's release.
	for _, token := range []string{"uses:", "secrets.", "id-token", "git ", "make ", "go ", "release delete", "DELETE", "trap "} {
		if strings.Contains(publish, token) {
			t.Errorf("the publish job of release.yml must not contain %q", token)
		}
	}
	// Run again, the build gets another name, and publish takes exactly the
	// build whose name it is given.
	const name = "name: wskit-${{ github.ref_name }}-${{ github.run_attempt }}\n"
	if !strings.Contains(build, "    outputs:\n      "+name) || !strings.Contains(build, "          "+name) ||
		!strings.Contains(publish, "BUILD_NAME: ${{ needs.build.outputs.name }}\n") {
		t.Errorf("release.yml must name the build by its attempt and hand that name to the publish job")
	}
	wantRights := "    needs: build\n    runs-on: ubuntu-24.04\n    timeout-minutes: 10\n    permissions:\n" +
		"      actions: read # to download the build of this run\n      contents: write # to create the release\n    defaults:\n"
	if !strings.Contains(publish, wantRights) {
		t.Errorf("the publish job of release.yml must wait for the build and have only these rights:\n%s", wantRights)
	}

	match := regexp.MustCompile(`=~ (\^v[^\s]+)`).FindStringSubmatch(build)
	if match == nil {
		t.Fatal("release.yml does not contain the tag validation regular expression")
	}
	tagPattern, err := regexp.Compile(match[1])
	if err != nil {
		t.Fatalf("compile tag regex %q: %v", match[1], err)
	}
	for tag, want := range map[string]bool{
		"v1.0.0-alpha.1":  true,
		"v1.0.0-beta.2":   true,
		"v1.0.0-rc.10":    true,
		"v1.0.0":          true,
		"v0.2.0-rc.8":     false,
		"v1.0.0-alpha.0":  false,
		"v1.0.0-alpha.01": false,
		"v1.0.0-dev.1":    false,
		"v1.0.0+build":    false,
		"1.0.0":           false,
		"v2.0.0":          false,
	} {
		if got := tagPattern.MatchString(tag); got != want {
			t.Errorf("tag regex %q match(%q) = %v, want %v", match[1], tag, got, want)
		}
	}
}

func TestReleaseGuideContract(t *testing.T) {
	t.Parallel()

	text := readRepoFile(t, "docs", "maintenance", "releasing.md")
	for _, token := range []string{
		"## Versions",
		"1.0.0-alpha.N",
		"1.0.0-beta.N",
		"1.0.0-rc.N",
		"`1.0.0`",
		"0.2.0-rc.N",
		"unit catalog, registries, and presets",
		"at least one minor release",
		"sha256sum -c SHA256SUMS",
		"shasum -a 256 -c SHA256SUMS",
	} {
		if !strings.Contains(text, token) {
			t.Errorf("docs/maintenance/releasing.md missing required text %q", token)
		}
	}
	// Releases carry checksums and no signature.
	if match := regexp.MustCompile(`(?i)\bsign(s|ed|ing|ature)?\b|SHA256SUMS\.sig|ssh-keygen`).FindString(text); match != "" {
		t.Errorf("docs/maintenance/releasing.md speaks of a signature: %q", match)
	}
}

// The installer accepts only the release and the files it names, so they must be
// the ones the build makes and the fleet pin check knows.
func TestInstallerMatchesReleaseBuild(t *testing.T) {
	t.Parallel()

	installer := readRepoFile(t, "scripts", "bootstrap.sh")
	pin := regexp.MustCompile(`(?m)^tag=(v\S+)$`).FindStringSubmatch(installer)
	if pin == nil {
		t.Fatal("scripts/bootstrap.sh pins no release tag")
	}
	if version := strings.TrimSpace(readRepoFile(t, "VERSION")); strings.HasPrefix(version, "1.") && pin[1] != "v"+version {
		t.Errorf("scripts/bootstrap.sh pins %s, but VERSION is %s", pin[1], version)
	}
	runbook := readRepoFile(t, "docs", "runbooks", "bootstrap-wskit.md")
	for _, tag := range regexp.MustCompile(`v\d+\.\d+\.\d+(?:-[a-z]+\.\d+)?`).FindAllString(runbook, -1) {
		if tag != pin[1] {
			t.Errorf("docs/runbooks/bootstrap-wskit.md names %s, but scripts/bootstrap.sh pins %s", tag, pin[1])
		}
	}

	want := lock.ReleaseBinaries()
	slices.Sort(want)
	var installs []string
	for _, match := range regexp.MustCompile(`\basset=(wskit-[a-z0-9-]+)`).FindAllStringSubmatch(installer, -1) {
		installs = append(installs, match[1])
	}
	slices.Sort(installs)
	if !slices.Equal(installs, want) {
		t.Errorf("scripts/bootstrap.sh installs %q, want %q", installs, want)
	}
	workflow := readRepoFile(t, ".github", "workflows", "release.yml")
	manifest := regexp.MustCompile(`(?m)^\s+sha256sum (wskit-.+) > SHA256SUMS$`).FindStringSubmatch(workflow)
	if manifest == nil {
		t.Fatal("release.yml writes no SHA256SUMS")
	}
	builds := strings.Fields(manifest[1])
	slices.Sort(builds)
	if !slices.Equal(builds, want) {
		t.Errorf("release.yml lists %q in SHA256SUMS, want %q", builds, want)
	}
}
