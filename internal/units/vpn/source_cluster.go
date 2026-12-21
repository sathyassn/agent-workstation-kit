package vpn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Cluster is one cloud cluster as the cloud CLI lists it: its name and the
// address of its control-plane endpoint. An invalid Endpoint means the
// cluster has none.
type Cluster struct {
	Name     string
	Endpoint netip.Addr
}

// ClusterLister lists the clusters in one cloud project. Its error text is
// never shown: the source reports a *ResolveError instead.
type ClusterLister interface {
	ListClusters(ctx context.Context, project string) ([]Cluster, error)
}

// ClusterSource resolves a cloud-cluster destination: every cluster in each
// target project, kept by include (when it lists any) and dropped by
// exclude, so a cluster created later is covered without a config change.
// A cluster with no endpoint adds no address. Whatever it returns still goes
// through the unit's safety rules: a cluster whose endpoint is private is
// refused, and the person excludes it by name.
type ClusterSource struct{ Lister ClusterLister }

// Resolve lists every target project and returns the kept clusters'
// endpoints. An include name that no project lists is an error, so a renamed
// or deleted cluster is noticed instead of silently losing its route.
func (s ClusterSource) Resolve(ctx context.Context, d Destination) ([]netip.Addr, error) {
	if s.Lister == nil {
		return nil, noResolver(d)
	}
	seen := map[string]bool{}
	var out []netip.Addr
	for _, project := range d.Targets {
		clusters, err := s.Lister.ListClusters(ctx, project)
		if err != nil {
			return nil, sanitiseLookup(ctx, d.Name, err)
		}
		for _, c := range clusters {
			seen[c.Name] = true
			if !keepCluster(d, c.Name) || !c.Endpoint.IsValid() {
				continue
			}
			out = append(out, c.Endpoint)
		}
	}
	var missing []string
	for _, name := range d.Include {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, &ClusterMissingError{Destination: d.Name, Clusters: missing}
	}
	return out, nil
}

// keepCluster applies include and exclude; exclude wins.
func keepCluster(d Destination, name string) bool {
	if slices.Contains(d.Exclude, name) {
		return false
	}
	return len(d.Include) == 0 || slices.Contains(d.Include, name)
}

// GKE CLI defaults and bounds.
const (
	defaultGcloudBin = "gcloud"
	// maxClusterListBytes bounds the CLI output the parser reads.
	maxClusterListBytes = 4 << 20
	// maxClustersPerProject bounds the clusters one project may list.
	maxClustersPerProject = 512
)

// gkeListFormat asks gcloud for the two fields the source reads. The full
// Cluster resource also holds other addresses and credentials, and a
// contained run may write the CLI's output to a job log.
const gkeListFormat = "--format=json(name,endpoint)"

// GKELister lists Google Kubernetes Engine clusters with the gcloud CLI:
// `gcloud container clusters list --project P --format=json(name,endpoint)`,
// which covers every location and prints only the name and endpoint of each
// cluster. It runs only through a runner: the engine's when the context
// carries one, so the CLI runs inside the recorded containment, else Runner.
// With neither it refuses and starts no process. Running it as a named
// user's login is the caller's: Env is that login's environment, which
// needs only HOME, PATH and CLOUDSDK_CONFIG (a nil Env is an empty one,
// never the caller's). Pass no other variable: a contained run may store
// Env in its job definition.
type GKELister struct {
	Runner platform.CommandRunner
	Bin    string
	Env    []string
}

// ListClusters runs the CLI for one project and parses its JSON.
func (l GKELister) ListClusters(ctx context.Context, project string) ([]Cluster, error) {
	if err := ValidateName(project); err != nil {
		return nil, fmt.Errorf("%w: invalid project name", ErrClusterList)
	}
	r := platform.CommandRunnerFromContext(ctx)
	if r == nil {
		r = l.Runner
	}
	if r == nil {
		// No fallback to a direct child process: the source runs on the
		// apply context, which carries no contained runner.
		return nil, fmt.Errorf("%w: no command runner", ErrClusterList)
	}
	bin := l.Bin
	if bin == "" {
		bin = defaultGcloudBin
	}
	res, err := r.Run(ctx, platform.ExecSpec{
		Argv: []string{bin, "container", "clusters", "list", "--project", project, gkeListFormat, "--quiet"},
		Env:  slices.Clone(l.Env),
	})
	if err != nil {
		// Neither the argv nor the runner's text is kept: either can name an
		// address. Only a context error survives, so a cancel still matches.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%w: gcloud stopped: %w", ErrClusterList, ctxErr)
		}
		return nil, fmt.Errorf("%w: gcloud did not run", ErrClusterList)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%w: gcloud exited %d", ErrClusterList, res.ExitCode)
	}
	return ParseGKEClusters([]byte(res.Stdout))
}

// gkeCluster is the part of a GKE Cluster resource the source reads. Other
// fields are the vendor's and are ignored.
type gkeCluster struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
}

// ParseGKEClusters reads the JSON array `gcloud container clusters list
// --format=json(name,endpoint)` prints. Errors name no cluster value and no address.
func ParseGKEClusters(b []byte) ([]Cluster, error) {
	if len(b) > maxClusterListBytes {
		return nil, fmt.Errorf("%w: cluster list too large", ErrClusterList)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	var raw []gkeCluster
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%w: cluster list is not a JSON array of clusters", ErrClusterList)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing data after the cluster list", ErrClusterList)
	}
	if len(raw) > maxClustersPerProject {
		return nil, fmt.Errorf("%w: more than %d clusters", ErrClusterList, maxClustersPerProject)
	}
	out := make([]Cluster, 0, len(raw))
	for i, c := range raw {
		if err := ValidateName(c.Name); err != nil {
			return nil, fmt.Errorf("%w: cluster %d has an invalid name", ErrClusterList, i)
		}
		cl := Cluster{Name: c.Name}
		if ep := strings.TrimSpace(c.Endpoint); ep != "" {
			a, err := netip.ParseAddr(ep)
			if err != nil {
				return nil, fmt.Errorf("%w: cluster %q has an endpoint that is not an address", ErrClusterList, c.Name)
			}
			cl.Endpoint = a
		}
		out = append(out, cl)
	}
	return out, nil
}
