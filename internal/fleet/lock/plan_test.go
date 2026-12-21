package lock

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPlanHappyPathRecordsOrder(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	p, fv, calls := newTracedPlanner(nil)
	plan, err := p.Plan(context.Background(), f.request())
	if err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	if plan.From != "1.0.0-alpha.1" || plan.To != "1.0.0-alpha.2" || plan.Binary != testBinary {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.BinarySHA256 != sumHex(binaryContent(testBinary, "1.0.0-alpha.2")) {
		t.Fatalf("plan.BinarySHA256 = %q", plan.BinarySHA256)
	}
	verify, parse, hash := calls.index(stepFakeVerify), calls.index(stepParseSums), calls.index(stepHashBinary)
	if verify < 0 || parse < 0 || hash < 0 || verify >= parse || parse >= hash {
		t.Fatalf("steps = %v, want verify, then parse, then hash", calls.all())
	}
	reqs := fv.requests()
	if len(reqs) != 1 {
		t.Fatalf("verifier calls = %d, want 1", len(reqs))
	}
	got := reqs[0]
	if got.Identity != "wskit-release" || got.Namespace != "wskit-release-v1.0.0-alpha.2" {
		t.Fatalf("verify identity, namespace = %q, %q", got.Identity, got.Namespace)
	}
	if string(got.Message) != sumsFor("1.0.0-alpha.2") {
		t.Fatalf("verify message = %q, want the SHA256SUMS bytes", got.Message)
	}
	if string(got.Signature) != "placeholder signature\n" {
		t.Fatalf("verify signature = %q", got.Signature)
	}
	if string(got.AllowedSigners) != placeholderSigner {
		t.Fatalf("verify signers = %q, want the fleet's file", got.AllowedSigners)
	}
	if f.lockContent(t) != "1.0.0-alpha.1\n" {
		t.Fatal("Plan changed kit.lock")
	}
}

// AC-2: a signature that does not verify refuses, and SHA256SUMS is never
// parsed and the binary never hashed.
func TestPlanRefusesBadSignatureBeforeChecksums(t *testing.T) {
	cases := []struct {
		name string
		sums string
	}{
		{name: "well-formed sums", sums: ""},
		{name: "malformed sums", sums: "not a checksum line\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
			if tc.sums != "" {
				writeFile(t, filepath.Join(f.release, SumsFileName), tc.sums)
			}
			bad := errors.New("signature rejected")
			p, _, calls := newTracedPlanner(bad)
			plan, err := p.Plan(context.Background(), f.request())
			if !errors.Is(err, ErrSignature) || !errors.Is(err, bad) || plan != nil {
				t.Fatalf("Plan() = %v, %v, want nil and %v", plan, err, ErrSignature)
			}
			if errors.Is(err, ErrChecksums) {
				t.Fatalf("Plan() = %v: SHA256SUMS was judged before the signature", err)
			}
			if calls.has(stepParseSums) || calls.has(stepHashBinary) {
				t.Fatalf("steps after a bad signature = %v, want no parse and no hash", calls.all())
			}
			if f.lockContent(t) != "1.0.0-alpha.1\n" {
				t.Fatal("kit.lock changed after a refusal")
			}
		})
	}
}

// AC-2: SHA256SUMS is parsed strictly.
func TestPlanRefusesBadChecksums(t *testing.T) {
	good := sumHex(binaryContent(testBinary, "1.0.0-alpha.2"))
	other := sumHex(binaryContent("wskit-linux-amd64", "1.0.0-alpha.2"))
	tests := []struct {
		name    string
		sums    string
		wantErr error
	}{
		{name: "empty", sums: "", wantErr: ErrChecksums},
		{name: "no trailing newline", sums: good + "  " + testBinary, wantErr: ErrChecksums},
		{name: "one space", sums: good + " " + testBinary + "\n", wantErr: ErrChecksums},
		{name: "binary mode marker", sums: good + " *" + testBinary + "\n", wantErr: ErrChecksums},
		{name: "short hash", sums: good[:63] + "  " + testBinary + "\n", wantErr: ErrChecksums},
		{name: "upper-case hash", sums: strings.ToUpper(good) + "  " + testBinary + "\n", wantErr: ErrChecksums},
		{name: "non-hex hash", sums: "g" + good[1:] + "  " + testBinary + "\n", wantErr: ErrChecksums},
		{name: "blank line", sums: good + "  " + testBinary + "\n\n", wantErr: ErrChecksums},
		{name: "carriage return", sums: good + "  " + testBinary + "\r\n", wantErr: ErrChecksums},
		{name: "trailing space", sums: good + "  " + testBinary + " \n", wantErr: ErrChecksums},
		{name: "duplicate name", sums: good + "  " + testBinary + "\n" + good + "  " + testBinary + "\n", wantErr: ErrChecksums},
		{name: "unknown name", sums: good + "  " + testBinary + "\n" + good + "  wskit-windows-amd64\n", wantErr: ErrChecksums},
		{name: "path name", sums: good + "  ./" + testBinary + "\n", wantErr: ErrChecksums},
		{name: "binary not listed", sums: other + "  wskit-linux-amd64\n", wantErr: ErrChecksums},
		{name: "hash differs", sums: other + "  " + testBinary + "\n", wantErr: ErrChecksumMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
			writeFile(t, filepath.Join(f.release, SumsFileName), tc.sums)
			p, _, calls := newTracedPlanner(nil)
			plan, err := p.Plan(context.Background(), f.request())
			if !errors.Is(err, tc.wantErr) || plan != nil {
				t.Fatalf("Plan() = %v, %v, want nil and %v", plan, err, tc.wantErr)
			}
			if calls.index(stepFakeVerify) < 0 || calls.index(stepFakeVerify) > calls.index(stepParseSums) {
				t.Fatalf("steps = %v, want the signature verified before SHA256SUMS is parsed", calls.all())
			}
		})
	}
}

func TestPlanRefusesChangedBinary(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	writeFile(t, filepath.Join(f.release, testBinary), "tampered\n")
	p, _, _ := newTracedPlanner(nil)
	if _, err := p.Plan(context.Background(), f.request()); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("Plan() = %v, want %v", err, ErrChecksumMismatch)
	}
}

func TestPlanRefusesBadRequest(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	tests := []struct {
		name string
		edit func(*Request)
	}{
		{name: "unknown binary", edit: func(r *Request) { r.Binary = "wskit-windows-amd64" }},
		{name: "binary as a path", edit: func(r *Request) { r.Binary = "../" + testBinary }},
		{name: "no binary", edit: func(r *Request) { r.Binary = "" }},
		{name: "no fleet root", edit: func(r *Request) { r.FleetRoot = "" }},
		{name: "no release folder", edit: func(r *Request) { r.ReleaseDir = "" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := f.request()
			tc.edit(&req)
			p, _, _ := newTracedPlanner(nil)
			if _, err := p.Plan(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("Plan() = %v, want %v", err, ErrInvalidRequest)
			}
		})
	}
	t.Run("no verifier", func(t *testing.T) {
		p := &Planner{}
		if _, err := p.Plan(context.Background(), f.request()); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("Plan() = %v, want %v", err, ErrInvalidRequest)
		}
	})
}

