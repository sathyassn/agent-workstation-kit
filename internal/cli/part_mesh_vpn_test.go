package cli

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

const (
	meshProgram = "/usr/bin/tailscale"
	meshService = "tailscaled.service"
	meshAddress = "2001:db8::7"
	meshName    = "made-up-name"

	meshRunning   = "Running"
	meshSignedOut = "NeedsLogin"
	meshStopped   = "Stopped"
)

// meshMachine is a made-up machine with Tailscale and its service. state is what the
// program says while the service runs.
type meshMachine struct {
	os       string
	files    map[string]string
	services interface {
		platform.CommandRunner
		State() string
	}
	running func() bool
	state   string
}

// newMeshMachine is an Ubuntu on which the service does not start by itself.
func newMeshMachine(state string, runs bool) *meshMachine {
	unit := platformtest.Unit{File: "disabled"}
	if runs {
		unit.Active = "active"
	}
	services := platformtest.NewSystemctl(map[string]platformtest.Unit{meshService: unit})
	return &meshMachine{
		os: platform.Linux, state: state, services: services,
		files:   map[string]string{meshProgram: "a program\n"},
		running: func() bool { return services.Unit(meshService).Active != "" },
	}
}

// newMeshMac has the service without the app, turned off.
func newMeshMac(state string) *meshMachine {
	const (
		label = "com.tailscale.tailscaled"
		plist = "/Library/LaunchDaemons/com.tailscale.tailscaled.plist"
	)
	services := platformtest.NewLaunchctl(map[string]platformtest.Job{label: {Plist: plist, Set: "disabled"}})
	return &meshMachine{
		os: platform.Darwin, state: state, services: services,
		files: map[string]string{
			"/usr/local/bin/tailscale": "a program\n",
			plist:                      `<plist version="1.0"><dict><key>ProgramArguments</key><array><string>/usr/local/bin/tailscaled</string></array><key>RunAtLoad</key><true/></dict></plist>`,
		},
		running: func() bool { return services.Job(label).Loaded },
	}
}

func (m *meshMachine) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if filepath.Base(spec.Argv[0]) != "tailscale" {
		return m.services.Run(ctx, spec)
	}
	if !m.running() {
		return platform.ExecResult{ExitCode: 1, Stderr: "no service"}, nil
	}
	return platform.ExecResult{Stdout: `{"BackendState":"` + m.state + `","TUN":true,"TailscaleIPs":["` + meshAddress +
		`"],"AuthURL":"https://login.example/` + meshName + `","Self":{"HostName":"` + meshName + `"}}`}, nil
}

func (m *meshMachine) options(l *partsLab) meshvpn.Options {
	return meshvpn.Options{
		Dir: "/var/lib/agent-workstation-kit/parts/mesh-vpn",
		Reader: meshvpn.Reader{
			Host: labHost(l), OS: m.os,
			Interfaces: func() ([]meshvpn.Interface, error) {
				return []meshvpn.Interface{{Name: "tailscale0", Up: true, Addresses: []netip.Addr{netip.MustParseAddr(meshAddress)}}}, nil
			},
		},
	}
}

func (m *meshMachine) journey() journey {
	return journey{
		part: func(l *partsLab) managedPart {
			p := meshVPNWith(m.options(l))
			p.sel = planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
			return p
		},
		before: m.files, command: toolsOf(m), settings: m.services.State,
	}
}

// lab has the whole part, with what connectMeshVPN adds.
func (m *meshMachine) lab(t *testing.T) *partsLab {
	t.Helper()
	j := m.journey()
	lab, id := j.lab(t)
	lab.parts.Parts[id] = connectMeshVPN(j.part(lab), m.options(lab).Reader)
	return lab
}

