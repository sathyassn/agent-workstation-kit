package firewall

import (
	"slices"
	"strings"
)

// AvahiConfigPath is the system avahi-daemon configuration file managed on Linux.
const AvahiConfigPath = "/etc/avahi/avahi-daemon.conf"

const (
	avahiSectionServer    = "server"
	avahiSectionPublish   = "publish"
	avahiKeyAllowIfaces   = "allow-interfaces"
	avahiKeyDenyIfaces    = "deny-interfaces"
	avahiKeyPublishWks    = "publish-workstation"
	avahiValueNo          = "no"
	avahiDaemonConfigPerm = 0o644
)

// AvahiConfig holds the mDNS-relevant settings parsed from avahi-daemon.conf.
type AvahiConfig struct {
	AllowInterfaces    []string
	HasAllowInterfaces bool
	DenyInterfaces     []string
	PublishWorkstation string
	HasPublishWks      bool
}

// ParseAvahiConfig reads allow-interfaces, deny-interfaces and
// publish-workstation from an avahi-daemon.conf byte slice.
func ParseAvahiConfig(data []byte) AvahiConfig {
	var cfg AvahiConfig
	section := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		switch section {
		case avahiSectionServer:
			switch key {
			case avahiKeyAllowIfaces:
				cfg.HasAllowInterfaces = true
				cfg.AllowInterfaces = parseCSV(val)
			case avahiKeyDenyIfaces:
				cfg.DenyInterfaces = parseCSV(val)
			}
		case avahiSectionPublish:
			if key == avahiKeyPublishWks {
				cfg.HasPublishWks = true
				cfg.PublishWorkstation = strings.ToLower(val)
			}
		}
	}
	return cfg
}

func parseCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// RenderAvahiConfig updates existing avahi-daemon.conf content in place while
// preserving unrelated sections, comments and keys. Every mode sets
// deny-interfaces to include meshInterface and publish-workstation=no.
// When allowInterfaces is non-empty, allow-interfaces is set to that sorted
// list; when empty (mdns=off), allow-interfaces is omitted.
func RenderAvahiConfig(existing []byte, allowInterfaces []string, meshInterface string) []byte {
	mesh := strings.TrimSpace(meshInterface)
	if mesh == "" {
		mesh = DefaultMeshInterface
	}
	allowed := slices.Clone(allowInterfaces)
	slices.Sort(allowed)
	allowed = slices.Compact(allowed)

	text := strings.ReplaceAll(string(existing), "\r\n", "\n")
	var lines []string
	if text != "" {
		lines = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	}

	var out []string
	section := ""
	seenServer := false
	seenPublish := false
	wroteAllow := false
	wroteDeny := false
	wrotePublishWks := false

	flushSection := func(sec string) {
		switch sec {
		case avahiSectionServer:
			if len(allowed) > 0 && !wroteAllow {
				out = append(out, avahiKeyAllowIfaces+"="+strings.Join(allowed, ","))
				wroteAllow = true
			}
			if !wroteDeny {
				out = append(out, avahiKeyDenyIfaces+"="+mesh)
				wroteDeny = true
			}
		case avahiSectionPublish:
			if !wrotePublishWks {
				out = append(out, avahiKeyPublishWks+"="+avahiValueNo)
				wrotePublishWks = true
			}
		}
	}

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			flushSection(section)
			section = strings.ToLower(strings.TrimSpace(trimmed[1 : len(trimmed)-1]))
			switch section {
			case avahiSectionServer:
				seenServer = true
			case avahiSectionPublish:
				seenPublish = true
			}
			out = append(out, rawLine)
			continue
		}

		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, ";") {
			if k, _, ok := strings.Cut(trimmed, "="); ok {
				key := strings.ToLower(strings.TrimSpace(k))
				if section == avahiSectionServer && key == avahiKeyAllowIfaces {
					if len(allowed) > 0 && !wroteAllow {
						out = append(out, avahiKeyAllowIfaces+"="+strings.Join(allowed, ","))
						wroteAllow = true
					}
					// Omit allow-interfaces when mdns is off or duplicate.
					continue
				}
				if section == avahiSectionServer && key == avahiKeyDenyIfaces {
					if !wroteDeny {
						out = append(out, avahiKeyDenyIfaces+"="+mesh)
						wroteDeny = true
					}
					continue
				}
				if section == avahiSectionPublish && key == avahiKeyPublishWks {
					if !wrotePublishWks {
						out = append(out, avahiKeyPublishWks+"="+avahiValueNo)
						wrotePublishWks = true
					}
					continue
				}
			}
		}

		out = append(out, rawLine)
	}
	flushSection(section)

	if !seenServer {
		if len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}
		out = append(out, "["+avahiSectionServer+"]")
		if len(allowed) > 0 {
			out = append(out, avahiKeyAllowIfaces+"="+strings.Join(allowed, ","))
		}
		out = append(out, avahiKeyDenyIfaces+"="+mesh)
	}
	if !seenPublish {
		if len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}
		out = append(out, "["+avahiSectionPublish+"]")
		out = append(out, avahiKeyPublishWks+"="+avahiValueNo)
	}

	return []byte(strings.Join(out, "\n") + "\n")
}
