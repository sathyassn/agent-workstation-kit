package vpn

import (
	"errors"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func baseConfig() map[contract.ConfigKey]string {
	h := &harness{osName: OSLinux}
	return h.config()
}

func TestParseConfigDisabled(t *testing.T) {
	for _, v := range []string{"", "false"} {
		cfg, err := ParseConfig(map[contract.ConfigKey]string{KeyEnabled: v, "other.unit.key": "x"})
		if err != nil {
			t.Fatalf("enabled=%q: %v", v, err)
		}
		if cfg.Enabled || len(cfg.Destinations) != 0 {
			t.Fatalf("enabled=%q: got %+v", v, cfg)
		}
	}
}

func TestParseConfigEnabled(t *testing.T) {
	cfg, err := ParseConfig(baseConfig())
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if !cfg.Enabled || cfg.Provider != ProviderIKEv2 || cfg.Interface != "xfrm7" || cfg.MaxRoutes != DefaultMaxRoutes {
		t.Fatalf("unexpected config %+v", cfg)
	}
	if len(cfg.Destinations) != 2 || cfg.Destinations[0].Name != "api" || cfg.Destinations[1].Name != "db" {
		t.Fatalf("destinations not parsed and sorted: %+v", cfg.Destinations)
	}
	if cfg.Destinations[1].CheckPort != 5432 || cfg.Destinations[1].Kind != KindSRV {
		t.Fatalf("db destination wrong: %+v", cfg.Destinations[1])
	}
	for _, k := range cfg.NonDefaults {
		if k == KeyMaxRoutes {
			t.Fatalf("default max_routes listed as non-default")
		}
	}
}

func TestParseConfigCloudCluster(t *testing.T) {
	cfg := baseConfig()
	cfg[KeyDestinations] = "k8s"
	for k := range cfg {
		if strings.HasPrefix(string(k), keyDestination) {
			delete(cfg, k)
		}
	}
	cfg["network.vpn.destination.k8s.kind"] = string(KindCloudCluster)
	cfg["network.vpn.destination.k8s.targets"] = "project-one"
	cfg["network.vpn.destination.k8s.include"] = "prod-a,prod-b"
	cfg["network.vpn.destination.k8s.exclude"] = "sandbox"
	cfg["network.vpn.destination.k8s.check_port"] = "443"
	got, err := ParseConfig(cfg)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	d := got.Destinations[0]
	if len(d.Include) != 2 || len(d.Exclude) != 1 {
		t.Fatalf("include/exclude not parsed: %+v", d)
	}
}

func TestParseConfigRefusals(t *testing.T) {
	addr := pub4(9).String()
	tests := []struct {
		name string
		edit func(map[contract.ConfigKey]string)
		want error
	}{
		{"bad enabled", func(c map[contract.ConfigKey]string) { c[KeyEnabled] = "yes" }, ErrConfig},
		{"bad provider", func(c map[contract.ConfigKey]string) { c[KeyProvider] = "pptp" }, ErrConfig},
		{"missing interface", func(c map[contract.ConfigKey]string) { delete(c, KeyInterface) }, ErrConfig},
		{"bad interface", func(c map[contract.ConfigKey]string) { c[KeyInterface] = "bad name" }, ErrConfig},
		{"long interface", func(c map[contract.ConfigKey]string) { c[KeyInterface] = strings.Repeat("x", 16) }, ErrConfig},
		{"no destinations", func(c map[contract.ConfigKey]string) { c[KeyDestinations] = "" }, ErrConfig},
		{"duplicate destination", func(c map[contract.ConfigKey]string) { c[KeyDestinations] = "api,api,db" }, ErrConfig},
		{"empty list item", func(c map[contract.ConfigKey]string) { c[KeyDestinations] = "api,,db" }, ErrConfig},
		{"bad destination name", func(c map[contract.ConfigKey]string) { c[KeyDestinations] = "API,db" }, ErrConfig},
		{"unlisted destination keys", func(c map[contract.ConfigKey]string) { c[KeyDestinations] = "api" }, ErrConfig},
		{"unknown key", func(c map[contract.ConfigKey]string) { c["network.vpn.gateway"] = "gw.example.org" }, ErrConfig},
		{"unknown field", func(c map[contract.ConfigKey]string) { c["network.vpn.destination.api.port"] = "1" }, ErrConfig},
		{"bad kind", func(c map[contract.ConfigKey]string) { c["network.vpn.destination.api.kind"] = "command" }, ErrConfig},
		{"bad port", func(c map[contract.ConfigKey]string) { c["network.vpn.destination.api.check_port"] = "0" }, ErrConfig},
		{"port too big", func(c map[contract.ConfigKey]string) { c["network.vpn.destination.api.check_port"] = "70000" }, ErrConfig},
		{"bad host", func(c map[contract.ConfigKey]string) { c["network.vpn.destination.api.targets"] = "bad_host!" }, ErrConfig},
		{"include on dns", func(c map[contract.ConfigKey]string) { c["network.vpn.destination.api.include"] = "x" }, ErrConfig},
		{"max routes zero", func(c map[contract.ConfigKey]string) { c[KeyMaxRoutes] = "0" }, ErrConfig},
		{"max routes over limit", func(c map[contract.ConfigKey]string) { c[KeyMaxRoutes] = "257" }, ErrConfig},
		{"address target", func(c map[contract.ConfigKey]string) { c["network.vpn.destination.api.targets"] = addr }, ErrAddressInConfig},
		{"prefix target", func(c map[contract.ConfigKey]string) {
			c["network.vpn.destination.api.targets"] = "api.example.org, " + host(pub4(9)).String()
		}, ErrAddressInConfig},
		{"address with port", func(c map[contract.ConfigKey]string) {
			c["network.vpn.destination.api.targets"] = addr + ":443"
		}, ErrAddressInConfig},
		{"address in disabled config", func(c map[contract.ConfigKey]string) {
			c[KeyEnabled] = "false"
			c["network.vpn.destination.api.targets"] = addr
		}, ErrAddressInConfig},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig()
			tc.edit(cfg)
			_, err := ParseConfig(cfg)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), addr) {
				t.Fatalf("error quotes an address: %v", err)
			}
		})
	}
}

func TestParseConfigMaxRoutesNonDefault(t *testing.T) {
	cfg := baseConfig()
	cfg[KeyMaxRoutes] = "8"
	got, err := ParseConfig(cfg)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if got.MaxRoutes != 8 {
		t.Fatalf("MaxRoutes = %d", got.MaxRoutes)
	}
	found := false
	for _, k := range got.NonDefaults {
		found = found || k == KeyMaxRoutes
	}
	if !found {
		t.Fatalf("max_routes not listed in NonDefaults %v", got.NonDefaults)
	}
}
