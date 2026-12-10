package firewall

import (
	"fmt"
	"slices"
	"strings"
)

// PlanDetails holds the human-readable explanation of a planned firewall mDNS
// change, including preset defaults, what stops working when off, what stays
// off, and recorded macOS gaps.
type PlanDetails struct {
	Platform        string
	Config          ResolvedConfig
	TargetIfaces    []string
	StaysOffIfaces  []string
	StopsWorking    []string
	KeepsWorking    []string
	RecordedGaps    []string
	UFWRules        []string
	AvahiChanges    []string
	AvahiDaemonGoal string
	MacOSActions    []string
}

const (
	impactAutoDiscovery = "automatic printer, AirPlay and cast discovery"
	impactManualPrinter = "printers added by hand keep working"
	macosGapResponder   = "macOS cannot turn mDNSResponder off without breaking the system"
	macosGapPerIface    = "macOS cannot limit mDNS to chosen interfaces, so on-interfaces behaves as on"
	macosPFUntouched    = "pf is never touched"
	macosGlobalEnable   = "Application Firewall: enable global firewall (--setglobalstate on)"
)

// BuildPlanDetails constructs the full explanation for a firewall mDNS plan.
func BuildPlanDetails(osName string, cfg ResolvedConfig, targetIfaces, allLANIfaces []string, bonjourServices []string) PlanDetails {
	d := PlanDetails{
		Platform:     osName,
		Config:       cfg,
		TargetIfaces: slices.Clone(targetIfaces),
	}

	if cfg.Mode == MDNSOff {
		d.StopsWorking = []string{impactAutoDiscovery}
		d.KeepsWorking = []string{impactManualPrinter}
	}

	switch osName {
	case PlatformLinux:
		d.StaysOffIfaces = computeStaysOff(cfg.MeshInterface, allLANIfaces, targetIfaces)
		switch cfg.Mode {
		case MDNSOff:
			d.UFWRules = []string{"no kit rule allowing 5353/udp (remove any kit-managed 5353/udp rules)"}
			d.AvahiChanges = []string{
				AvahiConfigPath + ": publish-workstation=no, deny-interfaces=" + cfg.MeshInterface + ", omit allow-interfaces",
			}
			d.AvahiDaemonGoal = "stop and disable avahi-daemon"
		case MDNSOn, MDNSOnInterfaces:
			for _, iface := range targetIfaces {
				d.UFWRules = append(d.UFWRules,
					fmt.Sprintf("ufw allow in on %s to any port 5353 proto udp comment %s", iface, ufwMDNSComment))
			}
			d.AvahiChanges = []string{
				fmt.Sprintf("%s: allow-interfaces=%s, deny-interfaces=%s, publish-workstation=no",
					AvahiConfigPath, strings.Join(targetIfaces, ","), cfg.MeshInterface),
			}
			d.AvahiDaemonGoal = "enable and start avahi-daemon"
		}
	case PlatformMacOS:
		d.RecordedGaps = []string{macosGapResponder, macosGapPerIface}
		svcs := bonjourServices
		if len(svcs) == 0 {
			svcs = DefaultBonjourServices()
		}
		switch cfg.Mode {
		case MDNSOff:
			d.MacOSActions = []string{
				macosGlobalEnable,
				"Application Firewall: enable stealth mode (--setstealthmode on)",
				"Application Firewall: block incoming connections for Bonjour-advertising services (" + strings.Join(svcs, ", ") + ")",
				macosPFUntouched,
			}
		case MDNSOn, MDNSOnInterfaces:
			d.MacOSActions = []string{
				macosGlobalEnable,
				"Application Firewall: disable stealth mode (--setstealthmode off)",
				"Application Firewall: allow incoming connections for Bonjour-advertising services (" + strings.Join(svcs, ", ") + ")",
				macosPFUntouched,
			}
		}
	}
	return d
}

func computeStaysOff(mesh string, allLAN, allowed []string) []string {
	allowSet := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		allowSet[a] = true
	}
	staysOff := []string{mesh + " (mesh-VPN)"}
	for _, lan := range allLAN {
		if !allowSet[lan] {
			staysOff = append(staysOff, lan)
		}
	}
	return staysOff
}

// FormatPreview renders PlanDetails as clear, plain-text preview lines for plan
// output and transcripts.
func FormatPreview(d PlanDetails) string {
	var b strings.Builder
	b.WriteString("firewall.mdns: " + string(d.Config.Mode))
	if d.Config.FromDefault {
		b.WriteString(" (default for " + d.Config.ProfileKind + " machines)")
	}
	b.WriteString("\n")
	if d.Config.FromDefault {
		b.WriteString("  reason: " + d.Config.Default.Reason + "\n")
		b.WriteString("  source: " + d.Config.Default.SourceID + " (" + d.Config.Default.SourceName + ")\n")
	}
	if len(d.StopsWorking) > 0 {
		b.WriteString("  stops working when off: " + strings.Join(d.StopsWorking, "; ") + "\n")
	}
	if len(d.KeepsWorking) > 0 {
		b.WriteString("  keeps working: " + strings.Join(d.KeepsWorking, "; ") + "\n")
	}
	if d.Platform == PlatformLinux {
		for _, rule := range d.UFWRules {
			b.WriteString("  ufw: " + rule + "\n")
		}
		for _, change := range d.AvahiChanges {
			b.WriteString("  avahi: " + change + "\n")
		}
		if d.AvahiDaemonGoal != "" {
			b.WriteString("  service: " + d.AvahiDaemonGoal + "\n")
		}
		if len(d.StaysOffIfaces) > 0 {
			b.WriteString("  stays off: " + strings.Join(d.StaysOffIfaces, ", ") + "; publish-workstation=no\n")
		}
	}
	if d.Platform == PlatformMacOS {
		for _, act := range d.MacOSActions {
			b.WriteString("  macos: " + act + "\n")
		}
		for _, gap := range d.RecordedGaps {
			b.WriteString("  gap: " + gap + "\n")
		}
	}
	return b.String()
}
