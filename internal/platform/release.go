package platform

import (
	"context"
	"slices"
)

// HostRelease returns the release of this machine in the form of the platform
// registry, such as "ubuntu-24.04" or "macos-27". The registry need not list it.
func HostRelease(ctx context.Context) (string, error) { return hostID(ctx) }

// Find returns the registry row of a release.
func (r Registry) Find(id string) (Support, bool) {
	i := slices.IndexFunc(r.Platforms, func(row Support) bool { return row.ID == id })
	if i < 0 {
		return Support{}, false
	}
	return r.Platforms[i], true
}
