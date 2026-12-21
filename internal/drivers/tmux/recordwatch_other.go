//go:build !linux && !darwin

package tmux

// This platform has no file-change watch wired up, so a record's growth is
// noticed by the listing pass alone (muster #650). The mechanism is staged the
// same way the sandbox host layer is (#439): a platform whose notification API
// differs — ReadDirectoryChangesW on Windows — gets its own file beside this
// one rather than a stub that pretends to work.

func newWatchBackend() (watchBackend, error) {
	return nil, errWatchUnsupported
}
