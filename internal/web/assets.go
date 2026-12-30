package web

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"strings"
	"sync"
)

var (
	staticAssetVersionsOnce sync.Once
	staticAssetVersions     map[string]string
)

// staticAssetVersion returns a short content hash for an embedded static file
// so templates can build versioned URLs without a build step.
func staticAssetVersion(name string) string {
	staticAssetVersionsOnce.Do(func() {
		staticAssetVersions = make(map[string]string)
		entries, err := fs.ReadDir(webAssets, "static")
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			data, readErr := fs.ReadFile(webAssets, "static/"+entry.Name())
			if readErr != nil {
				continue
			}
			sum := sha256.Sum256(data)
			staticAssetVersions[entry.Name()] = hex.EncodeToString(sum[:])[:12]
		}
	})
	return staticAssetVersions[name]
}

func assetURL(name string) string {
	name = strings.TrimPrefix(name, "/")
	name = strings.TrimPrefix(name, "static/")
	if version := staticAssetVersion(name); version != "" {
		return "/static/" + name + "?v=" + version
	}
	return "/static/" + name
}