func applyMeshVPN(t *testing.T, lab *partsLab) string {
	t.Helper()
	doc := lab.preview(t, "mesh-vpn", "apply")
	lab.want(t, contract.ExitDone, "is applied and checked", "mesh-vpn", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	return strings.Join(doc.Notes, "\n")
}

// The commands go through the made-up systemctl and launchctl.
func TestMeshVPNFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	for name, machine := range map[string]func() *meshMachine{
		"Ubuntu": func() *meshMachine { return newMeshMachine(meshSignedOut, false) },
		"Mac":    func() *meshMachine { return newMeshMac(meshSignedOut) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("whole way", func(t *testing.T) { t.Parallel(); machine().journey().run(t) })
			t.Run("cut off, apply", func(t *testing.T) { t.Parallel(); machine().journey().cutApply(t) })
			t.Run("cut off, undo", func(t *testing.T) { t.Parallel(); machine().journey().cutUndo(t) })
		})
	}
}

// The part cannot shut a person out, so it is there without the safety timer.
func TestMeshVPNIsOfferedWithoutTheTimer(t *testing.T) {
	t.Parallel()
	part, ok := MachineParts(nil)[contract.UnitMeshVPN]
	if !ok {
		t.Fatal("mesh-vpn is not offered")
	}
	if _, err := part.New(); err != nil {
		t.Error(err)
	}
}

func TestMeshVPNWithoutTheService(t *testing.T) {
	t.Parallel()
	m := newMeshMachine(meshRunning, false)
	m.services = platformtest.NewSystemctl(nil)
	lab := m.lab(t)
	if doc := lab.preview(t, "mesh-vpn", "apply"); len(doc.BlockedBy) != 1 || !strings.Contains(doc.BlockedBy[0], "without its service") {
		t.Errorf("preview = %+v", doc)
	}
}

func TestMeshVPNBlocksMigratedWritableDaemon(t *testing.T) {
	t.Parallel()
	const (
		plist    = "/Library/LaunchDaemons/com.tailscale.tailscaled.plist"
		migrated = "/opt/migrated/tailscaled"
	)
	m := newMeshMac(meshSignedOut)
	m.files[plist] = `<plist version="1.0"><dict><key>ProgramArguments</key><array><string>` + migrated + `</string></array><key>RunAtLoad</key><true/></dict></plist>`
	m.files[migrated] = "#!/bin/sh\n"
	j := m.journey()
	lab, id := j.lab(t)
	if err := os.Chmod(filepath.Join(lab.root, migrated), 0o775); err != nil { //nolint:gosec // the case is a program that its group may change, in the test's own folder
		t.Fatal(err)
	}
	opts := m.options(lab)
	opts.Reader.Host.CheckTool = func(path string) error {
		if path == "/bin/launchctl" || path == "/usr/local/bin/tailscale" {
			return nil
		}
		return (platform.HostReader{Root: lab.root, Owner: func(string) int { return 0 }}).CheckTrustedBinary(path)
	}
	lab.parts.Parts[id] = connectMeshVPN(meshVPNWith(opts), opts.Reader)
	doc := lab.preview(t, "mesh-vpn", "apply")
	if len(doc.BlockedBy) != 1 || !strings.Contains(doc.BlockedBy[0], "would run as administrator") {
		t.Fatalf("preview = %+v, want blocked for untrusted migrated daemon", doc)
	}
}

// A person signs in after the apply. Until then verify says so.
func TestMeshVPNWaitsForTheSignIn(t *testing.T) {
	t.Parallel()
	m := newMeshMachine(meshSignedOut, false)
	lab := m.lab(t)
	notes := applyMeshVPN(t, lab)
	for _, want := range []string{"sudo tailscale up", "To authenticate, visit:", "Success.", "limits nothing by itself"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the preview does not say %q:\n%s", want, notes)
		}
	}
	lab.want(t, contract.ExitFailed, "nobody signed this machine in", "mesh-vpn", "verify")
	m.state = meshRunning
	lab.want(t, contract.ExitDone, "up on tailscale0", "mesh-vpn", "verify")
}

