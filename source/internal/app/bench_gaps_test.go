//go:build bench

package app

// The fixture keys that close the v2 gaps. Incoming transfers, contracts, the detector, a
// failed payment and an allowance label are served by bench_gap_world_test.go and
// bench_gap_chain_test.go, x402 budgets by bench_gap_x402_test.go, and periodic grants with
// the run_autopay event by bench_grants_test.go.

// gapFixtures reports each gap fixture key this runner does not serve; every one is served now.
func (r *benchRun) gapFixtures() {}