func TestPlanRefusesLinkedReleaseFiles(t *testing.T) {
	for _, name := range []string{SumsFileName, SignatureFileName, testBinary} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
			path := filepath.Join(f.release, name)
			moved := filepath.Join(t.TempDir(), name)
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, path); err != nil {
				t.Fatal(err)
			}
			p, _, _ := newTracedPlanner(nil)
			if _, err := p.Plan(context.Background(), f.request()); !errors.Is(err, ErrNotRegular) {
				t.Fatalf("Plan() = %v, want %v", err, ErrNotRegular)
			}
		})
	}
}

// AC-3: the signer comes only from the fleet's policy/allowed_signers.
func TestPlanSignerFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr error
	}{
		{name: "comments and blanks around one line", content: "# release key\n\n" + placeholderSigner + "\n"},
		{name: "no comment field", content: "wskit-release ssh-ed25519 AAAAplaceholdernotakey\n"},
		{name: "empty", content: "", wantErr: ErrSignerFile},
		{name: "only comments", content: "# nothing here\n", wantErr: ErrSignerFile},
		{name: "two principal lines", content: placeholderSigner + placeholderSigner, wantErr: ErrSignerFile},
		{name: "two different keys", content: placeholderSigner + "wskit-release ssh-ed25519 AAAAsecondplaceholder\n", wantErr: ErrSignerFile},
		{name: "other principal", content: "someone ssh-ed25519 AAAAplaceholdernotakey\n", wantErr: ErrSignerFile},
		{name: "wildcard principal", content: "* ssh-ed25519 AAAAplaceholdernotakey\n", wantErr: ErrSignerFile},
		{name: "principal list", content: "wskit-release,other ssh-ed25519 AAAAplaceholdernotakey\n", wantErr: ErrSignerFile},
		{name: "extra principal line", content: placeholderSigner + "other ssh-ed25519 AAAAplaceholdernotakey\n", wantErr: ErrSignerFile},
		{name: "options field", content: "wskit-release namespaces=\"x\" ssh-ed25519 AAAAplaceholdernotakey\n", wantErr: ErrSignerFile},
		{name: "no key", content: "wskit-release ssh-ed25519\n", wantErr: ErrSignerFile},
		{name: "principal only", content: "wskit-release\n", wantErr: ErrSignerFile},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
			writeFile(t, filepath.Join(f.fleet, SignersPath), tc.content)
			p, fv, calls := newTracedPlanner(nil)
			plan, err := p.Plan(context.Background(), f.request())
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Plan() = %v", err)
				}
				if got := fv.requests()[0].AllowedSigners; string(got) != tc.content {
					t.Fatalf("verifier signers = %q, want the fleet file", got)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) || plan != nil {
				t.Fatalf("Plan() = %v, %v, want nil and %v", plan, err, tc.wantErr)
			}
			if calls.has(stepFakeVerify) {
				t.Fatalf("verifier ran with a bad signer file: %v", calls.all())
			}
		})
	}
}

func TestPlanSignerFileMissingOrLinked(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		if err := os.Remove(filepath.Join(f.fleet, SignersPath)); err != nil {
			t.Fatal(err)
		}
		p, _, calls := newTracedPlanner(nil)
		_, err := p.Plan(context.Background(), f.request())
		if !errors.Is(err, ErrSignerFile) || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Plan() = %v, want %v and %v", err, ErrSignerFile, fs.ErrNotExist)
		}
		if calls.has(stepFakeVerify) {
			t.Fatal("verifier ran without a signer file")
		}
	})
	t.Run("link", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		path := filepath.Join(f.fleet, SignersPath)
		target := filepath.Join(t.TempDir(), "allowed_signers")
		writeFile(t, target, placeholderSigner)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		p, _, calls := newTracedPlanner(nil)
		_, err := p.Plan(context.Background(), f.request())
		if !errors.Is(err, ErrSignerFile) || !errors.Is(err, ErrNotRegular) {
			t.Fatalf("Plan() = %v, want %v and %v", err, ErrSignerFile, ErrNotRegular)
		}
		if calls.has(stepFakeVerify) {
			t.Fatal("verifier ran with a linked signer file")
		}
	})
}

// AC-3: signer files and keys shipped with the release are never read.
func TestPlanIgnoresReleaseShippedSigner(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	shipped := "wskit-release ssh-ed25519 AAAAshippedwiththerelease\n"
	writeFile(t, filepath.Join(f.release, "allowed_signers"), shipped)
	writeFile(t, filepath.Join(f.release, "release-key.pub"), "ssh-ed25519 AAAAshippedwiththerelease\n")
	writeFile(t, filepath.Join(f.release, "policy", "allowed_signers"), shipped)
	p, fv, _ := newTracedPlanner(nil)
	if _, err := p.Plan(context.Background(), f.request()); err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	if got := string(fv.requests()[0].AllowedSigners); got != placeholderSigner {
		t.Fatalf("verifier signers = %q, want only the fleet's pinned signer", got)
	}
}

