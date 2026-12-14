//go:build !unix

package opencode

// adoptSupported is false off unix: a server cannot outlive the service there
// (reap_windows.go), so there is never an engine to adopt (muster #576).
const adoptSupported = false

func readEngine(pid int, root, bin string) (serverProc, string, string, error) {
	return serverProc{}, "", "", errAdoptUnsupported
}

func pidAlive(pid int) bool { return false }
