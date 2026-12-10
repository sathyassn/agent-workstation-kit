package firewall

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Doctor and verify check names (TSK-038 AC-2, AC-3, AC-5).
const (
	CheckUFWMDNS         contract.CheckName = "ufw-mdns"
	CheckAvahiConfig     contract.CheckName = "avahi-config"
	CheckAvahiService    contract.CheckName = "avahi-service"
	CheckLANDrift        contract.CheckName = "mdns-lan-drift"
	CheckMDNSListener    contract.CheckName = "mdns-listener"
	CheckAppFirewallMDNS contract.CheckName = "app-firewall-mdns"

	SeverityFail = "fail"

	macOSMDNSProcess = "mDNSResponder"
	linuxAvahiProc   = "avahi-daemon"
)

// Finding is one actionable issue reported by CheckDoctor.
type Finding struct {
	Check    contract.CheckName
	Severity string
	Message  string
	Fix      string
}

// DoctorReport summarises whether the live firewall mDNS state matches the
// approved configuration (TSK-038 AC-5).
type DoctorReport struct {
	OS       string
	Mode     MDNSMode
	Approved bool
	Summary  string
	Findings []Finding
}

// OK reports whether the doctor found zero issues.
func (r DoctorReport) OK() bool { return len(r.Findings) == 0 }

// CheckDoctor inspects live firewall, mDNS, and UDP 5353 listener state on
// host against cfg, reporting the configured value as approved when it matches
// and failing on any unexplained 5353/udp rule or listener, mesh-VPN exposure,
// or post-apply LAN drift.
func CheckDoctor(ctx context.Context, host Host, cfg Config) (DoctorReport, error) {
	osName := host.OS()
	switch osName {
	case osLinux:
		return checkDoctorLinux(ctx, host, cfg)
	case osMacOS:
		return checkDoctorMacOS(ctx, host, cfg)
	default:
		return DoctorReport{}, fmt.Errorf("%w: %q", ErrUnsupportedOS, osName)
	}
}

