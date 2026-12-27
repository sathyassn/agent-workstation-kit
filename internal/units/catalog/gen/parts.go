package gen

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// PartsPage is the generated page about the parts that wskit can apply. Every
// part has its own file in PartsDir, named after its unit.
const (
	PartsPage = "docs/parts.md"
	PartsDir  = "registry/parts"

	partFileSuffix = ".toml"
)

// PartRow is what one part says about itself in PartsDir.
type PartRow struct {
	// Page is the page of the part, from the repository root.
	Page string `toml:"page"`
	// Ubuntu and Mac say in one or two sentences what the part does there.
	Ubuntu string `toml:"ubuntu"`
	Mac    string `toml:"mac"`
	// NotProven names what no test has shown yet, such as a run on a real Mac.
	NotProven []string `toml:"not_proven"`
}

// RenderPartsPage reads the rows below repoRoot and renders PartsPage in the
// order of the catalog. It returns nil without PartsDir.
func RenderPartsPage(repoRoot string, cat Catalog) ([]byte, error) {
	files, err := os.ReadDir(filepath.Join(repoRoot, filepath.FromSlash(PartsDir)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", PartsDir, err)
	}
	rows := map[string]PartRow{}
	for _, file := range files {
		id, ok := strings.CutSuffix(file.Name(), partFileSuffix)
		if !ok || !slices.ContainsFunc(cat.Units, func(u UnitSpec) bool { return u.ID == id }) {
			return nil, fmt.Errorf("%s/%s is not named after a unit", PartsDir, file.Name())
		}
		row, err := readPartRow(repoRoot, path.Join(PartsDir, file.Name()))
		if err != nil {
			return nil, err
		}
		rows[id] = row
	}
	var b bytes.Buffer
	b.WriteString("# Parts that `wskit` can apply\n\n[Documentation home](README.md)\n\n" +
		"Generated from the files in `registry/parts/`. Change those, then run `make generate`.\n")
	writePartsTable(&b, cat, rows, "For one account", "Run them as that account, not as root.", false)
	writePartsTable(&b, cat, rows, "For the whole machine",
		"An administrator runs them with the program at `/opt/agent-workstation-kit/bin/wskit`.", true)
	b.WriteString("\n## Not proven yet\n\n")
	open := false
	for _, u := range cat.Units {
		for _, text := range rows[u.ID].NotProven {
			writef(&b, "- `%s`: %s\n", u.ID, text)
			open = true
		}
	}
	if !open {
		b.WriteString("Nothing is open.\n")
	}
	return b.Bytes(), nil
}

func readPartRow(repoRoot, rel string) (PartRow, error) {
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel))) //nolint:gosec // inside the repository
	if err != nil {
		return PartRow{}, fmt.Errorf("read %s: %w", rel, err)
	}
	var row PartRow
	md, err := toml.Decode(string(data), &row)
	if err != nil {
		return PartRow{}, fmt.Errorf("decode %s: %w", rel, err)
	}
	if unknown := md.Undecoded(); len(unknown) > 0 {
		return PartRow{}, fmt.Errorf("%s has unknown keys: %v", rel, unknown)
	}
	if row.Ubuntu == "" || row.Mac == "" || !strings.HasPrefix(row.Page, "docs/") {
		return PartRow{}, fmt.Errorf("%s needs page (below docs/), ubuntu and mac", rel)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(row.Page))); err != nil {
		return PartRow{}, fmt.Errorf("%s: page: %w", rel, err)
	}
	return row, nil
}

func writePartsTable(b *bytes.Buffer, cat Catalog, rows map[string]PartRow, title, how string, root bool) {
	writef(b, "\n## %s\n\n%s\n\n| Part | On Ubuntu | On a Mac |\n|---|---|---|\n", title, how)
	for _, u := range cat.Units {
		row, ok := rows[u.ID]
		// A part that is root on one system and not on the other stands with the
		// administrator parts.
		if !ok || (u.Privilege.Linux == privRoot || u.Privilege.MacOS == privRoot) != root {
			continue
		}
		writef(b, "| [`%s`](%s) | %s | %s |\n", u.ID, strings.TrimPrefix(row.Page, "docs/"), docsCell(row.Ubuntu), docsCell(row.Mac))
	}
}
