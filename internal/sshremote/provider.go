package sshremote

import (
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const providerManifest = "provider-cli.json"

// ProviderCLI pins one native provider executable for a remote platform.
type ProviderCLI struct {
	ID        string `json:"id"`
	Version   string `json:"version"`
	Directory string `json:"directory"`
	URL       string `json:"url"`
	SHA512    string `json:"sha512"`
	Expect    string `json:"expect"`
}

// ProviderCLIs reads the small provider manifest shipped with a payload. Older
// payloads have no manifest and return an empty map for the legacy installer.
func ProviderCLIs(runtime, uname string) (map[string]ProviderCLI, error) {
	dir, _, err := BuildFrom(runtime, uname)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "lib", providerManifest)) //nolint:gosec // the selected payload's manifest
	if errors.Is(err, os.ErrNotExist) {
		return map[string]ProviderCLI{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []ProviderCLI
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", providerManifest, err)
	}
	out := make(map[string]ProviderCLI, len(list))
	for _, cli := range list {
		if err := validateProvider(cli); err != nil {
			return nil, fmt.Errorf("invalid %s: %w", providerManifest, err)
		}
		platform := filepath.Base(dir)
		if platform == "linux-amd64" && cli.ID != "antigravity" {
			platform = "linux-x64"
		}
		if !strings.HasSuffix(cli.Directory, "-"+platform) {
			return nil, fmt.Errorf("invalid %s: wrong platform for %q", providerManifest, cli.ID)
		}
		if _, exists := out[cli.ID]; exists {
			return nil, fmt.Errorf("invalid %s: duplicate provider %q", providerManifest, cli.ID)
		}
		out[cli.ID] = cli
	}
	for _, id := range []string{"claude", "codex", "antigravity"} {
		if _, ok := out[id]; !ok {
			return nil, fmt.Errorf("invalid %s: missing provider %q", providerManifest, id)
		}
	}
	return out, nil
}

func (cli ProviderCLI) binary() string {
	return map[string]string{"claude": "claude", "codex": "codex", "antigravity": "agy"}[cli.ID]
}

func validateProvider(cli ProviderCLI) error {
	prefix := cli.binary()
	suffix := platformSuffix(cli)
	if prefix == "" || suffix == "" || cli.Expect == "" || cli.Version == "" || cli.Directory != prefix+"-"+cli.Version+"-"+suffix {
		return fmt.Errorf("provider %q has an invalid identity, expected version or version directory", cli.ID)
	}
	if !checksumRe.MatchString(cli.Directory) || strings.Contains(cli.Directory, "..") {
		return fmt.Errorf("provider %q has an unsafe version directory", cli.ID)
	}
	u, err := url.Parse(cli.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("provider %q has a non-HTTPS download URL", cli.ID)
	}
	digest, err := hex.DecodeString(cli.SHA512)
	if err != nil || len(digest) != 64 {
		return fmt.Errorf("provider %q has an invalid SHA-512 checksum", cli.ID)
	}
	return nil
}

func platformSuffix(cli ProviderCLI) string {
	parts := strings.Split(cli.Directory, "-")
	if len(parts) < 2 {
		return ""
	}
	suffix := parts[len(parts)-2] + "-" + parts[len(parts)-1]
	switch suffix {
	case "linux-amd64", "linux-arm64", "darwin-arm64", "linux-x64":
		return suffix
	}
	return ""
}

