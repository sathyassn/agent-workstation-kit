package remotedesktop

import "strings"

// NoMachine configuration paths and keys (TSK-048 AC-1, AC-2, AC-3).
const (
	NoMachineServerCfgPath = "/usr/NX/etc/server.cfg"
	NoMachineNodeCfgPath   = "/usr/NX/etc/node.cfg"

	keyCreateDisplay              = "CreateDisplay"
	keyEnableScreenBlanking       = "EnableScreenBlanking"
	keyEnableScreenBlankingEffect = "EnableScreenBlankingEffect"
	keyEnableLockScreen           = "EnableLockScreen"
	keyAvailableSessionTypes      = "AvailableSessionTypes"
	keyPhysicalDesktopSharing     = "PhysicalDesktopSharing"
	keyEnableKeyringDuplicateFree = "StartKeyringDaemon"

	sessionTypesPhysical = "physical-desktop"
	sessionTypesVirtual  = "unix-desktop,physical-desktop"
)

// NoMachineServerState is the inspected subset of /usr/NX/etc/server.cfg.
type NoMachineServerState struct {
	CreateDisplay              string
	EnableScreenBlanking       string
	EnableScreenBlankingEffect string
	EnableLockScreen           string
}

// NoMachineNodeState is the inspected subset of /usr/NX/etc/node.cfg.
type NoMachineNodeState struct {
	AvailableSessionTypes      string
	PhysicalDesktopSharing     string
	StartKeyringDaemon         string
	EnableScreenBlanking       string
	EnableScreenBlankingEffect string
	EnableLockScreen           string
}

// InspectServerCfg parses managed keys from NoMachine server.cfg.
func InspectServerCfg(data []byte) NoMachineServerState {
	kv := parseNoMachineKV(data)
	return NoMachineServerState{
		CreateDisplay:              kv[keyCreateDisplay],
		EnableScreenBlanking:       kv[keyEnableScreenBlanking],
		EnableScreenBlankingEffect: kv[keyEnableScreenBlankingEffect],
		EnableLockScreen:           kv[keyEnableLockScreen],
	}
}

// InspectNodeCfg parses managed keys from NoMachine node.cfg.
func InspectNodeCfg(data []byte) NoMachineNodeState {
	kv := parseNoMachineKV(data)
	return NoMachineNodeState{
		AvailableSessionTypes:      kv[keyAvailableSessionTypes],
		PhysicalDesktopSharing:     kv[keyPhysicalDesktopSharing],
		StartKeyringDaemon:         kv[keyEnableKeyringDuplicateFree],
		EnableScreenBlanking:       kv[keyEnableScreenBlanking],
		EnableScreenBlankingEffect: kv[keyEnableScreenBlankingEffect],
		EnableLockScreen:           kv[keyEnableLockScreen],
	}
}

// RenderServerCfg updates /usr/NX/etc/server.cfg for cfg while preserving all
// unrelated lines and comments verbatim.
func RenderServerCfg(existing []byte, cfg Config) []byte {
	createDisplay := "0"
	if cfg.Mode == ModeVirtual {
		createDisplay = "1"
	}
	blanking := "0"
	lockScreen := "0"
	if cfg.Privacy {
		blanking = "1"
		lockScreen = "1"
	}
	updates := []kvPair{
		{key: keyCreateDisplay, val: createDisplay},
		{key: keyEnableScreenBlanking, val: blanking},
		{key: keyEnableScreenBlankingEffect, val: "0"},
		{key: keyEnableLockScreen, val: lockScreen},
	}
	return updateNoMachineFile(existing, updates)
}

// RenderNodeCfg updates /usr/NX/etc/node.cfg so physical mode shares the real
// console desktop without spawning a second keyring daemon or audio stack,
// and applies the privacy screen-blanking/lock settings.
func RenderNodeCfg(existing []byte, cfg Config) []byte {
	sessionTypes := sessionTypesPhysical
	physSharing := "1"
	if cfg.Mode == ModeVirtual {
		sessionTypes = sessionTypesVirtual
		physSharing = "0"
	}
	blanking := "0"
	lockScreen := "0"
	if cfg.Privacy {
		blanking = "1"
		lockScreen = "1"
	}
	updates := []kvPair{
		{key: keyAvailableSessionTypes, val: sessionTypes},
		{key: keyPhysicalDesktopSharing, val: physSharing},
		{key: keyEnableKeyringDuplicateFree, val: "0"},
		{key: keyEnableScreenBlanking, val: blanking},
		{key: keyEnableScreenBlankingEffect, val: "0"},
		{key: keyEnableLockScreen, val: lockScreen},
	}
	return updateNoMachineFile(existing, updates)
}

type kvPair struct {
	key string
	val string
}

func parseNoMachineKV(data []byte) map[string]string {
	out := map[string]string{}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			out[fields[0]] = strings.Join(fields[1:], " ")
		}
	}
	return out
}

func updateNoMachineFile(existing []byte, updates []kvPair) []byte {
	wantByKey := make(map[string]string, len(updates))
	for _, u := range updates {
		wantByKey[u.key] = u.val
	}
	written := map[string]bool{}

	var lines []string
	if len(existing) > 0 {
		trimmed := strings.TrimSuffix(string(existing), "\n")
		if trimmed != "" {
			lines = strings.Split(trimmed, "\n")
		}
	}

	var out []string
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			fields := strings.Fields(trimmed)
			if len(fields) >= 1 {
				if val, managed := wantByKey[fields[0]]; managed {
					if !written[fields[0]] {
						out = append(out, fields[0]+" "+val)
						written[fields[0]] = true
					}
					continue
				}
			}
		}
		out = append(out, raw)
	}
	for _, u := range updates {
		if !written[u.key] {
			out = append(out, u.key+" "+u.val)
		}
	}
	return []byte(strings.Join(out, "\n") + "\n")
}
