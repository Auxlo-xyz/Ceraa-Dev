package miniapp

import (
	"embed"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"ceraa/internal/gzembed"
)

// The dashboard ships inside the binary. A staged copy next to the executable
// used to be the only source of the page, so any run that forgot the staging
// step served a 404 through a perfectly healthy tunnel and reported nothing
// wrong except "Web didn't load". The disk copies in the data directory and
// next to the binary still win, so an operator can override the page; the
// embedded copy is the floor, never the ceiling.
//
// The files live under internal/miniapp/assets rather than a top-level
// directory because go:embed cannot reach outside its own package's tree,
// and one canonical copy beats two that drift. scripts/build.sh and
// scripts/release.sh stage from this same path.
//
//go:embed assets/index.html.gz assets/mascot.svg.gz
var embeddedGz embed.FS

// assets is the shipped page, decompressed on first use. Decompressing at
// init() charged every start of the binary for a page the operator may never
// open; the sync.Once moves that cost to the first web UI request.
var (
	assetsOnce sync.Once
	assetsMap  map[string][]byte
)

func assets() map[string][]byte {
	assetsOnce.Do(func() { assetsMap = mustAssets() })
	return assetsMap
}

func mustAssets() map[string][]byte {
	m := make(map[string][]byte, 2)
	for _, name := range []string{"index.html", "mascot.svg"} {
		gz, err := embeddedGz.ReadFile("assets/" + name + ".gz")
		if err != nil {
			panic("miniapp: missing embedded asset " + name + ": " + err.Error())
		}
		m[name] = gzembed.Decompress(gz)
	}
	return m
}

// embeddedAsset reads a shipped asset straight from the binary.
func embeddedAsset(name string) ([]byte, string, bool) {
	switch name {
	case "index.html", "mascot.svg":
	default:
		return nil, "", false
	}
	data, ok := assets()[name]
	if !ok {
		return nil, "", false
	}
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".html":
		return data, "text/html; charset=utf-8", true
	case ".svg":
		return data, "image/svg+xml", true
	}
	return data, http.DetectContentType(data), true
}
