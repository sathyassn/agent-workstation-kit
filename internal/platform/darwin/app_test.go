package darwin_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	testBundleID = "com.example.manager"
	testTeamID   = "ABCDE12345"
)

func TestParseSessionPS(t *testing.T) {
	t.Parallel()
	out := "    1     0     0   0  31 12-03:04:05 ??       /sbin/launchd\n" +
		"  400     1   501   0  46    02:05:09 ??       /Applications/My App.app/Contents/MacOS/My App\n" +
		"  401   400     0   0  31       00:07 ttys003  login\n" +
		"  402   401   501   5  20       00:07 ttys003  -/bin/zsh\n\n"
	got, err := darwin.ParseSessionPS(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []darwin.SessionProcess{
		{PID: 1, Priority: 31, Age: 12*24*time.Hour + 3*time.Hour + 4*time.Minute + 5*time.Second, Path: "/sbin/launchd"},
		{PID: 400, PPID: 1, UID: 501, Priority: 46, Age: 2*time.Hour + 5*time.Minute + 9*time.Second, Path: "/Applications/My App.app/Contents/MacOS/My App"},
		{PID: 401, PPID: 400, Priority: 31, Age: 7 * time.Second, TTY: "ttys003", Path: "login"},
		{PID: 402, PPID: 401, UID: 501, Nice: 5, Priority: 20, Age: 7 * time.Second, TTY: "ttys003", Path: "-/bin/zsh"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	for _, bad := range []string{
		"1 0 0 0 31 00:01 ??",
		"x 0 0 0 31 00:01 ?? /sbin/launchd",
		"1 0 0 0 31 7 ?? /sbin/launchd",
		"1 0 0 0 31 aa:01 ?? /sbin/launchd",
		"1 0 0 0 31 x-01:01:01 ?? /sbin/launchd",
	} {
		if _, err := darwin.ParseSessionPS(bad); !errors.Is(err, darwin.ErrAppTool) {
			t.Errorf("%q: %v, want ErrAppTool", bad, err)
		}
	}
	// Arguments and the environment can hold secrets, so ps is never asked
	// for them.
	argv := strings.Join(darwin.SessionPSArgv(), " ")
	for _, field := range []string{"args", "command", "-E", "eww"} {
		if strings.Contains(argv, field) {
			t.Errorf("ps is asked for %s: %s", field, argv)
		}
	}
}

func TestDownloadAllowsHTTPSOnly(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{}
	tools := darwin.AppTools{Runner: r}
	if err := tools.Download(t.Context(), "http://example.com/a.zip", "/tmp/a.zip", 10); !errors.Is(err, darwin.ErrAppTool) || len(r.argvs) != 0 {
		t.Fatalf("http address: err=%v calls=%v", err, r.argvs)
	}
	if err := tools.Download(t.Context(), "https://example.com/a.zip", "/tmp/a.zip", 10); err != nil {
		t.Fatal(err)
	}
	argv := r.argvs[0]
	// -q must come first, or curl reads the account's settings file.
	if argv[0] != "/usr/bin/curl" || argv[1] != "-q" {
		t.Fatalf("argv = %v", argv)
	}
	for _, pair := range [][2]string{
		{"--proto", "=https"}, {"--proto-redir", "=https"}, {"--max-filesize", "10"},
		{"--output", "/tmp/a.zip"}, {"--url", "https://example.com/a.zip"},
	} {
		i := slices.Index(argv, pair[0])
		if i < 0 || i+1 >= len(argv) || argv[i+1] != pair[1] {
			t.Errorf("%s is not %s in %v", pair[0], pair[1], argv)
		}
	}
}

func TestCheckAppNeedsBothAnswers(t *testing.T) {
	t.Parallel()
	const app = "/tmp/My App.app"
	r := &fakeRunner{}
	if err := (darwin.AppTools{Runner: r}).CheckApp(t.Context(), app, testBundleID, testTeamID); err != nil {
		t.Fatal(err)
	}
	if len(r.argvs) != 2 || r.argvs[0][0] != "/usr/bin/codesign" || r.argvs[1][0] != "/usr/sbin/spctl" {
		t.Fatalf("calls = %v", r.argvs)
	}
	req := strings.Join(r.argvs[0], " ")
	for _, want := range []string{"--verify", "--deep", "--strict", `identifier "` + testBundleID + `"`, `[subject.OU] = "` + testTeamID + `"`, "anchor apple generic"} {
		if !strings.Contains(req, want) {
			t.Errorf("codesign call lacks %q: %s", want, req)
		}
	}
	for _, refusing := range []string{"/usr/bin/codesign", "/usr/sbin/spctl"} {
		r := &fakeRunner{fail: refusing}
		if err := (darwin.AppTools{Runner: r}).CheckApp(t.Context(), app, testBundleID, testTeamID); !errors.Is(err, darwin.ErrAppIdentity) {
			t.Errorf("%s refused, but CheckApp = %v", refusing, err)
		}
	}
	for _, bad := range [][2]string{{`x" or anchor apple`, testTeamID}, {testBundleID, `A" or "B`}, {"", testTeamID}, {testBundleID, ""}} {
		if _, err := darwin.DeveloperIDRequirement(bad[0], bad[1]); !errors.Is(err, darwin.ErrAppIdentity) {
			t.Errorf("requirement for %q: %v", bad, err)
		}
	}
}

func TestAppVersion(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{out: "1.2.3\n"}
	v, err := darwin.AppTools{Runner: r}.AppVersion(t.Context(), "/tmp/My App.app")
	if err != nil || v != "1.2.3" {
		t.Fatalf("version = %q, %v", v, err)
	}
	if last := r.argvs[0][len(r.argvs[0])-1]; last != "/tmp/My App.app/Contents/Info.plist" {
		t.Fatalf("read %s", last)
	}
}

func TestRenderAppStartEntry(t *testing.T) {
	t.Parallel()
	data, err := darwin.RenderAppStartEntry("Written by a test.", "wskit.manager", "/made/up/a&b/Applications/My App.app", testBundleID)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{
		"<!-- Written by a test. -->",
		"<key>Label</key><string>wskit.manager</string>",
		"<string>/usr/bin/open</string>\n<string>-g</string>\n<string>/made/up/a&amp;b/Applications/My App.app</string>",
		"<key>AssociatedBundleIdentifiers</key><string>" + testBundleID + "</string>",
		"<key>RunAtLoad</key><true/>",
		"<key>KeepAlive</key><false/>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("entry lacks %q:\n%s", want, got)
		}
	}
	// Normal priority: nothing in the entry lowers it.
	for _, bad := range []string{"taskpolicy", "nice", "Nice", "ProcessType", "LowPriority", "WSKIT_AGENT_PLACED"} {
		if strings.Contains(got, bad) {
			t.Errorf("entry contains %q:\n%s", bad, got)
		}
	}
	for _, bad := range [][4]string{
		{"", "com.example", "/Applications/A.app", testBundleID},
		{"", "wskit.a", "Applications/A.app", testBundleID},
		{"", "wskit.a", "/Applications/../A.app", testBundleID},
		{"", "wskit.a", "/Applications/A", testBundleID},
		{"", "wskit.a", "/Applications/A.app", "a b"},
		{"a -- b", "wskit.a", "/Applications/A.app", testBundleID},
	} {
		if _, err := darwin.RenderAppStartEntry(bad[0], bad[1], bad[2], bad[3]); !errors.Is(err, darwin.ErrStartEntry) {
			t.Errorf("%q: %v, want ErrStartEntry", bad, err)
		}
	}
}
