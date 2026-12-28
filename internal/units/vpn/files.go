package vpn

import (
	"io/fs"
	"net/netip"
	"strings"
)

const (
	program = "/opt/agent-workstation-kit/bin/wskit"

	destinationsFile    = "/etc/agent-workstation-kit/vpn.json"
	macDestinationsFile = "/private/etc/agent-workstation-kit/vpn.json"

	// mainFile is what strongSwan reads first. Ubuntu fills it with comments and one
	// line that reads the folder.
	mainFile         = "/etc/swanctl/swanctl.conf"
	connectionFolder = "/etc/swanctl/conf.d"
	connectionFile   = connectionFolder + "/wskit-vpn.conf"
	// personFile is the one with the gateway and the secrets. strongSwan reads the
	// files of the folder by name, so what the person writes counts over the kit.
	personFile = connectionFolder + "/wskit-vpn.site.conf"
	daemonFile = "/etc/strongswan.d/wskit-vpn.conf"

	unitFolder    = "/etc/systemd/system/"
	interfaceUnit = "wskit-vpn.service"
	refreshUnit   = "wskit-vpn-refresh.service"
	refreshTimer  = "wskit-vpn-refresh.timer"
	daemonUnit    = "strongswan.service"

	systemctl = "/usr/bin/systemctl"
	shell     = "/bin/sh"

	// interfaceID ties the traffic of the tunnel to the interface of the kit.
	interfaceID = "30214"

	rootOnly fs.FileMode = 0o600

	madeBy = "# Written by the Agent Workstation Kit. To take it out, run: wskit vpn revert\n"
)

// restartScript restarts a unit only when it is active. Status 3 is a unit that is
// not active, and 4 one that does not exist.
const restartScript = `"$1" is-active --quiet "$2"; case $? in 0) exec "$1" --no-ask-password restart "$2";; 3|4) exit 0;; esac; exit 1`

func restart(unit string) []string {
	return []string{shell, "-c", restartScript, "sh", systemctl, unit}
}

// runScript runs a job once and waits for it, but only while another unit is active,
// so it does nothing after an undo. A job that fails fails the script, and so does a
// question to systemd without an answer: nobody can say then that the job ran.
const runScript = `"$1" is-active --quiet "$2"; case $? in 0) exec "$1" --no-ask-password start "$3";; 3|4) exit 0;; esac; exit 1`

func runJob() []string {
	return []string{shell, "-c", runScript, "sh", systemctl, interfaceUnit, refreshUnit}
}

// leftScript fails when the service of the interface is off and the interface or a
// tunnel is still there, so an undo does not end as finished. The first words are for a
// person, because the message of a failed command shows the command.
const leftScript = `: "The VPN is off, but its interface or its tunnel is still there, and docs/vpn.md says under Undo what to do"
"$1" is-active --quiet "$2" && exit 0
links=$("$4" -o link show) || exit 1
case "$links" in *": $5:"*|*": $5@"*) exit 1;; esac
"$1" is-active --quiet "$3" || exit 0
open=$("$6" --list-sas --ike "$5") || exit 1
test -z "$open"`

func nothingLeft() []string {
	return []string{shell, "-c", leftScript, "sh", systemctl, interfaceUnit, daemonUnit, ipTool, Interface, swanctlTool}
}

// connection is the file for strongSwan. The gateway decides which traffic it takes,
// and the routes of the kit decide what goes into the tunnel.
func connection(profile string) []byte {
	four, six := netip.IPv4Unspecified(), netip.IPv6Unspecified()
	version, mine, theirs := "2", "    local {\n      auth = eap-mschapv2\n    }\n", "pubkey"
	ownAddresses := four.String() + ", " + six.String()
	networks := netip.PrefixFrom(four, 0).String() + ", " + netip.PrefixFrom(six, 0).String()
	if profile == ProfileIKEv1 {
		// It takes one network for each tunnel.
		version, theirs = "1", "psk"
		mine = "    local-1 {\n      auth = psk\n    }\n    local-2 {\n      auth = xauth\n    }\n"
		ownAddresses, networks = four.String(), netip.PrefixFrom(four, 0).String()
	}
	return []byte(madeBy + `# The gateway and the secrets are in ` + personFile + `
connections {
  ` + Interface + ` {
    version = ` + version + `
    vips = ` + ownAddresses + `
    if_id_in = ` + interfaceID + `
    if_id_out = ` + interfaceID + `
    dpd_delay = 30s
` + mine + `    remote {
      auth = ` + theirs + `
    }
    children {
      ` + Interface + ` {
        remote_ts = ` + networks + `
      }
    }
  }
}
`)
}

// ownStep gives a file that is there to root and keeps its content.
const ownStep = "sudo chown root:root " + personFile + " && sudo chmod 600 " + personFile

// personStep is what the person writes when there is no file yet: the first command
// empties one. The words in capitals are theirs.
func personStep(profile string) string {
	lines := []string{"connections {", "  " + Interface + " {", "    remote_addrs = GATEWAY"}
	if profile == ProfileIKEv1 {
		lines = append(lines, "    local-2 {", "      xauth_id = USER", "    }", "  }", "}",
			"secrets {", "  ike-wskit {", "    secret = \"SHARED KEY\"", "  }",
			"  xauth-wskit {", "    id = USER", "    secret = \"PASSWORD\"", "  }", "}")
	} else {
		lines = append(lines, "    local {", "      eap_id = USER", "    }", "  }", "}",
			"secrets {", "  eap-wskit {", "    id = USER", "    secret = \"PASSWORD\"", "  }", "}")
	}
	return "Write the gateway and your sign-in yourself, and show them to nobody. Run: sudo install -m 600 /dev/null " + personFile +
		" and then: sudoedit " + personFile + ". It needs these lines, with your values for the words in capitals:\n" + strings.Join(lines, "\n")
}

// The virtual address of the tunnel must be on its interface, or the system would
// send with another address and the gateway would drop it.
func daemonSettings() []byte {
	return []byte(madeBy + "charon {\n  install_virtual_ip_on = " + Interface + "\n}\n")
}

// interfaceText makes the interface with one command and removes it with ExecStop, which
// systemd runs only after a start that worked. So the service never removes an interface
// that it did not make. nothingLeft finds one that stayed.
func interfaceText() []byte {
	return []byte(madeBy + `[Unit]
Description=Tunnel interface of the Agent Workstation Kit
Before=` + daemonUnit + ` ` + refreshUnit + `

[Service]
Type=oneshot
RemainAfterExit=yes
RuntimeDirectory=wskit-vpn
ExecStart=` + ipTool + ` link add ` + Interface + ` up type xfrm if_id ` + interfaceID + `
ExecStop=-` + swanctlTool + ` --terminate --ike ` + Interface + ` --timeout 5
ExecStop=-` + ipTool + ` link delete ` + Interface + `

[Install]
WantedBy=multi-user.target
`)
}

func refreshText() []byte {
	return []byte(madeBy + `[Unit]
Description=Routes to the hosts behind the VPN
Requires=` + interfaceUnit + `
Wants=network-online.target
After=` + interfaceUnit + ` ` + daemonUnit + ` network-online.target

[Service]
Type=oneshot
ExecStart=` + program + ` ` + RefreshCommand + `
TimeoutStartSec=90s
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=/run/wskit-vpn
ProtectHome=yes
PrivateTmp=yes
`)
}

func timerText() []byte {
	return []byte(madeBy + `[Unit]
Description=Look for new addresses of the hosts behind the VPN

[Timer]
OnBootSec=20s
OnUnitInactiveSec=10min
AccuracySec=10s

[Install]
WantedBy=timers.target
`)
}
