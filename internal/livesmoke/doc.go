// Package livesmoke holds the opt-in live smoke test for ticket 06
// (SPEC.md §5.4). It deliberately contains no production code — only
// the smoke test in smoke_test.go — so gated live checks can never
// bloat the shipped binary or drag down the default suite's coverage:
// by design the default `go test ./...` run skips them entirely.
package livesmoke
