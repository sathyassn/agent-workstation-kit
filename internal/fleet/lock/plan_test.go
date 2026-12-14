package lock

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
