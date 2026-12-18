package bundle

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveLayouts(t *testing.T) {
	root := t.TempDir()
	// Resolve temp dir symlinks (e.g. /var -> /private/var on macOS) to compare canonical paths.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	dist := filepath.Join(root, "dist")
	release := filepath.Join(dist, "darwin-arm64-abc123")
	bin := filepath.Join(release, "bin")
	remote := filepath.Join(release, "remote")
	for _, d := range []string{bin, filepath.Join(remote, "linux-amd64")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("darwin-arm64-abc123", "bin"), filepath.Join(dist, "bin")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "app", PrivateDir)
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dist, link); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{
		"dist":       dist,
		"dist/bin":   filepath.Join(dist, "bin"),
		"release":    release,
		"private":    link,
		"bin direct": bin,
	} {
		if got := Bin(path); got != bin {
			t.Errorf("%s: Bin(%q) = %q, want %q", name, path, got, bin)
		}
		if got := Remote(path); got != remote {
			t.Errorf("%s: Remote(%q) = %q, want %q", name, path, got, remote)
		}
	}
	if got := Remote(remote); got != remote {
		t.Errorf("Remote(remote) = %q, want %q", got, remote)
	}
	if got := Bin(filepath.Join(root, "missing")); got != "" {
		t.Errorf("Bin(missing) = %q", got)
	}
	if got := Remote(filepath.Join(root, "missing")); got != "" {
		t.Errorf("Remote(missing) = %q", got)
	}
}