// AC-5: Apply writes exactly the new version line and leaves no temp file.
func TestApplyWritesNewVersion(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	if err := os.Chmod(filepath.Join(f.fleet, LockFileName), 0o400); err != nil {
		t.Fatal(err)
	}
	before := fleetEntries(t, f.fleet)
	p, _, _ := newTracedPlanner(nil)
	plan, err := p.Plan(context.Background(), f.request())
	if err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	if err := p.Apply(context.Background(), plan); err != nil {
		t.Fatalf("Apply() = %v", err)
	}
	if got := f.lockContent(t); got != "1.0.0-alpha.2\n" {
		t.Fatalf("kit.lock = %q, want %q", got, "1.0.0-alpha.2\n")
	}
	if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
		t.Fatalf("fleet entries = %v, want %v (no temp file)", after, before)
	}
	info, err := os.Lstat(filepath.Join(f.fleet, LockFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o400 {
		t.Fatalf("kit.lock mode = %v, want a regular file with mode 0400", info.Mode())
	}
	if got, err := Read(f.fleet); err != nil || got != "1.0.0-alpha.2" {
		t.Fatalf("Read() after apply = %q, %v", got, err)
	}
	if err := p.Apply(context.Background(), plan); !errors.Is(err, ErrChangedSincePlan) {
		t.Fatalf("second Apply() of the same plan = %v, want %v", err, ErrChangedSincePlan)
	}
}

// AC-5: Apply refuses when kit.lock or any release file changed after Plan.
func TestApplyRefusesChangesSincePlan(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, f fixture)
	}{
		{name: "kit.lock", change: func(t *testing.T, f fixture) {
			writeFile(t, filepath.Join(f.fleet, LockFileName), "1.0.0-alpha.3\n")
		}},
		{name: "kit.lock same version reformatted", change: func(t *testing.T, f fixture) {
			writeFile(t, filepath.Join(f.fleet, LockFileName), "1.0.0-alpha.1")
		}},
		{name: "kit.lock removed", change: func(t *testing.T, f fixture) {
			if err := os.Remove(filepath.Join(f.fleet, LockFileName)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "signer file", change: func(t *testing.T, f fixture) {
			writeFile(t, filepath.Join(f.fleet, SignersPath), "wskit-release ssh-ed25519 AAAAsecondplaceholder\n")
		}},
		{name: "SHA256SUMS", change: func(t *testing.T, f fixture) {
			lines := strings.SplitAfter(sumsFor("1.0.0-alpha.2"), "\n")
			writeFile(t, filepath.Join(f.release, SumsFileName), lines[1]+lines[0]+lines[2])
		}},
		{name: "signature", change: func(t *testing.T, f fixture) {
			writeFile(t, filepath.Join(f.release, SignatureFileName), "another signature\n")
		}},
		{name: "binary", change: func(t *testing.T, f fixture) {
			writeFile(t, filepath.Join(f.release, testBinary), "swapped after the plan\n")
		}},
		{name: "binary replaced by a link", change: func(t *testing.T, f fixture) {
			path := filepath.Join(f.release, testBinary)
			moved := filepath.Join(t.TempDir(), testBinary)
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, path); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
			p, _, _ := newTracedPlanner(nil)
			plan, err := p.Plan(context.Background(), f.request())
			if err != nil {
				t.Fatalf("Plan() = %v", err)
			}
			lockPath := filepath.Join(f.fleet, LockFileName)
			tc.change(t, f)
			var before string
			if b, err := os.ReadFile(lockPath); err == nil { // #nosec G304 -- test path under t.TempDir
				before = string(b)
			}
			entries := fleetEntries(t, f.fleet)
			if err := p.Apply(context.Background(), plan); !errors.Is(err, ErrChangedSincePlan) {
				t.Fatalf("Apply() = %v, want %v", err, ErrChangedSincePlan)
			}
			var after string
			if b, err := os.ReadFile(lockPath); err == nil { // #nosec G304 -- test path under t.TempDir
				after = string(b)
			}
			if after != before {
				t.Fatalf("kit.lock = %q after a refused apply, want %q", after, before)
			}
			if got := fleetEntries(t, f.fleet); !slices.Equal(got, entries) {
				t.Fatalf("fleet entries = %v, want %v", got, entries)
			}
		})
	}
}

// AC-5: Apply refuses when only kit.lock's permissions changed after Plan,
// and leaves the new permissions and the content as they are.
func TestApplyRefusesLockModeChangeSincePlan(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	lockPath := filepath.Join(f.fleet, LockFileName)
	p, _, _ := newTracedPlanner(nil)
	plan, err := p.Plan(context.Background(), f.request())
	if err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	if err := os.Chmod(lockPath, 0o400); err != nil {
		t.Fatal(err)
	}
	before := f.lockContent(t)
	entries := fleetEntries(t, f.fleet)
	if err := p.Apply(context.Background(), plan); !errors.Is(err, ErrChangedSincePlan) {
		t.Fatalf("Apply() = %v, want %v", err, ErrChangedSincePlan)
	}
	if after := f.lockContent(t); after != before {
		t.Fatalf("kit.lock = %q after a refused apply, want %q", after, before)
	}
	info, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Fatalf("kit.lock mode = %v after a refused apply, want 0400", info.Mode().Perm())
	}
	if got := fleetEntries(t, f.fleet); !slices.Equal(got, entries) {
		t.Fatalf("fleet entries = %v, want %v", got, entries)
	}
}

// AC-5: a failed write leaves kit.lock unchanged and no temp file.
func TestApplyWriteFailureWritesNothing(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	p, _, _ := newTracedPlanner(nil)
	plan, err := p.Plan(context.Background(), f.request())
	if err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	injected := errors.New("injected write failure")
	var tempSeen string
	p.beforeRename = func(tmp string) error {
		tempSeen = tmp
		if got := readFile(t, tmp); got != "1.0.0-alpha.2\n" {
			t.Errorf("temp file = %q before rename", got)
		}
		return injected
	}
	before := fleetEntries(t, f.fleet)
	if err := p.Apply(context.Background(), plan); !errors.Is(err, injected) {
		t.Fatalf("Apply() = %v, want %v", err, injected)
	}
	if tempSeen == "" || filepath.Dir(tempSeen) != f.fleet {
		t.Fatalf("temp file %q, want one in the fleet root", tempSeen)
	}
	if _, err := os.Lstat(tempSeen); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("temp file still present: %v", err)
	}
	if got := f.lockContent(t); got != "1.0.0-alpha.1\n" {
		t.Fatalf("kit.lock = %q after a failed write", got)
	}
	if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
		t.Fatalf("fleet entries = %v, want %v", after, before)
	}
}

func TestApplyReadOnlyFleetWritesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions; the injected failure test covers this path")
	}
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	p, _, _ := newTracedPlanner(nil)
	plan, err := p.Plan(context.Background(), f.request())
	if err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	if err := os.Chmod(f.fleet, 0o500); err != nil { // #nosec G302 -- a read-only test folder, made writable again at cleanup
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.fleet, 0o700) }) // #nosec G302 -- restores the test folder for cleanup
	before := fleetEntries(t, f.fleet)
	if err := p.Apply(context.Background(), plan); err == nil {
		t.Fatal("Apply() into a read-only fleet root succeeded")
	}
	if got := f.lockContent(t); got != "1.0.0-alpha.1\n" {
		t.Fatalf("kit.lock = %q after a failed write", got)
	}
	if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
		t.Fatalf("fleet entries = %v, want %v", after, before)
	}
}

// AC-5: Apply refuses a plan Plan did not make, and a cancelled context.
func TestApplyRefusesForeignPlanAndCancel(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	p, _, _ := newTracedPlanner(nil)
	forged := &Plan{FleetRoot: f.fleet, ReleaseDir: f.release, Binary: testBinary, From: "1.0.0-alpha.1", To: "9.9.9"}
	if err := p.Apply(context.Background(), forged); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Apply(forged) = %v, want %v", err, ErrInvalidRequest)
	}
	if err := p.Apply(context.Background(), nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Apply(nil) = %v, want %v", err, ErrInvalidRequest)
	}
	plan, err := p.Plan(context.Background(), f.request())
	if err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	edited := *plan
	edited.To = "9.9.9"
	if err := p.Apply(context.Background(), &edited); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Apply(edited plan) = %v, want %v", err, ErrInvalidRequest)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Apply(ctx, plan); !errors.Is(err, context.Canceled) {
		t.Fatalf("Apply(cancelled) = %v, want %v", err, context.Canceled)
	}
	if got := f.lockContent(t); got != "1.0.0-alpha.1\n" {
		t.Fatalf("kit.lock = %q", got)
	}
}

