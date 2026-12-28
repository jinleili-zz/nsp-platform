package version

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	const (
		appCommit      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		platformCommit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		pseudoVersion  = "v0.3.14-0.20261208142208-bbbbbbbbbbbb"
	)
	settings := []debug.BuildSetting{
		{Key: "vcs", Value: "git"},
		{Key: "vcs.revision", Value: appCommit},
		{Key: "vcs.modified", Value: "true"},
	}
	dependency := func(v string, replacement *debug.Module) *debug.BuildInfo {
		return &debug.BuildInfo{
			Main:     debug.Module{Path: "example.com/app"},
			Settings: settings,
			Deps: []*debug.Module{
				{Path: modulePath + "/other", Version: "v1.0.0"},
				{Path: modulePath, Version: v, Replace: replacement},
			},
		}
	}
	local := &debug.Module{Path: "/tmp/platform", Version: "(devel)"}
	fork := &debug.Module{Path: "example.com/fork", Version: "v1.2.3"}
	mainModule := &debug.BuildInfo{
		Main:     debug.Module{Path: modulePath, Version: "v0.3.13"},
		Settings: settings,
	}
	for _, tt := range []struct {
		name                   string
		info                   *debug.BuildInfo
		stamp, version, commit string
	}{
		{"no build info", nil, "", "unknown", "unknown"},
		{"stamp only", nil, platformCommit, "unknown", platformCommit},
		{"missing", &debug.BuildInfo{}, "", "not linked", "unknown"},
		{"main", mainModule, "", "v0.3.13", appCommit + "-dirty"},
		{"tag ignores app git", dependency("v0.3.13", nil), "", "v0.3.13", "unknown"},
		{"tag with stamp", dependency("v0.3.13", nil), platformCommit, "v0.3.13", platformCommit},
		{"pseudo", dependency(pseudoVersion, nil), "", pseudoVersion, "bbbbbbbbbbbb"},
		{"full beats short", dependency(pseudoVersion, nil), platformCommit, pseudoVersion, platformCommit},
		{"prerelease", dependency("v1.2.3-rc.1-bbbbbbbbbbbb", nil), "", "v1.2.3-rc.1-bbbbbbbbbbbb", "unknown"},
		{"workspace", dependency("(devel)", nil), "", "devel", "unknown"},
		{"local hides original", dependency(pseudoVersion, local), "", "local (devel)", "unknown"},
		{"local stamped", dependency("v0.3.12", local), platformCommit + "-dirty", "local (devel)", platformCommit + "-dirty"},
		{"fork", dependency(pseudoVersion, fork), "", "example.com/fork@v1.2.3 (replaced)", "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, c := resolve(tt.info, tt.stamp)
			if v != tt.version || c != tt.commit {
				t.Fatalf("got (%q, %q), want (%q, %q)", v, c, tt.version, tt.commit)
			}
		})
	}
}
