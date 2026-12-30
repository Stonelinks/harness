package sshremote

import (
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func providerWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil { //nolint:gosec // executable fixture scripts
		t.Fatal(err)
	}
}

func providerPin(id, version string) ProviderCLI {
	prefix := map[string]string{"claude": "claude", "codex": "codex", "antigravity": "agy"}[id]
	expect := id + " " + version
	switch id {
	case "codex":
		expect = "codex-cli " + version
	case "antigravity":
		expect = strings.SplitN(version, "-", 2)[0]
	}
	return ProviderCLI{ID: id, Version: version, Expect: expect, Directory: prefix + "-" + version + "-linux-arm64", URL: "https://example.invalid/" + id + ".tgz", SHA512: strings.Repeat("ab", 64)}
}

func TestProviderCLIsManifest(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HARNESS_REMOTE_PAYLOADS", root)
	cli := providerPin("codex", "0.178.0")
	pins := []ProviderCLI{providerPin("claude", "1.2.3"), cli, providerPin("antigravity", "1.6.3-deadbeef")}
	data, err := json.Marshal(pins)
	if err != nil {
		t.Fatal(err)
	}
	providerWrite(t, filepath.Join(root, "linux-arm64", "lib", providerManifest), string(data))
	providerWrite(t, filepath.Join(root, "linux-arm64", "sha256"), "abc\n")
	got, err := ProviderCLIs("", "Linux arm64")
	if err != nil || got["codex"] != cli {
		t.Fatalf("ProviderCLIs = %+v, %v", got, err)
	}
	providerWrite(t, filepath.Join(root, "linux-amd64", "sha256"), "xyz\n")
	if got, err := ProviderCLIs("", "Linux x86_64"); err != nil || len(got) != 0 {
		t.Fatalf("old payload manifest = %v, %v; want empty legacy fallback", got, err)
	}
	providerWrite(t, filepath.Join(root, "linux-amd64", "lib", providerManifest), string(data))
	if _, err := ProviderCLIs("", "Linux x86_64"); err == nil || !strings.Contains(err.Error(), "wrong platform") {
		t.Fatalf("accepted another platform's manifest: %v", err)
	}
	data, _ = json.Marshal([]ProviderCLI{cli})
	providerWrite(t, filepath.Join(root, "linux-arm64", "lib", providerManifest), string(data))
	if _, err := ProviderCLIs("", "Linux arm64"); err == nil || !strings.Contains(err.Error(), "missing provider") {
		t.Fatalf("incomplete manifest fell back or returned the wrong error: %v", err)
	}
	pins[1].SHA512 = "not-a-digest"
	data, _ = json.Marshal(pins)
	providerWrite(t, filepath.Join(root, "linux-arm64", "lib", providerManifest), string(data))
	if _, err := ProviderCLIs("", "Linux arm64"); err == nil {
		t.Fatal("accepted an invalid checksum in a manifest")
	}
}

func providerArchive(t *testing.T, cli ProviderCLI, version string) string {
	t.Helper()
	root := t.TempDir()
	path := "package/claude"
	switch cli.ID {
	case "codex":
		path = "package/vendor/test-triple/bin/codex"
	case "antigravity":
		path = "antigravity"
	}
	providerWrite(t, filepath.Join(root, path), "#!/bin/sh\necho '"+version+"'\n")
	archive := filepath.Join(t.TempDir(), "provider.tgz")
	cmd := exec.CommandContext(t.Context(), "tar", "-czf", archive, "-C", root, strings.Split(path, "/")[0]) // #nosec G204 -- Temporary fixture archive and source.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pack fixture: %v\n%s", err, out)
	}
	return archive
}

func providerDigest(t *testing.T, archive string) string {
	t.Helper()
	data, err := os.ReadFile(archive) //nolint:gosec // test archive
	if err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum512(data)
	return hex.EncodeToString(sum[:])
}