func checkDoctorLinux(ctx context.Context, host Host, cfg Config) (DoctorReport, error) {
	lanIfaces, err := host.LANInterfaces(ctx)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor LAN interfaces: %w", err)
	}
	meshIfaces, err := host.MeshInterfaces(ctx)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor mesh interfaces: %w", err)
	}
	meshAll := sortedUniqueStrings(append(slices.Clone(cfg.MeshInterfaces), meshIfaces...))
	meshSet := map[string]bool{}
	for _, m := range meshAll {
		meshSet[m] = true
	}

	var wantAllow []string
	wantAvahiActive := false
	switch cfg.Mode {
	case MDNSOff:
		wantAllow = nil
		wantAvahiActive = false
	case MDNSOn:
		wantAllow = filterOutMesh(lanIfaces, meshSet)
		wantAvahiActive = true
	case MDNSOnInterfaces:
		wantAllow = sortedUniqueStrings(cfg.Interfaces)
		wantAvahiActive = true
	}

	rep := DoctorReport{
		OS:   osLinux,
		Mode: cfg.Mode,
	}

	// 1. Live UFW rules.
	ufwProv := host.UFWProvider()
	if ufwProv == nil {
		return DoctorReport{}, fmt.Errorf("%w: Linux host has no UFW provider", ErrInvalidConfig)
	}
	rawUFW, err := ufwProv.Read(ctx, StateKeyUFWMDNS)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor read UFW state: %w", err)
	}
	ufwState, err := DecodeUFWState(rawUFW)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor decode UFW state: %w", err)
	}
	if ufwState.UnscopedMDNSOpen {
		rep.Findings = append(rep.Findings, Finding{
			Check:    CheckUFWMDNS,
			Severity: SeverityFail,
			Message:  "UFW has an unexplained/unscoped rule allowing 5353/udp",
			Fix:      "Remove the unscoped 5353/udp UFW rule and run `wskit apply firewall`.",
		})
	}
	for _, iface := range ufwState.AllowedInterfaces {
		if isMeshInterface(iface, meshSet) {
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckUFWMDNS,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("UFW allows 5353/udp on mesh-VPN interface %q", iface),
				Fix:      "Remove 5353/udp allow on the mesh-VPN interface and run `wskit apply firewall`.",
			})
		}
	}
	if !equalStringSlices(ufwState.AllowedInterfaces, wantAllow) {
		if cfg.Mode == MDNSOn && isSubset(ufwState.AllowedInterfaces, wantAllow) {
			added := diffStrings(wantAllow, ufwState.AllowedInterfaces)
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckLANDrift,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("LAN interface(s) added after apply missing from UFW 5353/udp rules: %s", strings.Join(added, ", ")),
				Fix:      "Re-run `wskit plan firewall` and `wskit apply firewall` to include the new LAN interface(s).",
			})
		} else {
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckUFWMDNS,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("UFW 5353/udp allowed interfaces = %v, want %v for firewall.mdns=%s", ufwState.AllowedInterfaces, wantAllow, cfg.Mode),
				Fix:      "Run `wskit apply firewall` to align UFW 5353/udp rules with the configured mDNS setting.",
			})
		}
	}
	for _, m := range meshAll {
		if !slices.Contains(ufwState.DeniedMeshInterfaces, m) {
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckUFWMDNS,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("UFW does not deny 5353/udp on mesh-VPN interface %q", m),
				Fix:      "Run `wskit apply firewall` to deny 5353/udp on mesh-VPN interfaces.",
			})
		}
	}

	// 2. Live /etc/avahi/avahi-daemon.conf.
	avahiFile, err := host.ReadFile(ctx, AvahiConfigPath)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor read %s: %w", AvahiConfigPath, err)
	}
	if !avahiFile.Exists || avahiFile.Symlink || !avahiFile.Regular {
		rep.Findings = append(rep.Findings, Finding{
			Check:    CheckAvahiConfig,
			Severity: SeverityFail,
			Message:  fmt.Sprintf("%s is missing, a symlink, or not a regular file", AvahiConfigPath),
			Fix:      "Run `wskit apply firewall` to write a managed /etc/avahi/avahi-daemon.conf.",
		})
	} else {
		avahi := InspectAvahiConfig(avahiFile.Data)
		if avahi.PublishWorkstation != avahiValueNo {
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckAvahiConfig,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("%s has publish-workstation=%q, want %q", AvahiConfigPath, avahi.PublishWorkstation, avahiValueNo),
				Fix:      "Set publish-workstation=no under [publish] in /etc/avahi/avahi-daemon.conf (or run `wskit apply firewall`).",
			})
		}
		for _, iface := range avahi.AllowInterfaces {
			if isMeshInterface(iface, meshSet) {
				rep.Findings = append(rep.Findings, Finding{
					Check:    CheckAvahiConfig,
					Severity: SeverityFail,
					Message:  fmt.Sprintf("%s allows mesh-VPN interface %q in allow-interfaces", AvahiConfigPath, iface),
					Fix:      "Remove the mesh-VPN interface from allow-interfaces and run `wskit apply firewall`.",
				})
			}
		}
		if !equalStringSlices(avahi.AllowInterfaces, wantAllow) {
			if cfg.Mode == MDNSOn && isSubset(avahi.AllowInterfaces, wantAllow) {
				added := diffStrings(wantAllow, avahi.AllowInterfaces)
				rep.Findings = append(rep.Findings, Finding{
					Check:    CheckLANDrift,
					Severity: SeverityFail,
					Message:  fmt.Sprintf("LAN interface(s) added after apply missing from avahi allow-interfaces: %s", strings.Join(added, ", ")),
					Fix:      "Re-run `wskit plan firewall` and `wskit apply firewall` to update avahi allow-interfaces.",
				})
			} else {
				rep.Findings = append(rep.Findings, Finding{
					Check:    CheckAvahiConfig,
					Severity: SeverityFail,
					Message:  fmt.Sprintf("%s allow-interfaces = %v, want %v", AvahiConfigPath, avahi.AllowInterfaces, wantAllow),
					Fix:      "Run `wskit apply firewall` to align avahi allow-interfaces with firewall.mdns.",
				})
			}
		}
		for _, m := range meshAll {
			if !slices.Contains(avahi.DenyInterfaces, m) {
				rep.Findings = append(rep.Findings, Finding{
					Check:    CheckAvahiConfig,
					Severity: SeverityFail,
					Message:  fmt.Sprintf("%s deny-interfaces missing mesh-VPN interface %q", AvahiConfigPath, m),
					Fix:      "Run `wskit apply firewall` to add mesh-VPN interfaces to deny-interfaces.",
				})
			}
		}
	}

	// 3. Live avahi-daemon systemd state.
	svc, err := host.ServiceState(ctx, AvahiServiceName)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor read service %s: %w", AvahiServiceName, err)
	}
	if svc.Enabled != wantAvahiActive || svc.Running != wantAvahiActive {
		rep.Findings = append(rep.Findings, Finding{
			Check:    CheckAvahiService,
			Severity: SeverityFail,
			Message:  fmt.Sprintf("%s enabled=%t running=%t, want enabled=%t running=%t for firewall.mdns=%s", AvahiServiceName, svc.Enabled, svc.Running, wantAvahiActive, wantAvahiActive, cfg.Mode),
			Fix:      "Run `wskit apply firewall` to align avahi-daemon service state.",
		})
	}

	// 4. Live UDP 5353 listeners (host audit check, AC-5).
	listeners, err := host.UDP5353Listeners(ctx)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor read UDP 5353 listeners: %w", err)
	}
	for _, l := range listeners {
		if cfg.Mode == MDNSOff {
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckMDNSListener,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("unexplained live UDP 5353 listener %q (%s) while firewall.mdns=off", l.Process, l.Address),
				Fix:      "Stop the service listening on 5353/udp or enable firewall.mdns explicitly.",
			})
			continue
		}
		if l.Process != linuxAvahiProc {
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckMDNSListener,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("unexplained live UDP 5353 listener %q (%s) outside avahi-daemon", l.Process, l.Address),
				Fix:      "Stop the unmanaged 5353/udp listener so only avahi-daemon serves approved interfaces.",
			})
			continue
		}
		if l.Interface != "" && (isMeshInterface(l.Interface, meshSet) || !slices.Contains(wantAllow, l.Interface)) {
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckMDNSListener,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("live UDP 5353 listener %q bound to unapproved interface %q", l.Process, l.Interface),
				Fix:      "Restrict avahi-daemon allow-interfaces to approved LAN interfaces and restart avahi-daemon.",
			})
		}
	}

	rep.Approved = len(rep.Findings) == 0
	if rep.Approved {
		rep.Summary = fmt.Sprintf("approved: firewall.mdns=%s verified on Linux (UFW, avahi-daemon.conf, avahi-daemon, UDP 5353)", cfg.Mode)
	} else {
		rep.Summary = fmt.Sprintf("failed: %d mDNS firewall finding(s) for firewall.mdns=%s", len(rep.Findings), cfg.Mode)
	}
	return rep, nil
}

