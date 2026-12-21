//go:build darwin

package lock

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSyncDirFDWithDarwinFallback(t *testing.T) {
	cases := []struct {
		name              string
		fullSyncErrs      []error
		fallbackErrs      []error
		wantErr           error
		wantFullSyncCalls int
		wantFallbackCalls int
	}{
		{
			name:              "F_FULLFSYNC succeeds",
			fullSyncErrs:      []error{nil},
			wantFullSyncCalls: 1,
		},
		{
			name:              "F_FULLFSYNC retries EINTR then succeeds",
			fullSyncErrs:      []error{unix.EINTR, nil},
			wantFullSyncCalls: 2,
		},
		{
			name:              "ENOTSUP falls back to fsync and retries EINTR",
			fullSyncErrs:      []error{unix.ENOTSUP},
			fallbackErrs:      []error{unix.EINTR, nil},
			wantFullSyncCalls: 1,
			wantFallbackCalls: 2,
		},
		{
			name:              "EINVAL falls back to fsync",
			fullSyncErrs:      []error{unix.EINVAL},
			fallbackErrs:      []error{nil},
			wantFullSyncCalls: 1,
			wantFallbackCalls: 1,
		},
		{
			name:              "unexpected F_FULLFSYNC error does not fall back",
			fullSyncErrs:      []error{unix.EIO},
			wantErr:           unix.EIO,
			wantFullSyncCalls: 1,
		},
		{
			name:              "fallback fsync error is returned",
			fullSyncErrs:      []error{unix.ENOTSUP},
			fallbackErrs:      []error{unix.EIO},
			wantErr:           unix.EIO,
			wantFullSyncCalls: 1,
			wantFallbackCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fullCalls := 0
			fallbackCalls := 0
			err := syncDirFDWith(
				3,
				func(int) error {
					err := tc.fullSyncErrs[fullCalls]
					fullCalls++
					return err
				},
				func(int) error {
					err := tc.fallbackErrs[fallbackCalls]
					fallbackCalls++
					return err
				},
			)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("syncDirFDWith() = %v, want %v", err, tc.wantErr)
			}
			if fullCalls != tc.wantFullSyncCalls {
				t.Fatalf("fullSync calls = %d, want %d", fullCalls, tc.wantFullSyncCalls)
			}
			if fallbackCalls != tc.wantFallbackCalls {
				t.Fatalf("fallback calls = %d, want %d", fallbackCalls, tc.wantFallbackCalls)
			}
		})
	}
}
