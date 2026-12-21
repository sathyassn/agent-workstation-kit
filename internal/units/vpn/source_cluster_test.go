package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// fakeLister answers ListClusters per project.
type fakeLister struct {
	projects map[string][]Cluster
	err      error
	calls    []string
}

func (l *fakeLister) ListClusters(_ context.Context, project string) ([]Cluster, error) {
	l.calls = append(l.calls, project)
	if l.err != nil {
		return nil, l.err
	}
	return l.projects[project], nil
}

func clusterDest(projects, include, exclude []string) Destination {
	return Destination{Name: "gke", Kind: KindCloudCluster, Targets: projects, Include: include, Exclude: exclude, CheckPort: 443}
}

func sortedAddrs(as []netip.Addr) []netip.Addr {
	out := slices.Clone(as)
	slices.SortFunc(out, func(a, b netip.Addr) int { return a.Compare(b) })
	return out
}

func TestClusterSourceIncludeAndExclude(t *testing.T) {
	lister := &fakeLister{projects: map[string][]Cluster{
		"acme-prod": {{Name: "alpha", Endpoint: pub4(1)}, {Name: "beta", Endpoint: pub4(2)}, {Name: "gamma", Endpoint: pub6(3)}},
		"acme-lab":  {{Name: "delta", Endpoint: pub4(4)}, {Name: "private-only"}},
	}}
	cases := []struct {
		name     string
		projects []string
		include  []string
		exclude  []string
		want     []netip.Addr
	}{
		{"every cluster covered", []string{"acme-prod"}, nil, nil, []netip.Addr{pub4(1), pub4(2), pub6(3)}},
		{"include keeps only named", []string{"acme-prod"}, []string{"alpha", "gamma"}, nil, []netip.Addr{pub4(1), pub6(3)}},
		{"exclude drops named", []string{"acme-prod"}, nil, []string{"beta"}, []netip.Addr{pub4(1), pub6(3)}},
		{"exclude wins over include", []string{"acme-prod"}, []string{"alpha", "beta"}, []string{"beta"}, []netip.Addr{pub4(1)}},
		{"projects are joined", []string{"acme-lab", "acme-prod"}, nil, []string{"gamma"}, []netip.Addr{pub4(1), pub4(2), pub4(4)}},
		{"no endpoint adds nothing", []string{"acme-lab"}, []string{"private-only"}, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClusterSource{Lister: lister}.Resolve(context.Background(), clusterDest(tc.projects, tc.include, tc.exclude))
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if !slices.Equal(sortedAddrs(got), sortedAddrs(tc.want)) {
				t.Fatalf("got %d addresses, want %d", len(got), len(tc.want))
			}
		})
	}
}

func TestClusterSourceMissingIncludeIsNamed(t *testing.T) {
	lister := &fakeLister{projects: map[string][]Cluster{"acme-prod": {{Name: "alpha", Endpoint: pub4(1)}}}}
	_, err := ClusterSource{Lister: lister}.Resolve(context.Background(), clusterDest([]string{"acme-prod"}, []string{"alpha", "renamed"}, nil))
	var missing *ClusterMissingError
	if !errors.As(err, &missing) || !errors.Is(err, ErrResolve) {
		t.Fatalf("err = %v, want a ClusterMissingError matching ErrResolve", err)
	}
	if missing.Destination != "gke" || !slices.Equal(missing.Clusters, []string{"renamed"}) {
		t.Fatalf("missing = %+v", missing)
	}
	// resolveAll passes it through instead of flattening it.
	_, err = resolveAll(context.Background(), map[Kind]Source{KindCloudCluster: ClusterSource{Lister: lister}},
		[]Destination{clusterDest([]string{"acme-prod"}, []string{"renamed"}, nil)}, Protected{})
	if !errors.As(err, &missing) || !strings.Contains(err.Error(), "renamed") {
		t.Fatalf("resolveAll err = %v", err)
	}
}

func TestClusterSourceErrorsAreSanitised(t *testing.T) {
	leaky := errors.New("listing failed via " + pub4(9).String())
	_, err := ClusterSource{Lister: &fakeLister{err: leaky}}.Resolve(context.Background(), clusterDest([]string{"acme-prod"}, nil, nil))
	var re *ResolveError
	if !errors.As(err, &re) || re.Destination != "gke" {
		t.Fatalf("err = %v, want a ResolveError for gke", err)
	}
	assertNoAddress(t, "lister error", err.Error())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ClusterSource{Lister: &fakeLister{err: context.Canceled}}.Resolve(ctx, clusterDest([]string{"acme-prod"}, nil, nil))
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrResolve) {
		t.Fatalf("cancelled err = %v", err)
	}

	_, err = ClusterSource{}.Resolve(context.Background(), clusterDest([]string{"acme-prod"}, nil, nil))
	if !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("nil lister err = %v", err)
	}
}

