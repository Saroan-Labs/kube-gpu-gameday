package main

import (
	"runtime/debug"
	"strings"
)

// Release binaries get version and commit from -ldflags. Builds made with
// `go install module@vX.Y.Z` don't, so fall back to the module build info.
func init() {
	bi, ok := debug.ReadBuildInfo()
	version, commit = resolveVersion(version, commit, bi, ok)
}

func resolveVersion(v, c string, bi *debug.BuildInfo, ok bool) (string, string) {
	if !ok || bi == nil {
		return v, c
	}
	if v == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		v = strings.TrimPrefix(bi.Main.Version, "v")
	}
	if c == "none" {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				c = s.Value[:7]
			}
		}
	}
	return v, c
}
