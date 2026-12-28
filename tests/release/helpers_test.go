package release

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFaultEnvName(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		want    string
		wantErr bool
	}{
		{"declared", "package engine\n\nconst EnvFaultKillAt = \"WSKIT_FAULT_KILL_AT\"\n", "WSKIT_FAULT_KILL_AT", false},
		{"missing", "package engine\n", "", true},
		{"not at line start", "x const EnvFaultKillAt = \"A\"\n", "", true},
		{"invalid name", "const EnvFaultKillAt = \"1A\"\n", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := faultEnvName([]byte(tt.source))
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("faultEnvName = %q, %v; want %q, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestCheckSymbols(t *testing.T) {
	const mainLine = "  1000 T main.main\n"
	tests := []struct {
		name      string
		nm        string
		wantErr   bool
		wantFault bool
	}{
		{"clean", mainLine + "  2000 T github.com/x/internal/engine.New\n", false, false},
		{"no main", "  2000 T github.com/x/internal/engine.New\n", true, false},
		{"main not text", "  1000 D main.main\n", true, false},
		{"defaultFault closure", mainLine + "  2000 T github.com/x/internal/engine.defaultFault.func1\n", true, true},
		{"parseKillAt", mainLine + "  2000 T github.com/x/internal/engine.parseKillAt\n", true, true},
		{"parseKillAt inner", mainLine + "  2000 T github.com/x/internal/engine.parseKillAt.deferwrap1\n", true, true},
		{"bare defaultFault", mainLine + "  2000 T github.com/x/internal/engine.defaultFault\n", false, false},
		{"other package", mainLine + "  2000 T github.com/x/internal/other.parseKillAt\n", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkSymbols([]byte(tt.nm), "bin")
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkSymbols error = %v, want error %v", err, tt.wantErr)
			}
			if errors.Is(err, errFaultSymbol) != tt.wantFault {
				t.Fatalf("checkSymbols error = %v, want fault symbol %v", err, tt.wantFault)
			}
		})
	}
}

func TestCheckBuildTags(t *testing.T) {
	tests := []struct {
		name      string
		info      string
		wantErr   bool
		wantFault bool
	}{
		{"no tags", `{"Settings":[{"Key":"CGO_ENABLED","Value":"0"}]}`, false, false},
		{"other tags", `{"Settings":[{"Key":"-tags","Value":"netgo,osusergo"}]}`, false, false},
		{"faultinject", `{"Settings":[{"Key":"-tags","Value":"netgo,faultinject"}]}`, true, true},
		{"wskit_testhome", `{"Settings":[{"Key":"-tags","Value":"netgo,wskit_testhome"}]}`, true, true},
		{"prefix only", `{"Settings":[{"Key":"-tags","Value":"faultinjectx"}]}`, false, false},
		{"bad json", `{`, true, false},
		{"empty object", `{}`, true, false},
		{"null", `null`, true, false},
		{"settings null", `{"Settings":null}`, true, false},
		{"settings empty", `{"Settings":[]}`, true, false},
		{"entry null", `{"Settings":[null]}`, true, false},
		{"missing key", `{"Settings":[{"Value":"faultinject"}]}`, true, false},
		{"missing value", `{"Settings":[{"Key":"-tags"}]}`, true, false},
		{"null value", `{"Settings":[{"Key":"-tags","Value":null}]}`, true, false},
		{"settings not array", `{"Settings":{}}`, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkBuildTags([]byte(tt.info), "bin")
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkBuildTags error = %v, want error %v", err, tt.wantErr)
			}
			if errors.Is(err, errFaultInjection) != tt.wantFault {
				t.Fatalf("checkBuildTags error = %v, want fault injection %v", err, tt.wantFault)
			}
			if errors.Is(err, errFaultSymbol) {
				t.Fatalf("checkBuildTags error = %v must not be a symbol error", err)
			}
		})
	}
}

// TestReleaseFilesNeverNameTestHomeTag: the files and the Makefile targets that build a
// release never name the test-only tag. The target go-vet may: it only vets each tag.
func TestReleaseFilesNeverNameTestHomeTag(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(root, rel)) //nolint:gosec // fixed paths in this module
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, rel := range []string{".github/workflows/release.yml", "scripts/bootstrap.sh", "tests/rehearse_release.py"} {
		if strings.Contains(read(rel), "wskit_testhome") {
			t.Errorf("%s names the test-only wskit_testhome build tag", rel)
		}
	}
	makefile := read("Makefile")
	for _, target := range []string{"stage-wskit-release", "release-rehearsal", "go-release-check"} {
		recipe, found := makeTarget(makefile, target)
		if !found {
			t.Errorf("the Makefile has no target %s", target)
		}
		if strings.Contains(recipe, "wskit_testhome") {
			t.Errorf("the Makefile target %s names the test-only wskit_testhome build tag", target)
		}
	}
}

// makeTarget returns the line of target in makefile and the recipe lines below it, which
// start with a tab.
func makeTarget(makefile, target string) (string, bool) {
	var b strings.Builder
	in := false
	for line := range strings.Lines(makefile) {
		switch {
		case strings.HasPrefix(line, target+":"):
			in = true
		case in && !strings.HasPrefix(line, "\t"):
			return b.String(), true
		}
		if in {
			b.WriteString(line)
		}
	}
	return b.String(), in
}

func TestMakeTarget(t *testing.T) {
	t.Parallel()
	makefile := "A := x\nbuild:\n\tgo build -tags a\n\ttouch b\nvet:\n\tgo vet -tags wskit_testhome\n"
	if got, ok := makeTarget(makefile, "build"); !ok || got != "build:\n\tgo build -tags a\n\ttouch b\n" {
		t.Errorf("build = %q, %v", got, ok)
	}
	if got, ok := makeTarget(makefile, "vet"); !ok || !strings.Contains(got, "wskit_testhome") {
		t.Errorf("vet = %q, %v", got, ok)
	}
	if _, ok := makeTarget(makefile, "none"); ok {
		t.Error("a target that is not there was found")
	}
}