func TestClusterSourceEndpointsMeetTheSafetyRules(t *testing.T) {
	lister := &fakeLister{projects: map[string][]Cluster{"acme-prod": {{Name: "alpha", Endpoint: pub4(1)}, {Name: "internal", Endpoint: priv4(5)}}}}
	sources := map[Kind]Source{KindCloudCluster: ClusterSource{Lister: lister}}
	_, err := resolveAll(context.Background(), sources, []Destination{clusterDest([]string{"acme-prod"}, nil, nil)}, Protected{})
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Destination != "gke" || refused.Reason != ReasonPrivate {
		t.Fatalf("err = %v, want a private-address refusal for gke", err)
	}
	assertNoAddress(t, "refusal", err.Error())
	got, err := resolveAll(context.Background(), sources, []Destination{clusterDest([]string{"acme-prod"}, nil, []string{"internal"})}, Protected{})
	if err != nil || len(got["gke"]) != 1 {
		t.Fatalf("with the private cluster excluded: %v %v", got, err)
	}
}

// gkeJSON builds a gcloud cluster list from name and endpoint pairs, with a
// vendor field the parser must ignore.
func gkeJSON(t *testing.T, pairs ...string) string {
	t.Helper()
	var list []map[string]any
	for i := 0; i+1 < len(pairs); i += 2 {
		list = append(list, map[string]any{"name": pairs[i], "endpoint": pairs[i+1], "location": "lab-1", "nodePools": []any{}})
	}
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParseGKEClusters(t *testing.T) {
	got, err := ParseGKEClusters([]byte(gkeJSON(t, "alpha", pub4(1).String(), "beta", "", "gamma", pub6(3).String())))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []Cluster{{Name: "alpha", Endpoint: pub4(1)}, {Name: "beta"}, {Name: "gamma", Endpoint: pub6(3)}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got, err := ParseGKEClusters([]byte("[]")); err != nil || len(got) != 0 {
		t.Fatalf("empty list: %v %v", got, err)
	}

	tooMany := "[" + strings.Repeat(`{"name":"a1"},`, maxClustersPerProject) + `{"name":"a1"}]`
	bad := map[string]string{
		"not JSON":         "not json",
		"an object":        `{"name":"alpha"}`,
		"trailing data":    "[] []",
		"invalid name":     `[{"name":"Alpha_1"}]`,
		"empty name":       `[{"name":""}]`,
		"endpoint no addr": `[{"name":"alpha","endpoint":"master.example.org"}]`,
		"too many":         tooMany,
		"too large":        "[" + strings.Repeat(" ", maxClusterListBytes) + "]",
	}
	for name, input := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := ParseGKEClusters([]byte(input))
			if !errors.Is(err, ErrClusterList) {
				t.Fatalf("err = %v, want ErrClusterList", err)
			}
			if strings.Contains(err.Error(), "master.example.org") || strings.Contains(err.Error(), "Alpha_1") {
				t.Fatalf("error quotes the input: %v", err)
			}
		})
	}
}

func TestGKEListerRunsTheCLI(t *testing.T) {
	argv := "gcloud container clusters list --project acme-prod --format=json(name,endpoint) --quiet"
	r := &fakeRunner{replies: map[string]platform.ExecResult{argv: {Stdout: gkeJSON(t, "alpha", pub4(1).String())}}}
	env := []string{"HOME=/var/empty", "PATH=/usr/bin"}
	l := GKELister{Runner: r, Env: env}
	got, err := l.ListClusters(context.Background(), "acme-prod")
	if err != nil || len(got) != 1 || got[0].Endpoint != pub4(1) {
		t.Fatalf("ListClusters: %+v %v", got, err)
	}
	if len(r.calls) != 1 || strings.Join(r.calls[0], " ") != argv {
		t.Fatalf("calls = %v", r.calls)
	}

	// The engine's runner, carried in the context, wins over the field.
	engine := &fakeRunner{replies: map[string]platform.ExecResult{argv: {Stdout: "[]"}}}
	if _, err := l.ListClusters(platform.WithCommandRunner(context.Background(), engine), "acme-prod"); err != nil || len(engine.calls) != 1 || len(r.calls) != 1 {
		t.Fatalf("context runner not used: %v", err)
	}
}