// AC-5: every Plan refusal leaves kit.lock and the fleet root untouched.
func TestPlanRefusalsWriteNothing(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	writeFile(t, filepath.Join(f.release, SumsFileName), "broken\n")
	before := fleetEntries(t, f.fleet)
	p, _, _ := newTracedPlanner(nil)
	if _, err := p.Plan(context.Background(), f.request()); err == nil {
		t.Fatal("Plan() accepted a broken SHA256SUMS")
	}
	if got := f.lockContent(t); got != "1.0.0-alpha.1\n" {
		t.Fatalf("kit.lock = %q", got)
	}
	if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
		t.Fatalf("fleet entries = %v, want %v", after, before)
	}
}

// longVersion returns a valid version whose kit.lock line, with its newline,
// is exactly lineBytes long.
func longVersion(t *testing.T, lineBytes int) string {
	t.Helper()
	const prefix = "1.0.0-"
	v := prefix + strings.Repeat("b", lineBytes-1-len(prefix))
	if err := validVersion(v); err != nil {
		t.Fatalf("longVersion(%d) = %q is not valid: %v", lineBytes, v, err)
	}
	return v
}

// A target whose kit.lock line is at the limit plans, applies and reads back;
// one byte over is refused at Plan, before anything is read or written.
func TestPlanVersionLineLimit(t *testing.T) {
	t.Run("exactly the limit", func(t *testing.T) {
		v := longVersion(t, maxLockBytes)
		f := newFixture(t, "1.0.0-alpha.1", v)
		p, _, _ := newTracedPlanner(nil)
		plan, err := p.Plan(context.Background(), f.request())
		if err != nil {
			t.Fatalf("Plan() = %v", err)
		}
		if err := p.Apply(context.Background(), plan); err != nil {
			t.Fatalf("Apply() = %v", err)
		}
		if got := f.lockContent(t); got != v+"\n" || len(got) != maxLockBytes {
			t.Fatalf("kit.lock = %d bytes, want the %d-byte line", len(got), maxLockBytes)
		}
		if got, err := Read(f.fleet); err != nil || got != v {
			t.Fatalf("Read() after apply = %q, %v, want the longest allowed version", got, err)
		}
	})
	t.Run("one byte over", func(t *testing.T) {
		v := longVersion(t, maxLockBytes+1)
		f := newFixture(t, "1.0.0-alpha.1", v)
		before := fleetEntries(t, f.fleet)
		p, _, calls := newTracedPlanner(nil)
		plan, err := p.Plan(context.Background(), f.request())
		if !errors.Is(err, ErrVersionTooLong) || plan != nil {
			t.Fatalf("Plan() returned a plan: %t, error %v; want no plan and %v", plan != nil, err, ErrVersionTooLong)
		}
		if calls.has(stepReadSigner) || calls.has(stepFakeVerify) {
			t.Fatalf("steps after a too-long version = %v, want none past the move check", calls.all())
		}
		if got := f.lockContent(t); got != "1.0.0-alpha.1\n" {
			t.Fatalf("kit.lock = %q after a refusal", got)
		}
		if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
			t.Fatalf("fleet entries = %v, want %v", after, before)
		}
	})
}

// Apply has two failure outcomes. A failure at any step up to and including
// the rename leaves kit.lock unchanged and does not match ErrNotDurable; a
// folder sync failure after the rename leaves the new version in kit.lock and
// matches ErrNotDurable.
func TestApplyFailureOutcomes(t *testing.T) {
	const beforeRenameSeam = "before-rename"
	tests := []struct {
		step       string
		notDurable bool
	}{
		{step: writeTemp},
		{step: writeChmodTemp},
		{step: writeSyncTemp},
		{step: writeCloseTemp},
		{step: beforeRenameSeam},
		{step: writeRename},
		{step: writeSyncFolder, notDurable: true},
	}
	for _, tc := range tests {
		t.Run(tc.step, func(t *testing.T) {
			f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
			p, _, _ := newTracedPlanner(nil)
			plan, err := p.Plan(context.Background(), f.request())
			if err != nil {
				t.Fatalf("Plan() = %v", err)
			}
			injected := errors.New("injected " + tc.step + " failure")
			if tc.step == beforeRenameSeam {
				p.beforeRename = func(string) error { return injected }
			} else {
				p.failWrite = func(step string) error {
					if step == tc.step {
						return injected
					}
					return nil
				}
			}
			before := fleetEntries(t, f.fleet)
			err = p.Apply(context.Background(), plan)
			if !errors.Is(err, injected) {
				t.Fatalf("Apply() = %v, want the injected failure", err)
			}
			if got := errors.Is(err, ErrNotDurable); got != tc.notDurable {
				t.Fatalf("errors.Is(Apply(), ErrNotDurable) = %t, want %t: %v", got, tc.notDurable, err)
			}
			want := "1.0.0-alpha.1\n"
			if tc.notDurable {
				want = "1.0.0-alpha.2\n"
			}
			if got := f.lockContent(t); got != want {
				t.Fatalf("kit.lock = %q, want %q", got, want)
			}
			if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
				t.Fatalf("fleet entries = %v, want %v (no temp file)", after, before)
			}
		})
	}
}

// AC-2: the SHA256SUMS bytes the signature is verified over are the bytes
// parsed. The file on disk is replaced after the verify and before the parse;
// the replacement has no effect on the plan.
func TestPlanParsesTheVerifiedBytes(t *testing.T) {
	other := sumHex(binaryContent("wskit-linux-amd64", "1.0.0-alpha.2"))
	tests := []struct {
		name        string
		replacement string
	}{
		{name: "well-formed, other digest", replacement: other + "  " + testBinary + "\n"},
		{name: "malformed", replacement: "not a checksum line\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
			sumsPath := filepath.Join(f.release, SumsFileName)
			original := readFile(t, sumsPath)
			p, fv, calls := newTracedPlanner(nil)
			swapped := false
			p.trace = func(step string) {
				calls.add(step)
				if step == stepParseSums {
					writeFile(t, sumsPath, tc.replacement)
					swapped = true
				}
			}
			plan, err := p.Plan(context.Background(), f.request())
			if err != nil {
				t.Fatalf("Plan() = %v, want the verified bytes parsed, not the replaced file", err)
			}
			if !swapped || readFile(t, sumsPath) != tc.replacement {
				t.Fatal("SHA256SUMS was not replaced between the verify and the parse")
			}
			if verify, parse := calls.index(stepFakeVerify), calls.index(stepParseSums); verify < 0 || verify > parse {
				t.Fatalf("steps = %v, want the verify before the parse", calls.all())
			}
			if got := string(fv.requests()[0].Message); got != original {
				t.Fatalf("verified bytes = %q, want the original SHA256SUMS", got)
			}
			if plan.BinarySHA256 != sumHex(binaryContent(testBinary, "1.0.0-alpha.2")) {
				t.Fatalf("plan.BinarySHA256 = %q, want the digest the verified bytes list", plan.BinarySHA256)
			}
			if err := p.Apply(context.Background(), plan); !errors.Is(err, ErrChangedSincePlan) {
				t.Fatalf("Apply() = %v, want %v for the replaced SHA256SUMS", err, ErrChangedSincePlan)
			}
		})
	}
}

