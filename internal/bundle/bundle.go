// Package bundle resolves harness build layouts (dist, dist/<id>, dist/bin,
// or remote/) without requiring bundled executables on PATH.
package bundle

import (
	"os"
	"path/filepath"
)

// PrivateDir is the subdirectory beside an application executable that holds a
// bundled harness release (or a symlink to dist/) without exposing its binaries on PATH.
const PrivateDir = ".harness"

// Bin returns the resolved bin directory inside a harness build root (dist,
// dist/<id>, or dist/bin). Returns "" when root is empty or unreadable.
func Bin(root string) string {
	if root == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if sub := filepath.Join(root, "bin"); isDir(sub) {
		if resolved, err := filepath.EvalSymlinks(sub); err == nil {
			return resolved
		}
		return sub
	}
	if isDir(root) {
		return root
	}
	return ""
}

// Remote returns the remote payloads directory for a harness build root (dist,
// dist/<id>, dist/bin, or remote/). Returns "" when none exists.
func Remote(root string) string {
	if root == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if sub := filepath.Join(root, "remote"); isDir(sub) {
		return sub
	}
	if bin := Bin(root); bin != "" {
		if sub := filepath.Join(filepath.Dir(bin), "remote"); isDir(sub) {
			return sub
		}
	}
	if isDir(root) {
		return root
	}
	return ""
}

// BesideExecutable returns <exe-dir>/.harness when present beside the running binary.
func BesideExecutable() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	candidate := filepath.Join(filepath.Dir(self), PrivateDir)
	if isDir(candidate) {
		return candidate
	}
	return ""
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
