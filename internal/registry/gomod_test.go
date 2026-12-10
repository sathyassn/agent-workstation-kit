package registry_test

import (
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

type fixture struct {
	goMod, goSum, tools string
}

func loadFixture(t *testing.T) fixture {
	t.Helper()

	read := func(name string) string {
		data, err := fs.ReadFile(os.DirFS("testdata"), name)
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		return string(data)
	}
	return fixture{goMod: read("go.mod"), goSum: read("go.sum"), tools: read("tools.toml")}
}

func replaceOnce(t *testing.T, s, old, repl string) string {
	t.Helper()

	if !strings.Contains(s, old) {
		t.Fatalf("fixture does not contain %q", old)
	}
	return strings.Replace(s, old, repl, 1)
}

func TestCheckGoModulesFixtureIsClean(t *testing.T) {
	t.Parallel()

	f := loadFixture(t)
	if errs := registry.CheckGoModules([]byte(f.goMod), []byte(f.goSum), []byte(f.tools)); len(errs) > 0 {
		t.Fatalf("clean fixture reported problems: %v", errs)
	}
}

func TestCheckGoModulesRejects(t *testing.T) {
	t.Parallel()

	otherSum := "h1:" + strings.Repeat("D", 43) + "="
	cases := []struct {
		name   string
		mutate func(t *testing.T, f *fixture)
		want   string
	}{
		{
			name: "unregistered direct module",
			mutate: func(t *testing.T, f *fixture) {
				f.goMod = replaceOnce(t, f.goMod, "require example.com/lib v1.2.3",
					"require (\n\texample.com/lib v1.2.3\n\texample.com/extra v1.0.0\n)")
				f.goSum += "example.com/extra v1.0.0 " + otherSum + "\n"
			},
			want: "direct module example.com/extra v1.0.0 has no go-library entry",
		},
		{
			name: "replace directive",
			mutate: func(t *testing.T, f *fixture) {
				f.goMod += "\nreplace example.com/lib => ../lib\n"
			},
			want: "replace directive for example.com/lib",
		},
		{
			name: "registry sum differs from go.sum",
			mutate: func(t *testing.T, f *fixture) {
				f.goSum = replaceOnce(t, f.goSum,
					"example.com/lib v1.2.3 h1:"+strings.Repeat("A", 43)+"=",
					"example.com/lib v1.2.3 "+otherSum)
			},
			want: "example.com/lib v1.2.3 sum mismatch",
		},
		{
			name: "tool sum differs from go.sum",
			mutate: func(t *testing.T, f *fixture) {
				f.tools = replaceOnce(t, f.tools, "h1:"+strings.Repeat("B", 43)+"=", otherSum)
			},
			want: "example.com/tools v0.4.0 sum mismatch",
		},
		{
			name: "missing go.sum line",
			mutate: func(t *testing.T, f *fixture) {
				f.goSum = replaceOnce(t, f.goSum, "example.com/lib v1.2.3 h1:"+strings.Repeat("A", 43)+"=\n", "")
			},
			want: "go.sum has no h1 sum for example.com/lib v1.2.3",
		},
		{
			name: "registry version differs from go.mod",
			mutate: func(t *testing.T, f *fixture) {
				f.tools = replaceOnce(t, f.tools, `version = "v1.2.3"`, `version = "v1.2.4"`)
			},
			want: "example.com/lib version mismatch",
		},
		{
			name: "malformed go.mod",
			mutate: func(t *testing.T, f *fixture) {
				f.goMod += "\nrequire example.com/broken\n"
			},
			want: "parse go.mod",
		},
		{
			name: "non-exact module version",
			mutate: func(t *testing.T, f *fixture) {
				f.goMod = replaceOnce(t, f.goMod, "example.com/lib v1.2.3", "example.com/lib v1.2")
			},
			want: `module example.com/lib has non-exact version "v1.2" as written`,
		},
		{
			name: "loose toolchain",
			mutate: func(t *testing.T, f *fixture) {
				f.goMod = replaceOnce(t, f.goMod, "go 1.26.0\n", "go 1.26.0\n\ntoolchain go1.26\n")
			},
			want: "is not an exact goX.Y.Z version",
		},
		{
			name: "unregistered tool",
			mutate: func(t *testing.T, f *fixture) {
				f.goMod += "\ntool example.com/tools/cmd/other\n"
			},
			want: "tool example.com/tools/cmd/other has no go-tool entry",
		},
		{
			name: "tool path only shares a string prefix with its module",
			mutate: func(t *testing.T, f *fixture) {
				f.goMod = replaceOnce(t, f.goMod, "tool example.com/tools/cmd/lint", "tool example.com/toolsevil/cmd/lint")
				f.tools = replaceOnce(t, f.tools, `tool_path = "example.com/tools/cmd/lint"`, `tool_path = "example.com/toolsevil/cmd/lint"`)
			},
			want: "tool example.com/toolsevil/cmd/lint is not inside any module required in go.mod",
		},
		{
			name: "a longer require owns the tool",
			mutate: func(t *testing.T, f *fixture) {
				f.goMod = replaceOnce(t, f.goMod, "require example.com/tools v0.4.0 // indirect",
					"require (\n\texample.com/tools v0.4.0 // indirect\n\texample.com/tools/cmd v0.5.0 // indirect\n)")
				f.goSum += "example.com/tools/cmd v0.5.0 " + otherSum + "\n"
			},
			want: "tool example.com/tools/cmd/lint belongs to module example.com/tools/cmd, but its registry entry names example.com/tools",
		},
		{
			name: "unknown kind",
			mutate: func(t *testing.T, f *fixture) {
				f.tools = replaceOnce(t, f.tools, `kind = "go-library"`, `kind = "binary"`)
			},
			want: `unsupported kind "binary"`,
		},
		{
			name: "malformed go.sum",
			mutate: func(t *testing.T, f *fixture) {
				f.goSum += "example.com/lib v1.2.3\n"
			},
			want: "go.sum line 5 is malformed",
		},
		{
			name: "python-tool invalid sha256 sum",
			mutate: func(t *testing.T, f *fixture) {
				f.tools += "\n[[tool]]\nid = \"py-bad\"\nkind = \"python-tool\"\nmodule = \"demo-pkg\"\nversion = \"1.2.3\"\nsum = \"sha256:nothex\"\nsource = \"https://pypi.org/project/demo-pkg/1.2.3/\"\nlicence = \"MIT\"\nlast_review = \"2026-12-10\"\nnext_review = \"2027-06-10\"\npurpose = \"Test python tool\"\n"
			},
			want: `python-tool "py-bad" has no valid sha256 sum`,
		},
		{
			name: "python-tool non-exact version",
			mutate: func(t *testing.T, f *fixture) {
				f.tools += "\n[[tool]]\nid = \"py-ver\"\nkind = \"python-tool\"\nmodule = \"demo-pkg\"\nversion = \"v1.2\"\nsum = \"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\"\nsource = \"https://pypi.org/project/demo-pkg/\"\nlicence = \"MIT\"\nlast_review = \"2026-12-10\"\nnext_review = \"2027-06-10\"\npurpose = \"Test python tool\"\n"
			},
			want: `python-tool "py-ver" has non-exact version`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := loadFixture(t)
			tc.mutate(t, &f)
			errs := registry.CheckGoModules([]byte(f.goMod), []byte(f.goSum), []byte(f.tools))
			for _, err := range errs {
				if strings.Contains(err.Error(), tc.want) {
					return
				}
			}
			t.Fatalf("want an error containing %q, got %v", tc.want, errs)
		})
	}
}