// tryMoveLock tries the move lock on dir from a new descriptor. It reports
// whether another descriptor holds it, and leaves the lock free if it took it.
func tryMoveLock(dir string) (held bool, err error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	switch err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); {
	case errors.Is(err, unix.EWOULDBLOCK):
		return true, nil
	case err != nil:
		return false, err
	}
	return false, unix.Flock(fd, unix.LOCK_UN)
}

// waitTimeout bounds every wait on a channel in the move-lock tests, so a
// regression fails the test instead of hanging it.
const waitTimeout = 10 * time.Second

// holdMoveLock takes the move lock on dir from a new descriptor, as another
// process would, and returns the function that releases it.
func holdMoveLock(t *testing.T, dir string) func() {
	t.Helper()
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("hold the move lock on %s: %v", dir, err)
	}
	var once sync.Once
	release := func() { once.Do(func() { _ = unix.Close(fd) }) }
	t.Cleanup(release)
	return release
}

// applyBounded runs a contender Apply (or lock probe) in a goroutine and waits
// up to timeout for it to return. If it blocks past timeout, onTimeout is
// called so the lock holder releases or resumes, and applyBounded joins the
// worker before returning so fixture cleanup never races with a live goroutine.
func applyBounded(t *testing.T, timeout time.Duration, onTimeout func(), run func() error) (timedOut bool, err error) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- run()
	}()
	select {
	case err = <-done:
		return false, err
	case <-time.After(timeout):
		if onTimeout != nil {
			onTimeout()
		}
		select {
		case err = <-done:
			return true, err
		case <-time.After(waitTimeout):
			t.Fatalf("contender did not exit within %s after holder was released", waitTimeout)
			return true, nil
		}
	}
}

// AC-1: while another holder has the move lock on the fleet root, Apply
// refuses at once with ErrMoveInProgress, leaves kit.lock byte-identical and
// leaves no temp file.
func TestApplyRefusesWhileMoveLockHeld(t *testing.T) {
	t.Run("lock held by another descriptor", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		p, _, calls := newTracedPlanner(nil)
		plan, err := p.Plan(context.Background(), f.request())
		if err != nil {
			t.Fatalf("Plan() = %v", err)
		}
		release := holdMoveLock(t, f.fleet)
		before := fleetEntries(t, f.fleet)
		lockBefore := f.lockContent(t)
		timedOut, err := applyBounded(t, waitTimeout, release, func() error {
			return p.Apply(context.Background(), plan)
		})
		if timedOut {
			t.Fatalf("Apply() blocked for %s while move lock was held (after release: %v)", waitTimeout, err)
		}
		if !errors.Is(err, ErrMoveInProgress) {
			t.Fatalf("Apply() = %v, want %v", err, ErrMoveInProgress)
		}
		if !strings.Contains(err.Error(), f.fleet) {
			t.Fatalf("Apply() = %q, want the fleet root named", err)
		}
		if calls.has(stepCheckUnchanged) || calls.has(stepWriteLock) {
			t.Fatalf("steps = %v, want none past the move lock", calls.all())
		}
		if got := f.lockContent(t); got != lockBefore {
			t.Fatalf("kit.lock = %q, want %q", got, lockBefore)
		}
		if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
			t.Fatalf("fleet entries = %v, want %v (no temp file)", after, before)
		}
		release()
		if err := p.Apply(context.Background(), plan); err != nil {
			t.Fatalf("Apply() after the lock was released = %v", err)
		}
		if got := f.lockContent(t); got != "1.0.0-alpha.2\n" {
			t.Fatalf("kit.lock = %q, want %q", got, "1.0.0-alpha.2\n")
		}
	})

	t.Run("first Apply paused before its rename", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		g := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.3")
		first, _, _ := newTracedPlanner(nil)
		firstPlan, err := first.Plan(context.Background(), f.request())
		if err != nil {
			t.Fatalf("first Plan() = %v", err)
		}
		second, _, _ := newTracedPlanner(nil)
		secondPlan, err := second.Plan(context.Background(), Request{
			FleetRoot: f.fleet, ReleaseDir: g.release, Version: "1.0.0-alpha.3", Binary: testBinary,
		})
		if err != nil {
			t.Fatalf("second Plan() = %v", err)
		}
		paused, resume := make(chan struct{}), make(chan struct{})
		var resumeOnce sync.Once
		resumeFirst := func() { resumeOnce.Do(func() { close(resume) }) }
		first.beforeRename = func(string) error {
			close(paused)
			<-resume
			return nil
		}
		firstErr := make(chan error, 1)
		firstDone := make(chan struct{})
		go func() {
			defer close(firstDone)
			firstErr <- first.Apply(context.Background(), firstPlan)
		}()
		// Registered after the fixtures, so it runs before their folders are
		// removed: a failed test never leaves the first Apply blocked.
		t.Cleanup(func() {
			resumeFirst()
			select {
			case <-firstDone:
			case <-time.After(waitTimeout):
				t.Errorf("first Apply() still running %s after it was resumed", waitTimeout)
			}
		})
		select {
		case <-paused:
		case err := <-firstErr:
			t.Fatalf("first Apply() = %v before it paused at its rename", err)
		case <-time.After(waitTimeout):
			t.Fatalf("first Apply() did not pause at its rename within %s", waitTimeout)
		}

		during := fleetEntries(t, f.fleet)
		timedOut, err := applyBounded(t, waitTimeout, resumeFirst, func() error {
			return second.Apply(context.Background(), secondPlan)
		})
		if timedOut {
			t.Fatalf("second Apply() blocked for %s while first Apply held move lock (after resume: %v)", waitTimeout, err)
		}
		if !errors.Is(err, ErrMoveInProgress) {
			t.Errorf("second Apply() = %v, want %v", err, ErrMoveInProgress)
		}
		if got := f.lockContent(t); got != "1.0.0-alpha.1\n" {
			t.Errorf("kit.lock = %q while the first move is paused", got)
		}
		if after := fleetEntries(t, f.fleet); !slices.Equal(during, after) {
			t.Errorf("fleet entries = %v, want %v (no temp file from the second Apply)", after, during)
		}
		resumeFirst()
		select {
		case err := <-firstErr:
			if err != nil {
				t.Fatalf("first Apply() = %v", err)
			}
		case <-time.After(waitTimeout):
			t.Fatalf("first Apply() did not return within %s after it was resumed", waitTimeout)
		}
		if got := f.lockContent(t); got != "1.0.0-alpha.2\n" {
			t.Fatalf("kit.lock = %q, want the first move's %q", got, "1.0.0-alpha.2\n")
		}
	})
}

