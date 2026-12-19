//go:build !unix

package opencode

// scanLeftoverEngines finds nothing off unix: without a process table to read
// there is no leak to look for, and a server cannot outlive the service here
// anyway (reap_windows.go). The guard is then a no-op that never fails a run.
func scanLeftoverEngines() []int { return nil }
