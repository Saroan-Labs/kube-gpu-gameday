package main

import (
	"runtime/debug"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	mod := &debug.BuildInfo{Main: debug.Module{Version: "v0.2.1"}}
	local := &debug.BuildInfo{Main: debug.Module{Version: "(devel)"},
		Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "e7edef1abcdef0123"}}}
	cases := []struct {
		name, v, c   string
		bi           *debug.BuildInfo
		ok           bool
		wantV, wantC string
	}{
		{"ldflags win", "0.2.0", "e7edef1", mod, true, "0.2.0", "e7edef1"},
		{"go install", "dev", "none", mod, true, "0.2.1", "none"},
		{"local build", "dev", "none", local, true, "dev", "e7edef1"},
		{"no build info", "dev", "none", nil, false, "dev", "none"},
	}
	for _, tc := range cases {
		gv, gc := resolveVersion(tc.v, tc.c, tc.bi, tc.ok)
		if gv != tc.wantV || gc != tc.wantC {
			t.Errorf("%s: got %s/%s, want %s/%s", tc.name, gv, gc, tc.wantV, tc.wantC)
		}
	}
}
