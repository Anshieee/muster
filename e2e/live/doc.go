// Package live is the live end-to-end suite: it talks to a real, deployed
// muster fleet over HTTP and creates real sessions on it. That work lives in
// the `//go:build live` test files beside this one, so an ordinary `go build
// ./...` or `go test ./...` compiles this file alone and contacts nothing.
//
// The reusable, service-free half of the suite is the sibling package
// `internal/kit`; this package is the thin orchestration over it.
//
// Run it as the operator, on the entry machine, with a real token:
//
//	MUSTER_E2E_LIVE=1 go test -tags live -count=1 -v -timeout 20m ./e2e/live/
//
// See docs/live-suite.md for prerequisites, tiers and how to read the report.
package live