// Regression test for test bounding: if a contender drops LOCK_NB and blocks
// on flock, applyBounded times out within the bound, releases the holder so
// the contender unblocks, and joins the worker before fixture cleanup.
func TestApplyBoundedWaitDetectsBlockingLock(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	release := holdMoveLock(t, f.fleet)
	released := false
	onTimeout := func() {
		released = true
		release()
	}

	const shortBound = 100 * time.Millisecond
	start := time.Now()
	timedOut, err := applyBounded(t, shortBound, onTimeout, func() error {
		fd, err := unix.Open(f.fleet, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		// Deliberately omit LOCK_NB to simulate a blocking-lock regression.
		if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
			return err
		}
		return unix.Flock(fd, unix.LOCK_UN)
	})
	elapsed := time.Since(start)
	if !timedOut {
		t.Fatalf("blocking flock returned without timing out: err=%v", err)
	}
	if !released {
		t.Fatal("onTimeout did not release the lock holder")
	}
	if err != nil {
		t.Fatalf("blocking flock after holder release = %v, want nil", err)
	}
	if elapsed >= waitTimeout {
		t.Fatalf("bounded wait took %s, want well below %s", elapsed, waitTimeout)
	}
}

// Regression test for directory identity: replacing the fleet root directory
// with another directory containing identical inputs while Apply holds the
// move lock on the original directory is detected and refused cleanly, without
// writing to either directory or leaking temp files.
func TestApplyRefusesReplacedFleetRoot(t *testing.T) {
	makeReplacement := func(t *testing.T, version string) string {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, LockFileName), version+"\n")
		writeFile(t, filepath.Join(dir, SignersPath), placeholderSigner)
		return dir
	}

	t.Run("swapped after lock before recheck", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		g := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.3")
		replacement := makeReplacement(t, "1.0.0-alpha.1")
		moved := filepath.Join(t.TempDir(), "moved-fleet")

		first, _, _ := newTracedPlanner(nil)
		firstPlan, err := first.Plan(context.Background(), f.request())
		if err != nil {
			t.Fatalf("first Plan() = %v", err)
		}
		second, _, _ := newTracedPlanner(nil)
		secondPlan, err := second.Plan(context.Background(), Request{
			FleetRoot: f.fleet, ReleaseDir: g.release, Version: "1.0.0-alpha.3", Binary: testBinary,
		})
		if err != nil {
			t.Fatalf("second Plan() = %v", err)
		}

		paused, resume := make(chan struct{}), make(chan struct{})
		var resumeOnce sync.Once
		resumeFirst := func() { resumeOnce.Do(func() { close(resume) }) }
		first.trace = func(step string) {
			if step == stepCheckUnchanged {
				close(paused)
				<-resume
			}
		}

		firstErr := make(chan error, 1)
		firstDone := make(chan struct{})
		go func() {
			defer close(firstDone)
			firstErr <- first.Apply(context.Background(), firstPlan)
		}()
		t.Cleanup(func() {
			resumeFirst()
			select {
			case <-firstDone:
			case <-time.After(waitTimeout):
				t.Errorf("first Apply() still running %s after it was resumed", waitTimeout)
			}
		})

		select {
		case <-paused:
		case err := <-firstErr:
			t.Fatalf("first Apply() = %v before pausing at recheck", err)
		case <-time.After(waitTimeout):
			t.Fatalf("first Apply() did not pause at recheck within %s", waitTimeout)
		}

		// Swap the fleet root to a new directory with identical kit.lock and signer.
		if err := os.Rename(f.fleet, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, f.fleet); err != nil {
			t.Fatal(err)
		}
		movedBefore := fleetEntries(t, moved)

		// A second Apply on the replacement directory locks the replacement
		// inode; pause it before rename so both Apply calls are live together.
		secondPaused, secondResume := make(chan struct{}), make(chan struct{})
		var secondResumeOnce sync.Once
		resumeSecond := func() { secondResumeOnce.Do(func() { close(secondResume) }) }
		second.beforeRename = func(string) error {
			close(secondPaused)
			<-secondResume
			return nil
		}
		secondErr := make(chan error, 1)
		secondDone := make(chan struct{})
		go func() {
			defer close(secondDone)
			secondErr <- second.Apply(context.Background(), secondPlan)
		}()
		t.Cleanup(func() {
			resumeSecond()
			select {
			case <-secondDone:
			case <-time.After(waitTimeout):
				t.Errorf("second Apply() still running %s after it was resumed", waitTimeout)
			}
		})
		select {
		case <-secondPaused:
		case err := <-secondErr:
			t.Fatalf("second Apply() = %v before pausing at rename", err)
		case <-time.After(waitTimeout):
			t.Fatalf("second Apply() did not pause at rename within %s", waitTimeout)
		}

		// Resume the first Apply; it must detect the replaced root and refuse.
		resumeFirst()
		select {
		case err := <-firstErr:
			if !errors.Is(err, ErrChangedSincePlan) {
				t.Fatalf("first Apply() = %v, want %v", err, ErrChangedSincePlan)
			}
			if errors.Is(err, ErrNotDurable) {
				t.Fatalf("first Apply() = %v, must not match %v", err, ErrNotDurable)
			}
		case <-time.After(waitTimeout):
			t.Fatalf("first Apply() did not return within %s after resume", waitTimeout)
		}
		if got := readFile(t, filepath.Join(f.fleet, LockFileName)); got != "1.0.0-alpha.1\n" {
			t.Fatalf("replacement kit.lock = %q while second Apply paused, want unchanged", got)
		}
		if got := readFile(t, filepath.Join(moved, LockFileName)); got != "1.0.0-alpha.1\n" {
			t.Fatalf("original moved kit.lock = %q, want unchanged", got)
		}
		if after := fleetEntries(t, moved); !slices.Equal(movedBefore, after) {
			t.Fatalf("original moved entries = %v, want %v", after, movedBefore)
		}

		resumeSecond()
		select {
		case err := <-secondErr:
			if err != nil {
				t.Fatalf("second Apply() = %v, want nil", err)
			}
		case <-time.After(waitTimeout):
			t.Fatalf("second Apply() did not return within %s after resume", waitTimeout)
		}
		if got := readFile(t, filepath.Join(f.fleet, LockFileName)); got != "1.0.0-alpha.3\n" {
			t.Fatalf("replacement kit.lock = %q, want %q", got, "1.0.0-alpha.3\n")
		}
	})

	t.Run("swapped before rename", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		replacement := makeReplacement(t, "1.0.0-alpha.1")
		moved := filepath.Join(t.TempDir(), "moved-fleet")
		before := fleetEntries(t, f.fleet)

		p, _, _ := newTracedPlanner(nil)
		plan, err := p.Plan(context.Background(), f.request())
		if err != nil {
			t.Fatalf("Plan() = %v", err)
		}

		paused, resume := make(chan struct{}), make(chan struct{})
		var resumeOnce sync.Once
		resumeApply := func() { resumeOnce.Do(func() { close(resume) }) }
		p.beforeRename = func(string) error {
			close(paused)
			<-resume
			return nil
		}

		applyErr := make(chan error, 1)
		applyDone := make(chan struct{})
		go func() {
			defer close(applyDone)
			applyErr <- p.Apply(context.Background(), plan)
		}()
		t.Cleanup(func() {
			resumeApply()
			select {
			case <-applyDone:
			case <-time.After(waitTimeout):
				t.Errorf("Apply() still running %s after it was resumed", waitTimeout)
			}
		})

		select {
		case <-paused:
		case err := <-applyErr:
			t.Fatalf("Apply() = %v before pausing at rename", err)
		case <-time.After(waitTimeout):
			t.Fatalf("Apply() did not pause at rename within %s", waitTimeout)
		}

		if err := os.Rename(f.fleet, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, f.fleet); err != nil {
			t.Fatal(err)
		}
		replBefore := fleetEntries(t, f.fleet)

		resumeApply()
		select {
		case err := <-applyErr:
			if !errors.Is(err, ErrChangedSincePlan) {
				t.Fatalf("Apply() = %v, want %v", err, ErrChangedSincePlan)
			}
			if errors.Is(err, ErrNotDurable) {
				t.Fatalf("Apply() = %v, must not match %v", err, ErrNotDurable)
			}
		case <-time.After(waitTimeout):
			t.Fatalf("Apply() did not return within %s after resume", waitTimeout)
		}

		if got := readFile(t, filepath.Join(f.fleet, LockFileName)); got != "1.0.0-alpha.1\n" {
			t.Fatalf("replacement kit.lock = %q, want unchanged", got)
		}
		if got := readFile(t, filepath.Join(moved, LockFileName)); got != "1.0.0-alpha.1\n" {
			t.Fatalf("original moved kit.lock = %q, want unchanged", got)
		}
		if after := fleetEntries(t, moved); !slices.Equal(before, after) {
			t.Fatalf("original moved entries = %v, want %v (temp file must be removed)", after, before)
		}
		if after := fleetEntries(t, f.fleet); !slices.Equal(replBefore, after) {
			t.Fatalf("replacement entries = %v, want %v (no temp file)", after, replBefore)
		}
	})
}

