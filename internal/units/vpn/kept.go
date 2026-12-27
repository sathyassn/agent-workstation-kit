package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	// routesFile lists the routes of the kit for the job and the check. Only root
	// reads it, because it names addresses. It goes with the interface.
	routesFile = "/run/wskit-vpn/routes.json"
	// oldAfter is how long a route stays after DNS stopped naming its address.
	// Programs remember an address, and some DNS servers name another one each time.
	oldAfter = 24 * time.Hour
)

// kept is one route of the kit.
type kept struct {
	To netip.Prefix `json:"to"`
	// Name is the host that it is for, or empty when nobody knows any more.
	Name string `json:"name"`
	// Seen is when DNS last named the address.
	Seen time.Time `json:"seen"`
}

// readKept returns the list. A damaged one is empty, and withOwn then takes the
// routes from the system.
func readKept(host platform.HostReader) ([]kept, error) {
	text, err := host.Text(routesFile)
	if err != nil {
		return nil, fmt.Errorf("read the list of the VPN routes: %w", err)
	}
	var all []kept
	if json.Unmarshal([]byte(text), &all) != nil {
		return nil, nil
	}
	return slices.DeleteFunc(all, func(k kept) bool { return !k.To.IsValid() || !k.To.IsSingleIP() }), nil
}

// withOwn adds the routes of the system that the list does not have.
func withOwn(all []kept, own []netip.Prefix, now time.Time) []kept {
	for _, to := range own {
		if !slices.ContainsFunc(all, func(k kept) bool { return k.To == to }) {
			all = append(all, kept{To: to, Seen: now})
		}
	}
	return all
}

// seen notes what DNS says about name now. Without an answer everything that the
// name had counts as seen.
func seen(all []kept, name string, found []netip.Prefix, answered bool, now time.Time) []kept {
	for i := range all {
		if all[i].Name == name && (!answered || slices.Contains(found, all[i].To)) {
			all[i].Seen = now
		}
	}
	for _, to := range found {
		if !slices.ContainsFunc(all, func(k kept) bool { return k.Name == name && k.To == to }) {
			all = append(all, kept{To: to, Name: name, Seen: now})
		}
	}
	return all
}

func has(all []kept, to netip.Prefix) bool {
	return slices.ContainsFunc(all, func(k kept) bool { return k.To == to })
}

// place makes the routes of the system those of all and returns the new list. What
// must not go through the tunnel leaves at once. An old route leaves only when every
// new one stands: without it, the traffic to its address would go out unprotected.
func (j Job) place(ctx context.Context, table routes, own []netip.Prefix, all []kept, hosts []Destination, others Protected, now time.Time) ([]kept, error) {
	var stay, old, refused []kept
	for _, k := range all {
		_, err := checkRoute(k.Name, k.To.Addr(), others)
		wanted := k.Name == "" || slices.ContainsFunc(hosts, func(d Destination) bool { return d.Name == k.Name })
		switch {
		case err != nil:
			refused = append(refused, k)
		case wanted && now.Sub(k.Seen) < oldAfter:
			stay = append(stay, k)
		default:
			old = append(old, k)
		}
	}
	var errs []error
	remove := func(goes []kept) {
		for _, k := range goes {
			if !slices.Contains(own, k.To) || has(stay, k.To) {
				continue
			}
			if err := table.change(ctx, "del", k.To); err != nil {
				errs = append(errs, err)
				stay = append(stay, k)
				continue
			}
			own = slices.DeleteFunc(slices.Clone(own), func(to netip.Prefix) bool { return to == k.To })
		}
	}
	remove(refused)
	added := true
	for _, k := range stay {
		if slices.Contains(own, k.To) {
			continue
		}
		if err := table.change(ctx, "replace", k.To); err != nil {
			errs, added = append(errs, err), false
			continue
		}
		own = append(slices.Clone(own), k.To)
	}
	if !added {
		return append(stay, old...), errors.Join(append(errs, errOldStay)...)
	}
	used, err := j.stillUsed(ctx, old, hosts)
	if err != nil {
		return append(stay, old...), errors.Join(append(errs, err)...)
	}
	stay = append(stay, used...)
	remove(old)
	return stay, errors.Join(errs...)
}

var (
	errOldStay = errors.New("the routes from before stay")
	errInUse   = errors.New("the system does not say which connections are open, so the old routes stay")
)

// stillUsed returns the routes of old to which this machine has an open connection.
// A host that the person took out of the options does not count.
func (j Job) stillUsed(ctx context.Context, old []kept, hosts []Destination) ([]kept, error) {
	old = slices.DeleteFunc(slices.Clone(old), func(k kept) bool {
		return k.Name != "" && !slices.ContainsFunc(hosts, func(d Destination) bool { return d.Name == k.Name })
	})
	if len(old) == 0 {
		return nil, nil
	}
	open, err := linux.ConnectionReader{Host: j.Host}.Connected(ctx)
	if err != nil {
		return nil, errInUse // the error of the tool can name addresses
	}
	return slices.DeleteFunc(old, func(k kept) bool {
		return !slices.ContainsFunc(open, func(c platform.NetworkConnection) bool { return c.Remote.Addr().Unmap() == k.To.Addr() })
	}), nil
}

// writeRun puts data into a file below /run.
func writeRun(host platform.HostReader, path string, value any, mode fs.FileMode) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	name := host.Path(path)
	if err := os.MkdirAll(filepath.Dir(name), folderMode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	fresh := name + ".new"
	if err := os.Remove(fresh); err != nil && !errors.Is(err, fs.ErrNotExist) { // its mode could be another one
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.WriteFile(fresh, append(data, '\n'), mode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(fresh, name); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
