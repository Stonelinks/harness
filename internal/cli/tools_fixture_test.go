package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the server exactly as the test manifest launches it.
func TestHelloMCPFixture(t *testing.T) {
	pkg := "./testdata/hello-mcp"
	bin := filepath.Join(t.TempDir(), "hello-mcp")
	if out, err := exec.Command("go", "build", "-o", bin, pkg).CombinedOutput(); err != nil { //nolint:gosec // this package's own fixture
		t.Fatalf("build fixture: %v\n%s", err, out)
	}

	m, err := LoadManifest(filepath.Join("testdata", "hello-mcp", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	hello := m.Servers["hello"]
	if hello.Command != "hello-mcp" || hello.TokenEnv == "" {
		t.Fatalf("demo manifest: %+v", hello)
	}
	cmd := exec.Command(bin) //nolint:gosec // the fixture built above
	cmd.Env = append(os.Environ(), hello.TokenEnv+"=tok-fixture")
	cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hello","arguments":{"name":"harness"}}}` + "\n")
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), "hello, harness [token tok-fixture]") {
		t.Fatalf("fixture over stdio: %v\n%s", err, out)
	}

	draft := filepath.Join(t.TempDir(), "draft")
	write(t, draft, "")
	cmd = exec.Command(bin) //nolint:gosec // the fixture built above
	cmd.Env = append(os.Environ(), "HELLO_MCP_DRAFT="+draft)
	cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"edit","arguments":{"name":"draft"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"edit","arguments":{"name":"other"}}}` + "\n")
	out, err = cmd.Output()
	if err != nil || !strings.Contains(string(out), "edited draft") || !strings.Contains(string(out), "target denied") {
		t.Fatalf("target checks: %v\n%s", err, out)
	}
	if data, err := os.ReadFile(draft); err != nil || string(data) != "edited\n" { //nolint:gosec // fixture-owned file
		t.Fatalf("draft: %q %v", data, err)
	}
}
