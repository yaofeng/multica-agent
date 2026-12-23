//go:build !linux && !darwin

package web

// processGroupOwned refuses ownership proof on platforms without a supported
// process environment reader, so cleanup only probes and never signals.
func processGroupOwned(pid int, marker string) bool {
	return false
}
