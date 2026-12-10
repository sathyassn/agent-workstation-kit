package firewall

import (
	"slices"
	"strings"
)

// Linux avahi-daemon configuration constants (TSK-038 AC-2).
const (
	AvahiConfigPath     = "/etc/avahi/avahi-daemon.conf"
	AvahiServiceName    = "avahi-daemon"
	avahiSectionServer  = "server"
	avahiSectionPublish = "publish"
	avahiKeyAllowIfaces = "allow-interfaces"
	avahiKeyDenyIfaces  = "deny-interfaces"
	avahiKeyPublishWks  = "publish-workstation"
	avahiValueNo        = "no"
)

// AvahiState is the parsed mDNS-relevant subset of /etc/avahi/avahi-daemon.conf.
type AvahiState struct {
	AllowInterfaces    []string
	HasAllowInterfaces bool
	DenyInterfaces     []string
	PublishWorkstation string
}

// InspectAvahiConfig parses [server] allow-interfaces, [server]
// deny-interfaces, and [publish] publish-workstation from avahi-daemon.conf.
func InspectAvahiConfig(data []byte) AvahiState {
	var st AvahiState
	section := ""
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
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
				st.HasAllowInterfaces = true
				st.AllowInterfaces = splitCSVSorted(val)
			case avahiKeyDenyIfaces:
				st.DenyInterfaces = splitCSVSorted(val)
			}
		case avahiSectionPublish:
			if key == avahiKeyPublishWks {
				st.PublishWorkstation = strings.ToLower(val)
			}
		}
	}
	return st
}

// RenderAvahiConfig updates /etc/avahi/avahi-daemon.conf so that:
//   - [server] allow-interfaces is set to allowIfaces (empty when off),
//   - [server] deny-interfaces is set to denyIfaces (keeping mesh-VPN interfaces off mDNS),
//   - [publish] publish-workstation=no is always set.
//
// Unrelated sections, keys, and comments in existing are preserved verbatim.
func RenderAvahiConfig(existing []byte, allowIfaces, denyIfaces []string) []byte {
	allowCSV := strings.Join(sortedUniqueStrings(allowIfaces), ",")
	denyCSV := strings.Join(sortedUniqueStrings(denyIfaces), ",")

	var lines []string
	if len(existing) > 0 {
		trimmed := strings.TrimSuffix(string(existing), "\n")
		if trimmed != "" {
			lines = strings.Split(trimmed, "\n")
		}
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
			if !wroteAllow {
				out = append(out, avahiKeyAllowIfaces+"="+allowCSV)
				wroteAllow = true
			}
			if !wroteDeny && denyCSV != "" {
				out = append(out, avahiKeyDenyIfaces+"="+denyCSV)
				wroteDeny = true
			}
		case avahiSectionPublish:
			if !wrotePublishWks {
				out = append(out, avahiKeyPublishWks+"="+avahiValueNo)
				wrotePublishWks = true
			}
		}
	}

	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			flushSection(section)
			section = strings.ToLower(strings.TrimSpace(trimmed[1 : len(trimmed)-1]))
			if section == avahiSectionServer {
				seenServer = true
			}
			if section == avahiSectionPublish {
				seenPublish = true
			}
			out = append(out, raw)
			continue
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, ";") {
			if k, _, ok := strings.Cut(trimmed, "="); ok {
				key := strings.ToLower(strings.TrimSpace(k))
				if section == avahiSectionServer && key == avahiKeyAllowIfaces {
					if !wroteAllow {
						out = append(out, avahiKeyAllowIfaces+"="+allowCSV)
						wroteAllow = true
					}
					continue
				}
				if section == avahiSectionServer && key == avahiKeyDenyIfaces {
					if !wroteDeny && denyCSV != "" {
						out = append(out, avahiKeyDenyIfaces+"="+denyCSV)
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
		out = append(out, raw)
	}
	flushSection(section)

	if !seenServer {
		if len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}
		out = append(out, "["+avahiSectionServer+"]", avahiKeyAllowIfaces+"="+allowCSV)
		if denyCSV != "" {
			out = append(out, avahiKeyDenyIfaces+"="+denyCSV)
		}
	}
	if !seenPublish {
		if len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}
		out = append(out, "["+avahiSectionPublish+"]", avahiKeyPublishWks+"="+avahiValueNo)
	}

	return []byte(strings.Join(out, "\n") + "\n")
}

func splitCSVSorted(csv string) []string {
	if strings.TrimSpace(csv) == "" {
		return nil
	}
	var items []string
	for _, part := range strings.Split(csv, ",") {
		if t := strings.TrimSpace(part); t != "" {
			items = append(items, t)
		}
	}
	return sortedUniqueStrings(items)
}

func sortedUniqueStrings(items []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range items {
		t := strings.TrimSpace(s)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}
