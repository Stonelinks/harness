# harness

Run Claude Code, Codex, Kimi, and Antigravity from one command, or drive them from Go over the Agent Client Protocol (ACP). Each provider has an easy, medium, hard, and max tier. The model and effort for each tier ship in the module.

## Build from source

For now, the CLI is supported only from a source checkout. On Apple Silicon, Linux x86-64, or Linux ARM64 (including WSL), start with Git, Bash, curl, and CA certificates.

```sh
git clone https://github.com/Stonelinks/harness.git
cd harness
bin/bootstrap
export PATH="$PWD/dist/bin:$PATH"
harness tiers
```

Bootstrap installs the locked Go and Bun toolchain and builds the CLI, ACP adapters, test MCP server, and SSH payloads. Install and sign in to the providers you use. To update, run `git pull --ff-only` and `bin/bootstrap` again. Add the checkout’s absolute `dist/bin` path to your shell profile to use it from any directory.

## Use the CLI

```sh
harness tiers
harness resolve codex hard
harness --safe codex medium "Explain the tests in this checkout."
harness --safe --tui claude easy
harness check --harness codex --tier easy
harness history "tests"
harness resume --safe SESSION_ID
```

Use `--safe` for the provider's normal permission and sandbox settings. The CLI's default run mode enables provider permission bypass and trusts the working directory. Claude's interactive mode can save that trust in its user configuration. The Go API exposes permission controls to its caller.

For remote delegation, set up a machine accessible over SSH, then give the turn a working directory on that machine. Setup installs missing CLIs, starts a loopback daemon, and walks through provider sign-in. Kimi setup copies the local provider configuration to the isolated remote home. Use `--use-home` to run with the remote account's existing CLIs and logins. A delegation upgrades an outdated daemon after its active turns finish.

```sh
harness remote setup my-host
harness remote status my-host
harness delegate --safe --on my-host --dir /srv/project codex easy "Summarize the repository."
harness remote list
harness remote stop my-host
```

For local delegation, run `harness serve` in a terminal and use `harness delegate` from another. Run `harness --help` for the full command list.

The CLI keeps session history, unredacted transcripts, and remembered SSH destinations in `~/.local/share/team2/harness/history.db`. Upgrading preserves existing sessions and the `~/.team2-harness` installation on each remote. Native resume uses the provider's original transcript and working directory. CLI memory delivery targets a local Hindsight service. The root Go package leaves history and memory delivery to the importing application.

## Use the Go module

```sh
go get github.com/Stonelinks/harness@main
```

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/Stonelinks/harness"
)

func main() {
    choice, err := harness.Embedded().Resolve("codex", "easy")
    if err != nil {
        log.Fatal(err)
    }
    reply, err := harness.ACPPrompt(context.Background(), harness.ACPRequest{
        Harness: choice.Harness,
        Model:   choice.Model,
        Effort:  choice.Effort,
        Prompt:  "Reply with hello.",
    })
    if err != nil {
        log.Fatal(err)
    }
    fmt.Println(reply.Text)
}
```

To match a CLI checkout, use its Git commit hash in place of `main`. Go records the resolved version in `go.mod`. Registry lookups work offline. To run an ACP turn, put the provider executable on PATH. Claude and Codex also use the adapters in the checkout’s `dist/bin` directory. The request accepts a context through `ACPPrompt`, an `OnUpdate` callback for streaming, an `Approve` callback for permission requests, and an optional transport. The reply includes the provider's session ID.

## Development

Run `go test -race ./...` for the offline suite. Run `scripts/generate --check` to verify the protobuf and SQLite bindings with protoc and sqlc installed. To exercise signed-in providers, put the checkout’s `dist/bin` and provider CLIs on PATH and run `scripts/check-live`. Run `scripts/check-remote dist/bin/harness` to verify provisioning and in-flight daemon upgrades in Docker.
