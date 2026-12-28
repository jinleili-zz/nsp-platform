// Package version reports the nsp-platform code linked into the running program.
package version

import (
	"regexp"
	"runtime/debug"
	"sync"
)

const modulePath = "github.com/jinleili-zz/nsp-platform"

// Set at link time with -X github.com/jinleili-zz/nsp-platform/version.gitCommit=...
var gitCommit string

var read = sync.OnceValues(func() (string, string) {
	info, _ := debug.ReadBuildInfo()
	return resolve(info, gitCommit)
})

// Current returns the platform module version for display, including any
// replacement. Local replacements never reveal filesystem paths.
func Current() string {
	v, _ := read()
	return v
}

// Commit returns the platform Git revision, or "unknown" if unavailable.
// A pseudo-version may provide only a short revision. A modified checkout
// stamped by the build helper carries a "-dirty" suffix.
func Commit() string {
	_, commit := read()
	return commit
}

func resolve(info *debug.BuildInfo, commit string) (string, string) {
	if info == nil {
		return "unknown", revision("", commit)
	}
	if info.Main.Path == modulePath {
		if commit == "" {
			commit = mainRevision(info.Settings)
		}
		return describe(&info.Main, commit)
	}
	for _, dep := range info.Deps {
		if dep.Path == modulePath {
			return describe(dep, commit)
		}
	}
	return "not linked", "unknown"
}

func describe(m *debug.Module, commit string) (string, string) {
	replaced := m.Replace != nil
	if replaced {
		m = m.Replace
	}
	v := m.Version
	if v == "" || v == "(devel)" {
		v = "devel"
		if replaced {
			v = "local (devel)"
		}
	} else if replaced {
		v = m.Path + "@" + v + " (replaced)"
	}
	return v, revision(m.Version, commit)
}

func mainRevision(settings []debug.BuildSetting) string {
	var vcs, rev string
	var dirty bool
	for _, s := range settings {
		switch s.Key {
		case "vcs":
			vcs = s.Value
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if vcs != "git" || rev == "" {
		return ""
	}
	if dirty {
		rev += "-dirty"
	}
	return rev
}

// Match Go's Git pseudo-version forms, not arbitrary prerelease tags.
var pseudo = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.(?:0-|[0-9]+-(?:[0-9A-Za-z.-]+\.)?0\.)[0-9]{14}-([0-9a-f]{12})(?:\+incompatible)?$`)

func revision(v, commit string) string {
	if commit != "" {
		return commit
	}
	if match := pseudo.FindStringSubmatch(v); match != nil {
		return match[1]
	}
	return "unknown"
}
