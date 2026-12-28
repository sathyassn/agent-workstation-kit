package resourcelimits

import (
	"strings"
	"testing"
)

func TestHeavyJobLimitDefaultFollowsMemoryAndCores(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		memGiB uint64
		cores  int
		want   int
		reason []string
	}{
		{name: "16 GiB has room for one", memGiB: 16, cores: 10, want: 1, reason: []string{"memory allows 0", "16.0 GiB", "reserve of 8.3 GiB"}},
		{name: "24 GiB", memGiB: 24, cores: 10, want: 1, reason: []string{"memory allows 1", "cores allow 2"}},
		{name: "32 GiB", memGiB: 32, cores: 10, want: 2, reason: []string{"memory allows 2", "cores allow 2"}},
		{name: "cores are the smaller number", memGiB: 64, cores: 10, want: 2, reason: []string{"memory allows 6", "cores allow 2 (10 minus 2 reserved, 4 for each job)"}},
		{name: "128 GiB", memGiB: 128, cores: 16, want: 3, reason: []string{"cores allow 3"}},
		{name: "one core", memGiB: 64, cores: 1, want: 1, reason: []string{"cores allow 0"}},
		{name: "memory unreadable", memGiB: 0, cores: 10, want: 1, reason: []string{"could not be read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ComputeHeavyJobLimit(tc.memGiB*KiBPerGiB, tc.cores, HeavyJobConfig{})
			if got.Jobs != tc.want || got.Source != SourceFormula {
				t.Fatalf("limit = %d (%s), want %d (formula); reason %q", got.Jobs, got.Source, tc.want, got.Reason)
			}
			for _, want := range tc.reason {
				if !strings.Contains(got.Reason, want) {
					t.Errorf("reason %q does not say %q", got.Reason, want)
				}
			}
		})
	}
}

func TestHeavyJobLimitUsesTheProfile(t *testing.T) {
	t.Parallel()
	const total = 24 * KiBPerGiB
	jobs, headless, percent, noCores := 5, 2.0, 5, 0

	got := ComputeHeavyJobLimit(total, 10, HeavyJobConfig{Jobs: &jobs})
	if got.Jobs != 5 || got.Source != SourceOverride {
		t.Fatalf("explicit limit = %d (%s), want 5 (override)", got.Jobs, got.Source)
	}
	for _, want := range []string{"resources.heavy_jobs", "the default here is 1"} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("reason %q does not say %q", got.Reason, want)
		}
	}

	// A smaller memory reserve in the profile leaves room for a second job.
	if got := ComputeHeavyJobLimit(total, 10, HeavyJobConfig{ReserveFixedGiB: &headless}); got.Jobs != 2 {
		t.Errorf("limit with a 2 GiB fixed reserve = %d, want 2 (%s)", got.Jobs, got.Reason)
	}
	if got := ComputeHeavyJobLimit(total, 10, HeavyJobConfig{MemoryReservePercent: &percent}); got.Jobs != 2 {
		t.Errorf("limit with a 5%% reserve = %d, want 2 (%s)", got.Jobs, got.Reason)
	}
	// 12 cores with none reserved allow 3 jobs; the default reserve of 2 allows 2.
	if got := ComputeHeavyJobLimit(64*KiBPerGiB, 12, HeavyJobConfig{ReserveCores: &noCores}); got.Jobs != 3 {
		t.Errorf("limit with no reserved cores = %d, want 3 (%s)", got.Jobs, got.Reason)
	}
}
