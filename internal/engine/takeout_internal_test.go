package engine

import (
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func TestCutBlock(t *testing.T) {
	t.Parallel()
	b := contract.ManagedBlock{ID: "wskit-x", Begin: "# BEGIN wskit-x", End: "# END wskit-x", Body: "a=1\nb=2\n"}
	older := b
	older.Body = "a=0\n"
	put := func(content string, b contract.ManagedBlock) string {
		t.Helper()
		out, err := ensureBlock(content, b)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for name, tc := range map[string]struct {
		original string
		found    string // what the last run found, if it was not original
		block    contract.ManagedBlock
		live     func(left string) string
		want     string
		reason   string
	}{
		"unchanged": {original: "x\n", block: b, live: func(s string) string { return s }, want: "x\n"},
		"text on both sides": {
			original: "x\n", block: b, live: func(s string) string { return "top\n" + s + "end" }, want: "top\nx\nend",
		},
		"text of a person that names the block": {
			original: "x\n", block: b, live: func(s string) string { return "# about wskit-x\n" + s }, want: "# about wskit-x\nx\n",
		},
		"no last line break": {original: "x", block: b, live: func(s string) string { return "top\n" + s }, want: "top\nx"},
		"no last line break, and text after": {
			original: "x", block: b, live: func(s string) string { return s + "end" }, want: "x\nend",
		},
		"block gone": {original: "x\n", block: b, live: func(string) string { return "x\nmine\n" }, want: "x\nmine\n"},
		// The journal proves a block that this version would write in another way.
		"block of an older version": {
			original: "x\n", block: older, live: func(s string) string { return s + "end\n" }, want: "x\nend\n",
		},
		"block replaced by a later run": {
			original: "x\n", found: put("x\n", older) + "mine\n", block: b, live: func(s string) string { return "top\n" + s }, want: "top\nx\nmine\n",
		},
		"changed": {
			original: "x\n", block: b, live: func(s string) string { return strings.Replace(s, "b=2", "b=3", 1) },
			reason: "lines 2 to 5, the block of the kit, are not as the kit wrote them; the first difference is in line 4",
		},
		"changed block of an older version": {
			original: "x\n", block: older, live: func(s string) string { return strings.Replace(s, "a=0", "a=3", 1) },
			reason: "lines 2 to 4, the block of the kit, are not as the kit wrote them",
		},
		"a text editor changed the line breaks": {
			original: "x\n", block: b, live: func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") },
			reason: "Look at lines 2, 5",
		},
		"marks in the wrong order": {
			original: "x\n", block: b, live: func(string) string { return b.End + "\n" + b.Begin + "\n" }, reason: "Look at lines 1, 2",
		},
		"marks gone": {
			original: "x\n", block: b, live: func(string) string { return "x\na=1\nb=2\n" }, reason: "its content is still there from line 2 on",
		},
		"block from before the journal": {
			original: put("x\n", older), block: b, live: func(s string) string { return s + "end\n" }, reason: "already held this block before the first run",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			found := tc.found
			if found == "" {
				found = tc.original
			}
			left := put(found, tc.block)
			live := tc.live(left)
			cut, reason := cutBlock(live, wrote{original: tc.original, found: found, left: digest([]byte(left))}, b)
			if tc.reason != "" {
				if !strings.Contains(reason, tc.reason) || cut != (blockCut{}) {
					t.Fatalf("cutBlock = %+v, %q; want the reason %q", cut, reason, tc.reason)
				}
				return
			}
			if reason != "" || cut.rest != tc.want {
				t.Fatalf("cutBlock = %q, %q; want %q", cut.rest, reason, tc.want)
			}
			if cut.last > 0 {
				lines := strings.Split(live, "\n")
				if lines[cut.first-1] != b.Begin || lines[cut.last-1] != b.End {
					t.Fatalf("lines %d to %d are not the block in %q", cut.first, cut.last, live)
				}
			}
		})
	}
}