// inDoctor applies the part, sets what Tailscale says to state and returns the answer of
// doctor. It proves that doctor changes nothing and shows nothing of the network.
func (m *meshMachine) inDoctor(t *testing.T, state string) (health.State, string, contract.ExitCode) {
	t.Helper()
	lab, j := m.lab(t), m.journey()
	applyMeshVPN(t, lab)
	m.state = state
	opts := doctorLab(t, m.os)
	opts.MachineParts = lab.parts.Parts
	before := j.machine(t, lab)
	doc, text, code := doctorAnswer(t, opts)
	assertMachine(t, "after doctor", j.machine(t, lab), before)
	all, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{meshAddress, meshName, "login.example", "tailscale0"} {
		if strings.Contains(text+string(all), private) {
			t.Errorf("doctor shows %q:\n%s", private, text)
		}
	}
	// Setup asks the part without the sign-in, so that the firewall does not wait for it.
	for _, p := range healthParts(opts, m.os) {
		if p.ID() == contract.UnitMeshVPN {
			wantHealth(t, health.Ask(t.Context(), p), health.InPlace)
		}
	}
	return stateOf(t, doc, contract.UnitMeshVPN), text, code
}

func TestDoctorNamesTheMissingSignIn(t *testing.T) {
	t.Parallel()
	state, text, code := newMeshMachine(meshSignedOut, false).inDoctor(t, meshSignedOut)
	if state != health.WaitsForPerson || code != contract.ExitPersonMustAct {
		t.Errorf("without a sign-in mesh-vpn is %s, and doctor ends with %d", state, code)
	}
	says(t, text, "nobody signed this machine in", meshvpn.SignIn)
}

func TestDoctorSaysThatThePrivateNetworkIsUp(t *testing.T) {
	t.Parallel()
	if state, text, code := newMeshMachine(meshSignedOut, false).inDoctor(t, meshRunning); state != health.InPlace || code != contract.ExitDone {
		t.Errorf("connected, mesh-vpn is %s, and doctor ends with %d:\n%s", state, code, text)
	}
}

// Tailscale gives an answer that wskit does not know. That is no reason to say in-place.
func TestDoctorCannotTellHowThePrivateNetworkIs(t *testing.T) {
	t.Parallel()
	state, text, code := newMeshMachine(meshSignedOut, false).inDoctor(t, "New-"+meshName)
	if state != health.Unknown || code != contract.ExitFailed {
		t.Errorf("without an answer mesh-vpn is %s, and doctor ends with %d", state, code)
	}
	says(t, text, meshvpn.ErrCannotAsk.Error())
}

// The undo never cuts a connection off: a person ends it first. That is so also when
// somebody connects between the preview of the undo and its run.
func TestMeshVPNUndoWaitsForThePerson(t *testing.T) {
	t.Parallel()
	m := newMeshMachine(meshRunning, false)
	lab := m.lab(t)
	applyMeshVPN(t, lab)
	lab.want(t, contract.ExitPersonMustAct, "sudo tailscale down", "mesh-vpn", "revert")

	m.state = meshStopped
	undo := lab.preview(t, "mesh-vpn", "revert")
	if text := strings.Join(undo.Notes, "\n"); !strings.Contains(text, "Tailscale stays installed") {
		t.Errorf("the preview of the undo does not say what stays:\n%s", text)
	}
	approved := []string{"mesh-vpn", "revert", "--apply", "--approve-plan", undo.ApprovalPhrase}
	m.state = meshRunning
	lab.want(t, contract.ExitPersonMustAct, "sudo tailscale down", approved...)
	if !m.running() {
		t.Fatal("the undo cut a connection off")
	}
	m.state = meshStopped
	undo = lab.preview(t, "mesh-vpn", "revert")
	lab.want(t, contract.ExitDone, "is undone", "mesh-vpn", "revert", "--apply", "--approve-plan", undo.ApprovalPhrase)
	if m.running() {
		t.Error("the service still runs after the undo")
	}
}

