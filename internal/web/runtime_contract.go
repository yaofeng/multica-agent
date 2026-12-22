package web

import "path/filepath"

// Runtime takeover and run-lock contract shared by serve and the legacy
// entrypoint in later milestone-2 segments.
//
// Both files live inside ~/.multica, which is the baseline Compose mount
// ./data/multica:/home/ubuntu/.multica. That makes them visible to entrypoints
// that do not load docker-compose.web.yml; they never use the host-shared
// ~/.claude or /workspace mounts. The Multica CLI enumerates
// ~/.multica/profiles/* for profiles and does not enumerate arbitrary sibling
// directories, so web-runtime is intentionally kept outside profiles/.
//
// takeover.json is persistent ownership (Web has taken over runtime tool
// rendering/daemon ownership). runtime.lock is a kernel flock representing a
// live owner; the kernel releases it on process exit and the lock file itself
// is never deleted. A stale marker without a held lock still belongs to Web:
// legacy entrypoints must not auto-reclaim or delete it, while serve may
// reacquire the lock on its next start. Malformed marker state is treated as
// owned. Segment B/C implement the read/acquire behavior using these paths.
const (
	RuntimeContractDirName    = "web-runtime"
	RuntimeTakeoverMarkerName = "takeover.json"
	RuntimeLockFileName       = "runtime.lock"
	RuntimeContractOwner      = "multica-web"
)

type TakeoverMarker struct {
	Version int    `json:"version"`
	Owner   string `json:"owner"`
	Profile string `json:"profile"`
}

type RuntimeContractPaths struct {
	Dir    string
	Marker string
	Lock   string
}

// RuntimeContractForHome returns the contract paths underneath the runtime
// profile root (~/.multica) for a given HOME directory.
func RuntimeContractForHome(home string) RuntimeContractPaths {
	dir := filepath.Join(home, ".multica", RuntimeContractDirName)
	return RuntimeContractPaths{
		Dir:    dir,
		Marker: filepath.Join(dir, RuntimeTakeoverMarkerName),
		Lock:   filepath.Join(dir, RuntimeLockFileName),
	}
}
