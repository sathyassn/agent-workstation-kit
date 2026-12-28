//go:build !wskit_testhome

package cli

// testAccountHomeOverride returns the test-only account home override when
// compiled with -tags wskit_testhome. The ordinary build never overrides it.
func testAccountHomeOverride(Options) string { return "" }