// ProviderInstallScript installs one pinned CLI under $BASE/cli and atomically
// links it into the current client's $R/bin. A damaged existing version is left
// untouched and fails closed; partial downloads never become active.
func ProviderInstallScript(cli ProviderCLI) (string, error) {
	if err := validateProvider(cli); err != nil {
		return "", err
	}
	bin := cli.binary()
	exe := bin
	if cli.ID == "codex" {
		exe = "bin/codex"
	}
	dest := `"$BASE/cli/` + cli.Directory + `"`
	extract := ""
	switch cli.ID {
	case "claude":
		extract = `tar -xzf "$d/archive" -C "$d/files" --strip-components 1 package/claude || exit 1; chmod 755 "$d/files/claude" || exit 1; `
	case "codex":
		extract = `tar -xzf "$d/archive" -C "$d/files" --strip-components 2 package/vendor || exit 1; mkdir "$d/flatten" || exit 1; cp -R "$d/files"/*/. "$d/flatten/" || exit 1; rm -rf "$d/files"; mv "$d/flatten" "$d/files" || exit 1; `
	case "antigravity":
		extract = `tar -xzf "$d/archive" -C "$d/files" antigravity || exit 1; mv "$d/files/antigravity" "$d/files/agy" || exit 1; chmod 755 "$d/files/agy" || exit 1; `
	}
	expected := cli.Expect
	validate := `valid() { [ ! -L "$dest" ] && [ -x "$exe" ] && [ "$(cat "$dest/.harness-provider-version" 2>/dev/null)" = "$release" ] || return 1; ` +
		`actual=$(AGY_CLI_DISABLE_AUTO_UPDATE=1 DISABLE_AUTOUPDATER=1 "$exe" --version 2>/dev/null) && [ "$actual" = "$expected" ]; }; `
	versionCheck := `[ "$actual" = "$expected" ] || { echo "` + cli.ID + `: downloaded version does not match the pin" >&2; exit 1; }; `
	script := `dest=` + dest + `; exe="$dest/` + exe + `"; expected=` + Quote(expected) + `; release=` + Quote(cli.Version) + `; ` + validate +
		`if ! valid; then ` +
		`if [ -e "$dest" ] || [ -L "$dest" ]; then echo "` + cli.ID + `: existing pinned installation is damaged; leaving it untouched" >&2; exit 1; fi; ` +
		`printf '%s\n' "` + cli.ID + `: installing ` + cli.Version + `"; ` +
		`d=$(mktemp -d "$BASE/cli/.new.XXXXXX") || exit 1; trap 'chmod -R u+w "$d" 2>/dev/null; rm -rf "$d"' EXIT; trap 'exit 1' HUP INT TERM; ` +
		`curl -fsSL --retry 3 ` + Quote(cli.URL) + ` -o "$d/archive" || exit 1; ` +
		`if command -v sha512sum >/dev/null; then echo "` + cli.SHA512 + `  $d/archive" | sha512sum -c - || exit 1; else echo "` + cli.SHA512 + `  $d/archive" | shasum -a 512 -c - || exit 1; fi; ` +
		`mkdir "$d/files" || exit 1; ` + extract +
		`actual=$(AGY_CLI_DISABLE_AUTO_UPDATE=1 DISABLE_AUTOUPDATER=1 "$d/files/` + exe + `" --version 2>/dev/null) || { echo "` + cli.ID + ` --version failed" >&2; exit 1; }; ` +
		versionCheck + ` printf '%s\n' "$release" >"$d/files/.harness-provider-version" || exit 1; ` +
		`chmod -R a+rX,a-w "$d/files" || exit 1; chmod u+w "$d/files" || exit 1; ` +
		`if [ -e "$dest" ] || [ -L "$dest" ]; then echo "` + cli.ID + `: installation appeared concurrently; leaving it untouched" >&2; exit 1; fi; ` +
		`mv "$d/files" "$dest" || exit 1; chmod u-w "$dest" || exit 1; trap - EXIT; rm -rf "$d"; fi; ` +
		`valid || { echo "` + cli.ID + `: pinned installation failed validation" >&2; exit 1; }; ` +
		`[ ! -L "$R/bin" ] && mkdir -p "$R/bin" || exit 1; link="$R/bin/` + bin + `"; tmp="$R/bin/.new-` + bin + `.$$"; ` +
		`if [ -d "$link" ] || { [ -e "$link" ] && [ ! -L "$link" ]; }; then echo "refusing to replace $link" >&2; exit 1; fi; ln -s "$exe" "$tmp" || exit 1; mv -f "$tmp" "$link" || { rm -f "$tmp"; exit 1; }`
	return `[ ! -L "$BASE/cli" ] && mkdir -p "$BASE/cli" || exit 1; ` + lockedOn(`"$BASE/cli/.lock"`, script), nil
}

//go:embed prune.sh
var pruneProviderScript string

// PruneProviderCLIsScript removes only unreferenced provider version directories.
func PruneProviderCLIsScript() string {
	return pruneProviderScript + "\n" + `prune_provider_clis "$BASE/cli" "$BASE/builds" "$BASE/clients" "$BASE/bin"`
}