func checkDoctorMacOS(ctx context.Context, host Host, cfg Config) (DoctorReport, error) {
	prov := host.AppFirewallProvider()
	if prov == nil {
		return DoctorReport{}, fmt.Errorf("%w: macOS host has no Application Firewall provider", ErrInvalidConfig)
	}
	raw, err := prov.Read(ctx, StateKeyAppFirewallMDNS)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor read Application Firewall state: %w", err)
	}
	got, err := DecodeAppFirewallState(raw)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor decode Application Firewall state: %w", err)
	}

	want := desiredAppFirewallState(cfg.Mode)
	rep := DoctorReport{
		OS:   osMacOS,
		Mode: cfg.Mode,
	}
	if got.StealthMode != want.StealthMode {
		rep.Findings = append(rep.Findings, Finding{
			Check:    CheckAppFirewallMDNS,
			Severity: SeverityFail,
			Message:  fmt.Sprintf("Application Firewall stealth mode is %t, want %t for firewall.mdns=%s", got.StealthMode, want.StealthMode, cfg.Mode),
			Fix:      "Run `wskit apply firewall` (or socketfilterfw --setstealthmode) to align stealth mode.",
		})
	}
	if got.AllowBonjourIncoming != want.AllowBonjourIncoming {
		rep.Findings = append(rep.Findings, Finding{
			Check:    CheckAppFirewallMDNS,
			Severity: SeverityFail,
			Message:  fmt.Sprintf("Application Firewall incoming Bonjour connections allowed=%t, want %t for firewall.mdns=%s", got.AllowBonjourIncoming, want.AllowBonjourIncoming, cfg.Mode),
			Fix:      "Run `wskit apply firewall` to align Application Firewall Bonjour incoming rules.",
		})
	}

	// Check live UDP 5353 listeners on macOS: mDNSResponder is expected (recorded
	// platform gap), but any other unexplained listener on 5353/udp fails.
	listeners, err := host.UDP5353Listeners(ctx)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("doctor read UDP 5353 listeners: %w", err)
	}
	for _, l := range listeners {
		if l.Process != macOSMDNSProcess {
			rep.Findings = append(rep.Findings, Finding{
				Check:    CheckMDNSListener,
				Severity: SeverityFail,
				Message:  fmt.Sprintf("unexplained live UDP 5353 listener %q (%s) on macOS", l.Process, l.Address),
				Fix:      "Stop the unmanaged process listening on 5353/udp; only system mDNSResponder is expected on macOS.",
			})
		}
	}

	rep.Approved = len(rep.Findings) == 0
	if rep.Approved {
		rep.Summary = fmt.Sprintf("approved: firewall.mdns=%s verified on macOS Application Firewall (pf untouched)", cfg.Mode)
	} else {
		rep.Summary = fmt.Sprintf("failed: %d macOS Application Firewall mDNS finding(s)", len(rep.Findings))
	}
	return rep, nil
}

func desiredAppFirewallState(mode MDNSMode) AppFirewallState {
	if mode == MDNSOff {
		return AppFirewallState{StealthMode: true, AllowBonjourIncoming: false}
	}
	return AppFirewallState{StealthMode: false, AllowBonjourIncoming: true}
}

func filterOutMesh(ifaces []string, meshSet map[string]bool) []string {
	var out []string
	for _, name := range sortedUniqueStrings(ifaces) {
		if !isMeshInterface(name, meshSet) {
			out = append(out, name)
		}
	}
	return out
}

func isSubset(sub, super []string) bool {
	for _, s := range sub {
		if !slices.Contains(super, s) {
			return false
		}
	}
	return true
}

func diffStrings(a, b []string) []string {
	var out []string
	for _, s := range a {
		if !slices.Contains(b, s) {
			out = append(out, s)
		}
	}
	return out
}
