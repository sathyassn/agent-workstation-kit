//go:build wskit_testhome

package cli

// testAccountHomeOverride lets external test binaries built with
// -tags wskit_testhome treat their temporary HOME as the account's system home.
// Release builds never include this file.
func testAccountHomeOverride(opts Options) string {
	return cleanResolvedHome(opts.Getenv(homeEnv))
}