func TestGKEListerPassesTheLoginEnvironment(t *testing.T) {
	rec := &envRunner{}
	env := []string{"HOME=/var/empty", "CLOUDSDK_CONFIG=/var/empty/gcloud"}
	if _, err := (GKELister{Runner: rec, Env: env}).ListClusters(context.Background(), "acme-prod"); err != nil {
		t.Fatalf("ListClusters: %v", err)
	}
	if !slices.Equal(rec.env, env) {
		t.Fatalf("env = %v", rec.env)
	}
	if _, err := (GKELister{Runner: rec}).ListClusters(context.Background(), "acme-prod"); err != nil || len(rec.env) != 0 {
		t.Fatalf("a nil Env must run with an empty environment, got %v %v", rec.env, err)
	}
}

// envRunner records the environment of the last run and answers an empty list.
type envRunner struct{ env []string }

func (r *envRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	r.env = slices.Clone(spec.Env)
	return platform.ExecResult{Stdout: "[]"}, nil
}

func TestGKEListerErrorsQuoteNothing(t *testing.T) {
	leak := pub4(7).String()
	cases := map[string]*fakeRunner{
		"runner error": {err: errors.New("exec failed near " + leak)},
		"non-zero exit": {replies: map[string]platform.ExecResult{
			"gcloud container clusters list --project acme-prod --format=json(name,endpoint) --quiet": {ExitCode: 1, Stderr: "denied from " + leak},
		}},
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := (GKELister{Runner: r}).ListClusters(context.Background(), "acme-prod")
			if !errors.Is(err, ErrClusterList) {
				t.Fatalf("err = %v", err)
			}
			assertNoAddress(t, "lister error", err.Error())
			if strings.Contains(err.Error(), "--project") {
				t.Fatalf("error quotes the argv: %v", err)
			}
		})
	}
	r := &fakeRunner{}
	if _, err := (GKELister{Runner: r}).ListClusters(context.Background(), "Bad_Project"); !errors.Is(err, ErrClusterList) || len(r.calls) != 0 {
		t.Fatalf("invalid project ran the CLI: %v %d", err, len(r.calls))
	}
}

// TestGKEListerWithoutRunnerStartsNothing: with no runner on the context and
// none on the lister, the CLI is refused and no process starts.
func TestGKEListerWithoutRunnerStartsNothing(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "gcloud")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n: > "+marker+"\necho '[]'\n"), 0o700); err != nil { //nolint:gosec // the fake CLI must be executable to prove it never runs; owner-only in a test temp dir
		t.Fatal(err)
	}
	_, err := (GKELister{Bin: bin}).ListClusters(context.Background(), "acme-prod")
	if !errors.Is(err, ErrClusterList) {
		t.Fatalf("got %v, want ErrClusterList", err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("the CLI ran without a runner: %v", statErr)
	}
}

// TestClusterDestinationJourney drives a cloud-cluster destination from
// config through the GKE lister, the safety rules, the dead-man timer and the
// route table to the published status, which shows names and counts only.
func TestClusterDestinationJourney(t *testing.T) {
	for _, osName := range bothOS {
		t.Run(osName, func(t *testing.T) {
			h := newHarness(t, osName)
			argv := "gcloud container clusters list --project acme-prod --format=json(name,endpoint) --quiet"
			runner := &fakeRunner{replies: map[string]platform.ExecResult{argv: {Stdout: gkeJSON(t,
				"alpha", pub4(11).String(), "beta", pub6(12).String(), "internal", priv4(13).String(), "pending", "")}}}
			h.unit = h.build(Options{Sources: map[Kind]Source{KindCloudCluster: ClusterSource{Lister: GKELister{Runner: runner}}}})

			cfg := h.config()
			cfg[KeyDestinations] = "db, api, gke"
			cfg["network.vpn.destination.gke.kind"] = string(KindCloudCluster)
			cfg["network.vpn.destination.gke.targets"] = "acme-prod"
			cfg["network.vpn.destination.gke.exclude"] = "internal"
			cfg["network.vpn.destination.gke.check_port"] = "443"

			p := h.plan(cfg)
			if err := h.apply(p); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			// api 2, db 2, gke 2 (alpha and beta; internal excluded, pending has no endpoint).
			if h.table.count() != 6 || h.log.list()[0] != "arm" {
				t.Fatalf("routes = %d, ops = %v", h.table.count(), h.log.list())
			}
			statusFile, ok := h.tx.File(h.unit.Paths().Status)
			if !ok {
				t.Fatal("no status file")
			}
			st, err := DecodeStatus(statusFile.Data)
			if err != nil || st.State != StateUp || st.RoutesWanted != 6 || st.RoutesPresent != 6 {
				t.Fatalf("status = %+v %v", st, err)
			}
			assertNoAddress(t, "published status", string(statusFile.Data))
			assertNoAddress(t, "events", eventsText(h.tx.Events()))
			res, err := h.unit.Verify(context.Background(), p)
			if err != nil || res.Outcome != contract.OutcomeVerified {
				t.Fatalf("Verify: %+v %v", res, err)
			}
		})
	}
}
