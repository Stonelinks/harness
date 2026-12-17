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
}