// TestRecoveryKeepsTailscaleWhenUp: the way back of an apply that was cut off after it
// started the service leaves the network running while it is up, and says so, as the
// undo would ask the person first.
func TestRecoveryKeepsTailscaleWhenUp(t *testing.T) {
	t.Parallel()
	kept := false
	for changes := 1; changes < mostCuts; changes++ {
		m := newMeshMachine(meshRunning, false)
		lab := m.lab(t)
		approved := []string{"mesh-vpn", "apply", "--apply", "--approve-plan", lab.preview(t, "mesh-vpn", "apply").ApprovalPhrase}
		if !lab.tryCutOff(t, changes, approved...) {
			break
		}
		started := m.running()
		lab.want(t, contract.ExitDone, "was interrupted", "mesh-vpn", "apply")
		_, shown := lab.run(t, "mesh-vpn", "apply", "--apply", "--approve-plan", lab.preview(t, "mesh-vpn", "apply").ApprovalPhrase)
		if started && (!m.running() || !strings.Contains(shown, "Tailscale keeps running")) {
			t.Errorf("after cut %d the way back stopped a network in use, or did not say that it runs on: %q", changes, shown)
		}
		kept = kept || started
	}
	if !kept {
		t.Error("no cut came after the start of the service")
	}
}

// A service that ran before the kit is not stopped, so nobody has to disconnect.
func TestMeshVPNLeavesAServiceThatRanBefore(t *testing.T) {
	t.Parallel()
	m := newMeshMachine(meshRunning, true)
	lab := m.lab(t)
	applyMeshVPN(t, lab)
	undo := lab.preview(t, "mesh-vpn", "revert")
	lab.want(t, contract.ExitDone, "is undone", "mesh-vpn", "revert", "--apply", "--approve-plan", undo.ApprovalPhrase)
	if got := m.services.State(); got != meshService+" disabled running=true\n" {
		t.Errorf("after the undo the services are %q", got)
	}
}

func TestMeshVPNWithoutTheProgram(t *testing.T) {
	t.Parallel()
	m := newMeshMachine(meshRunning, false)
	m.services = platformtest.NewSystemctl(map[string]platformtest.Unit{}) // systemd knows no tailscaled.service
	j := m.journey()
	j.before = nil
	lab, _ := j.lab(t)
	lab.want(t, contract.ExitDone, "wskit does not install it", "mesh-vpn", "plan")
	if doc := lab.preview(t, "mesh-vpn", "apply"); len(doc.BlockedBy) != 1 || doc.ApprovalPhrase != "" {
		t.Errorf("preview = %+v", doc)
	}
}

// No output and no file of the kit has an address, a name or a link of the network.
func TestMeshVPNNamesNoAddress(t *testing.T) {
	t.Parallel()
	m := newMeshMachine(meshRunning, false)
	j := m.journey()
	lab := m.lab(t)
	var shown strings.Builder
	for _, args := range [][]string{{"plan"}, {"apply"}, {"status"}} {
		_, text := lab.run(t, append([]string{"mesh-vpn"}, args...)...)
		shown.WriteString(text)
	}
	shown.WriteString(applyMeshVPN(t, lab))
	for _, args := range [][]string{{"verify"}, {"status"}, {"status", "--json"}, {"revert"}} {
		_, text := lab.run(t, append([]string{"mesh-vpn"}, args...)...)
		shown.WriteString(text)
	}
	files, err := json.Marshal(j.machine(t, lab))
	if err != nil {
		t.Fatal(err)
	}
	shown.Write(files)
	journalFiles := 0
	err = filepath.WalkDir(lab.journal, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
		shown.Write(data)
		journalFiles++
		return err
	})
	if err != nil || journalFiles == 0 {
		t.Fatalf("read %d files of the journal: %v", journalFiles, err)
	}
	for _, private := range []string{meshAddress, meshName, "login.example"} {
		if strings.Contains(shown.String(), private) {
			t.Errorf("%q came out", private)
		}
	}
}