// AC-2: Apply holds the move lock from before the input recheck until after
// the folder sync, and releases it on every return path.
func TestApplyHoldsMoveLockThroughWrite(t *testing.T) {
	const (
		success          = "success"
		changedInput     = "changed input"
		beforeRenameSeam = "before-rename"
	)
	writeSteps := []string{writeTemp, writeChmodTemp, writeSyncTemp, writeCloseTemp, writeRename, writeSyncFolder}
	failAt := append([]string{success, changedInput, beforeRenameSeam}, writeSteps...)
	for _, fail := range failAt {
		t.Run(fail, func(t *testing.T) {
			f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
			p, _, calls := newTracedPlanner(nil)
			plan, err := p.Plan(context.Background(), f.request())
			if err != nil {
				t.Fatalf("Plan() = %v", err)
			}
			if fail == changedInput {
				writeFile(t, filepath.Join(f.fleet, LockFileName), "1.0.0-alpha.3\n")
			}

			var mu sync.Mutex
			probed := map[string]bool{}
			probe := func(step string) {
				held, err := tryMoveLock(f.fleet)
				if err != nil {
					t.Errorf("probe at %s: %v", step, err)
				}
				mu.Lock()
				probed[step] = held
				mu.Unlock()
			}
			p.trace = func(step string) {
				calls.add(step)
				if step != stepTakeMoveLock {
					probe(step)
				}
			}
			injected := errors.New("injected " + fail + " failure")
			p.failWrite = func(step string) error {
				probe(step)
				if step == fail {
					return injected
				}
				return nil
			}
			p.beforeRename = func(string) error {
				probe(beforeRenameSeam)
				if fail == beforeRenameSeam {
					return injected
				}
				return nil
			}

			err = p.Apply(context.Background(), plan)
			switch fail {
			case success:
				if err != nil {
					t.Fatalf("Apply() = %v", err)
				}
			case changedInput:
				if !errors.Is(err, ErrChangedSincePlan) {
					t.Fatalf("Apply() = %v, want %v", err, ErrChangedSincePlan)
				}
			default:
				if !errors.Is(err, injected) {
					t.Fatalf("Apply() = %v, want the injected failure", err)
				}
			}

			take, check, release := calls.index(stepTakeMoveLock), calls.index(stepCheckUnchanged), calls.index(stepReleaseMoveLock)
			if take < 0 || check < 0 || take > check {
				t.Fatalf("steps = %v, want the move lock taken before the input recheck", calls.all())
			}
			if release < 0 || release != len(calls.all())-1 {
				t.Fatalf("steps = %v, want the move lock released last", calls.all())
			}
			if len(probed) == 0 {
				t.Fatal("no step was probed")
			}
			for step, held := range probed {
				if !held {
					t.Errorf("move lock free at %s, want it held", step)
				}
			}
			for _, step := range []string{stepCheckUnchanged, stepReleaseMoveLock} {
				if _, ok := probed[step]; !ok {
					t.Errorf("step %s was not probed: %v", step, calls.all())
				}
			}
			if fail == success || fail == writeSyncFolder {
				for _, step := range append([]string{stepWriteLock, beforeRenameSeam}, writeSteps...) {
					if _, ok := probed[step]; !ok {
						t.Errorf("step %s was not probed", step)
					}
				}
			}
			if held, err := tryMoveLock(f.fleet); err != nil || held {
				t.Fatalf("move lock after Apply returned: held %t, %v; want it free", held, err)
			}
		})
	}
}

// AC-2: when the trace panics at the release step, Apply still releases the
// move lock, so a second descriptor can take it.
func TestApplyReleasesMoveLockWhenTracePanics(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	p, _, _ := newTracedPlanner(nil)
	plan, err := p.Plan(context.Background(), f.request())
	if err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	const injected = "injected trace panic"
	p.trace = func(step string) {
		if step == stepReleaseMoveLock {
			panic(injected)
		}
	}
	recovered := func() (r any) {
		defer func() { r = recover() }()
		_ = p.Apply(context.Background(), plan)
		return nil
	}()
	if recovered != injected {
		t.Fatalf("Apply() recovered %v, want the panic %q", recovered, injected)
	}
	if held, err := tryMoveLock(f.fleet); err != nil || held {
		t.Fatalf("move lock after the trace panicked: held %t, %v; want it free", held, err)
	}
}

