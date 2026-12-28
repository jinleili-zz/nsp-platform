package version

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the helper offline. The business module selects a release while
// the platform checkout has already moved past that release.
func TestLinkerFlags(t *testing.T) {
	if testing.Short() {
		t.Skip("requires git and go")
	}
	for _, tool := range []string{"git", "sh", "awk", "sed", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable", tool)
		}
	}
	root := t.TempDir()
	repo := filepath.Join(root, "platform")
	script, err := filepath.Abs("ldflags.sh")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "file://"+filepath.ToSlash(root)+"/proxy")
	t.Setenv("GOMODCACHE", filepath.Join(root, "cache"))
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOSUMDB", "off")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", cmd, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write(filepath.Join(repo, "go.mod"), "module "+modulePath+"\n\ngo 1.25.6\n")
	run("git", "init", "-q", repo)
	run("git", "-C", repo, "add", "go.mod")
	commit := func() string {
		run("git", "-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com",
			"commit", "--no-gpg-sign", "--allow-empty", "-qm", "test")
		return run("git", "-C", repo, "rev-parse", "HEAD")
	}
	tagged := commit()
	run("git", "-C", repo, "tag", "v1.0.0")
	head := commit()
	write(filepath.Join(root, "proxy", modulePath, "@v", "v1.0.0.info"),
		`{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`)
	app := "module example.com/app\n\ngo 1.25.6\n\nrequire " + modulePath + " v1.0.0\n"
	write(filepath.Join(root, "go.mod"), app)
	check := func(want string) {
		t.Helper()
		if got := run("sh", script, repo); got != "-X "+modulePath+"/version.gitCommit="+want {
			t.Fatalf("flags = %q, want commit %s", got, want)
		}
	}
	check(tagged)
	write(filepath.Join(root, "go.mod"), app+"replace "+modulePath+" => ./platform\n")
	check(head)
	write(filepath.Join(repo, "untracked"), "test")
	check(head + "-dirty")
}