func TestProviderInstallScript(t *testing.T) {
	home := t.TempDir()
	defer func() {
		cmd := exec.CommandContext(t.Context(), "chmod", "-R", "u+w", ".")
		cmd.Dir = home
		if err := cmd.Run(); err != nil {
			t.Error(err)
		}
	}()
	t.Setenv("HOME", home)
	base := filepath.Join(home, ".harness")
	client := filepath.Join(base, "clients", "fixture")
	fakeBin := filepath.Join(home, "fake-bin")
	log := filepath.Join(home, "curl-calls")
	providerWrite(t, filepath.Join(fakeBin, "curl"), `#!/bin/sh
printf 'called\n' >>"$FAKE_CURL_LOG"
out=
while [ "$#" -gt 0 ]; do
    if [ "$1" = -o ]; then out=$2; shift 2; else shift; fi
done
cp "$FAKE_CURL_ARCHIVE" "$out"
`)
	t.Setenv("PATH", fakeBin+":/usr/bin:/bin")
	t.Setenv("FAKE_CURL_LOG", log)
	if err := os.MkdirAll(client, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(cli ProviderCLI, archive string) error {
		t.Helper()
		t.Setenv("FAKE_CURL_ARCHIVE", archive)
		script, err := ProviderInstallScript(cli)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "sh")
		cmd.Stdin = strings.NewReader(script)
		cmd.Env = append(os.Environ(), "BASE="+base, "R="+client)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s install: %v\n%s", cli.ID, err, out)
		}
		return err
	}
	calls := func() int {
		data, _ := os.ReadFile(log) //nolint:gosec // test log
		return strings.Count(string(data), "called")
	}
	fresh := func(name string) {
		t.Helper()
		base = filepath.Join(home, name)
		client = filepath.Join(base, "clients", "fixture")
		if err := os.MkdirAll(filepath.Join(base, "cli"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(client, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for _, cli := range []ProviderCLI{
		providerPin("claude", "1.2.3"),
		providerPin("codex", "0.178.0"),
		providerPin("antigravity", "1.6.3-deadbeef"),
	} {
		before := calls()
		archive := providerArchive(t, cli, cli.Expect)
		cli.SHA512 = providerDigest(t, archive)
		if err := run(cli, archive); err != nil {
			t.Fatalf("first %s install: %v", cli.ID, err)
		}
		if calls() != before+1 {
			t.Fatalf("%s made %d downloads, want 1", cli.ID, calls()-before)
		}
		link := filepath.Join(client, "bin", map[string]string{"claude": "claude", "codex": "codex", "antigravity": "agy"}[cli.ID])
		target, err := os.Readlink(link)
		if err != nil || !strings.HasSuffix(target, filepath.Join(cli.Directory, map[string]string{"claude": "claude", "codex": "bin/codex", "antigravity": "agy"}[cli.ID])) {
			t.Fatalf("%s link = %q, %v", cli.ID, target, err)
		}
		if err := run(cli, filepath.Join(home, "offline-does-not-exist")); err != nil {
			t.Fatalf("repeat %s install needed a download: %v", cli.ID, err)
		}
		if calls() != before+1 {
			t.Fatalf("repeat %s install downloaded again", cli.ID)
		}
	}

	workingClient := client
	t.Run("preserve an existing client file", func(t *testing.T) {
		fresh("non-link")
		cli := providerPin("claude", "7.7.7")
		archive := providerArchive(t, cli, cli.Expect)
		cli.SHA512 = providerDigest(t, archive)
		path := filepath.Join(client, "bin", "claude")
		providerWrite(t, path, "existing")
		if err := run(cli, archive); err == nil {
			t.Fatal("replaced an existing client file")
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "existing" { //nolint:gosec // temporary fixture
			t.Fatalf("existing file changed: %q, %v", data, err)
		}
	})
	t.Run("tampered archive preserves the working install", func(t *testing.T) {
		fresh("tampered")
		cli := providerPin("codex", "9.9.9")
		good := providerArchive(t, cli, cli.Expect)
		cli.SHA512 = providerDigest(t, good)
		bad := providerArchive(t, cli, "tampered")
		if err := run(cli, bad); err == nil {
			t.Fatal("accepted an archive with the wrong contents")
		}
		if _, err := os.Stat(filepath.Join(client, "bin", "codex")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("tampered codex was linked: %v", err)
		}
		if _, err := os.Stat(filepath.Join(base, "cli", cli.Directory)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("tampered codex was installed: %v", err)
		}
		if out, err := exec.CommandContext(t.Context(), filepath.Join(workingClient, "bin", "claude"), "--version").CombinedOutput(); err != nil || !strings.Contains(string(out), "1.2.3") { // #nosec G204 -- Fixture executable installed under t.TempDir.
			t.Fatalf("working Claude changed after tampering: %q, %v", out, err)
		}
	})

	t.Run("wrong version never switches", func(t *testing.T) {
		fresh("wrong-version")
		cli := providerPin("codex", "0.178.0")
		archive := providerArchive(t, cli, "0.0.0")
		cli.SHA512 = providerDigest(t, archive)
		if err := run(cli, archive); err == nil {
			t.Fatal("accepted a valid archive with the wrong CLI version")
		}
		if _, err := os.Stat(filepath.Join(base, "cli", cli.Directory)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("wrong-version codex was installed: %v", err)
		}
	})

	t.Run("damaged existing version fails before download", func(t *testing.T) {
		fresh("damaged-existing")
		cli := providerPin("claude", "7.7.7")
		archive := providerArchive(t, cli, cli.Expect)
		cli.SHA512 = providerDigest(t, archive)
		providerWrite(t, filepath.Join(base, "cli", cli.Directory, "claude"), "#!/bin/sh\necho old\n")
		before := calls()
		if err := run(cli, archive); err == nil {
			t.Fatal("replaced a damaged existing installation")
		}
		if calls() != before {
			t.Fatal("downloaded despite a damaged existing directory")
		}
	})
}

func TestPruneProviderCLIs(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(map[bool]string{false: "remote", true: "local"}[local], func(t *testing.T) {
			base := t.TempDir()
			cli := filepath.Join(base, "cli")
			for _, dir := range []string{"claude-1.0.0-linux-arm64", "codex-1.0.0-linux-arm64", "agy-1.6.3-deadbeef-linux-arm64", "agy-0.0.0-legacy-linux-arm64", "user-files"} {
				providerWrite(t, filepath.Join(cli, dir, "keep"), "fixture")
				if dir != "agy-0.0.0-legacy-linux-arm64" && dir != "user-files" {
					providerWrite(t, filepath.Join(cli, dir, ".harness-provider-version"), dir)
				}
			}
			build := filepath.Join(base, "builds", "old")
			if local {
				build = filepath.Join(base, "darwin-arm64-old")
			}
			if err := os.MkdirAll(build, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(cli, "claude-1.0.0-linux-arm64", "claude")
			relative, err := filepath.Rel(build, target)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(relative, filepath.Join(build, "claude")); err != nil {
				t.Fatal(err)
			}
			client := filepath.Join(base, "clients", "one")
			if local {
				client = filepath.Join(base, "another-build")
			}
			if err := os.MkdirAll(client, 0o700); err != nil {
				t.Fatal(err)
			}
			// A dangling link still references its pinned Codex directory.
			if err := os.Symlink(filepath.Join(cli, "codex-1.0.0-linux-arm64", "bin", "codex"), filepath.Join(client, "codex")); err != nil {
				t.Fatal(err)
			}
			if local {
				cmd := exec.CommandContext(t.Context(), "bash", filepath.Join("..", "..", "scripts", "prune-cli"), base) // #nosec G204 -- Only the temporary test root is pruned.
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("local prune: %v\n%s", err, out)
				}
			} else {
				cmd := exec.CommandContext(t.Context(), "sh")
				cmd.Stdin = strings.NewReader(PruneProviderCLIsScript())
				cmd.Env = append(os.Environ(), "BASE="+base)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("remote prune: %v\n%s", err, out)
				}
			}
			for _, keep := range []string{"claude-1.0.0-linux-arm64", "codex-1.0.0-linux-arm64", "agy-0.0.0-legacy-linux-arm64", "user-files"} {
				if _, err := os.Stat(filepath.Join(cli, keep)); err != nil {
					t.Errorf("pruned referenced or arbitrary path %s: %v", keep, err)
				}
			}
			if _, err := os.Stat(filepath.Join(cli, "agy-1.6.3-deadbeef-linux-arm64")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unreferenced provider was retained: %v", err)
			}
		})
	}

	t.Run("symlinked clients fail closed", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "cli", "claude-1.0.0-linux-arm64")
		providerWrite(t, filepath.Join(dir, ".harness-provider-version"), "1.0.0")
		if err := os.Symlink(t.TempDir(), filepath.Join(root, "clients")); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "sh")
		cmd.Stdin = strings.NewReader(PruneProviderCLIsScript())
		cmd.Env = append(os.Environ(), "BASE="+root)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("accepted symlinked clients: %s", out)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("symlinked root fails closed", func(t *testing.T) {
		root := t.TempDir()
		realCLI := filepath.Join(root, "real-cli")
		providerWrite(t, filepath.Join(realCLI, "agy-1.6.3-deadbeef-linux-arm64", ".harness-provider-version"), "1.6.3-deadbeef")
		cliLink := filepath.Join(root, "cli")
		if err := os.Symlink(realCLI, cliLink); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "sh")
		cmd.Stdin = strings.NewReader(PruneProviderCLIsScript())
		cmd.Env = append(os.Environ(), "BASE="+root)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("accepted symlinked root: %s", out)
		}
		if _, err := os.Stat(filepath.Join(realCLI, "agy-1.6.3-deadbeef-linux-arm64")); err != nil {
			t.Fatalf("symlink target was changed: %v", err)
		}
	})
}