// AC-3: after the first move lands and frees the lock, a second Apply whose
// plan was made before it fails ErrChangedSincePlan and kit.lock keeps the
// first move's version.
func TestApplyStalePlanAfterFirstMove(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	g := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.3")
	p, _, _ := newTracedPlanner(nil)
	firstPlan, err := p.Plan(context.Background(), f.request())
	if err != nil {
		t.Fatalf("first Plan() = %v", err)
	}
	stalePlan, err := p.Plan(context.Background(), Request{
		FleetRoot: f.fleet, ReleaseDir: g.release, Version: "1.0.0-alpha.3", Binary: testBinary,
	})
	if err != nil {
		t.Fatalf("second Plan() = %v", err)
	}
	if err := p.Apply(context.Background(), firstPlan); err != nil {
		t.Fatalf("first Apply() = %v", err)
	}
	if held, err := tryMoveLock(f.fleet); err != nil || held {
		t.Fatalf("move lock after the first Apply: held %t, %v; want it free", held, err)
	}
	before := fleetEntries(t, f.fleet)
	err = p.Apply(context.Background(), stalePlan)
	if !errors.Is(err, ErrChangedSincePlan) {
		t.Fatalf("stale Apply() = %v, want %v", err, ErrChangedSincePlan)
	}
	if errors.Is(err, ErrMoveInProgress) {
		t.Fatalf("stale Apply() = %v, want no %v once the lock is free", err, ErrMoveInProgress)
	}
	if got := f.lockContent(t); got != "1.0.0-alpha.2\n" {
		t.Fatalf("kit.lock = %q, want the first move's %q", got, "1.0.0-alpha.2\n")
	}
	if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
		t.Fatalf("fleet entries = %v, want %v", after, before)
	}
}

// AC-4: Apply refuses a fleet root that is a link to a folder, or not a
// folder, before any write.
func TestApplyRefusesFleetRootNotAFolder(t *testing.T) {
	t.Run("link to the fleet folder", func(t *testing.T) {
		suffixes := []struct{ name, suffix string }{
			{name: "bare", suffix: ""},
			{name: "trailing slash", suffix: "/"},
			{name: "trailing dot", suffix: "/."},
		}
		for _, tc := range suffixes {
			suffix := tc.suffix
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
				link := filepath.Join(t.TempDir(), "fleet-link")
				if err := os.Symlink(f.fleet, link); err != nil {
					t.Fatal(err)
				}
				req := f.request()
				req.FleetRoot = link + suffix
				p, _, calls := newTracedPlanner(nil)
				plan, err := p.Plan(context.Background(), req)
				if err != nil {
					t.Fatalf("Plan() = %v", err)
				}
				before := fleetEntries(t, f.fleet)
				if err := p.Apply(context.Background(), plan); !errors.Is(err, ErrInvalidRequest) {
					t.Fatalf("Apply() = %v, want %v", err, ErrInvalidRequest)
				}
				if calls.has(stepCheckUnchanged) || calls.has(stepWriteLock) {
					t.Fatalf("steps = %v, want none past the move lock", calls.all())
				}
				if got := f.lockContent(t); got != "1.0.0-alpha.1\n" {
					t.Fatalf("kit.lock = %q after a refusal", got)
				}
				if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
					t.Fatalf("fleet entries = %v, want %v", after, before)
				}
			})
		}
	})
	t.Run("a file in place of the folder", func(t *testing.T) {
		f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
		p, _, calls := newTracedPlanner(nil)
		plan, err := p.Plan(context.Background(), f.request())
		if err != nil {
			t.Fatalf("Plan() = %v", err)
		}
		moved := filepath.Join(t.TempDir(), "fleet")
		if err := os.Rename(f.fleet, moved); err != nil {
			t.Fatal(err)
		}
		writeFile(t, f.fleet, "not a folder\n")
		if err := p.Apply(context.Background(), plan); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("Apply() = %v, want %v", err, ErrInvalidRequest)
		}
		if calls.has(stepCheckUnchanged) || calls.has(stepWriteLock) {
			t.Fatalf("steps = %v, want none past the move lock", calls.all())
		}
		if got := readFile(t, f.fleet); got != "not a folder\n" {
			t.Fatalf("file at the fleet root = %q after a refusal", got)
		}
		if got := readFile(t, filepath.Join(moved, LockFileName)); got != "1.0.0-alpha.1\n" {
			t.Fatalf("kit.lock = %q after a refusal", got)
		}
	})
}

// AC-5 (journey): two Apply calls started together on one fleet root through
// the exported API end with exactly one success, and kit.lock holds the
// winner's version. Run it with -race -count=50.
func TestApplyConcurrentMovesOneLands(t *testing.T) {
	f := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.2")
	g := newFixture(t, "1.0.0-alpha.1", "1.0.0-alpha.3")
	reqs := []Request{
		f.request(),
		{FleetRoot: f.fleet, ReleaseDir: g.release, Version: "1.0.0-alpha.3", Binary: testBinary},
	}
	planners := make([]*Planner, len(reqs))
	plans := make([]*Plan, len(reqs))
	for i, req := range reqs {
		planners[i] = &Planner{Verifier: &fakeVerifier{calls: &callLog{}}}
		plan, err := planners[i].Plan(context.Background(), req)
		if err != nil {
			t.Fatalf("Plan(%s) = %v", req.Version, err)
		}
		plans[i] = plan
	}
	before := fleetEntries(t, f.fleet)

	ctx, cancel := context.WithCancel(context.Background())
	start := make(chan struct{})
	errs := make([]error, len(plans))
	var wg sync.WaitGroup
	for i := range plans {
		wg.Go(func() {
			<-start
			errs[i] = planners[i].Apply(ctx, plans[i])
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	// Registered after the fixtures so all workers are joined before
	// t.TempDir removes the fleet and release folders.
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(waitTimeout):
			t.Errorf("concurrent Apply workers still running %s after cancel", waitTimeout)
		}
	})
	close(start)
	select {
	case <-done:
	case <-time.After(waitTimeout):
		cancel()
		select {
		case <-done:
		case <-time.After(waitTimeout):
			t.Fatalf("the two Apply calls did not exit within %s after cancel", waitTimeout)
		}
		t.Fatalf("the two Apply calls did not return within %s", waitTimeout)
	}

	winner := -1
	for i, err := range errs {
		switch {
		case err == nil:
			if winner >= 0 {
				t.Fatalf("both Apply calls succeeded: %v", errs)
			}
			winner = i
		case errors.Is(err, ErrMoveInProgress), errors.Is(err, ErrChangedSincePlan):
		default:
			t.Fatalf("Apply(%s) = %v, want success, %v or %v", plans[i].To, err, ErrMoveInProgress, ErrChangedSincePlan)
		}
	}
	if winner < 0 {
		t.Fatalf("no Apply succeeded: %v", errs)
	}
	if got, want := f.lockContent(t), plans[winner].To+"\n"; got != want {
		t.Fatalf("kit.lock = %q, want the winner's %q", got, want)
	}
	if after := fleetEntries(t, f.fleet); !slices.Equal(before, after) {
		t.Fatalf("fleet entries = %v, want %v (no temp file)", after, before)
	}
	if held, err := tryMoveLock(f.fleet); err != nil || held {
		t.Fatalf("move lock after both Apply calls: held %t, %v; want it free", held, err)
	}
}
