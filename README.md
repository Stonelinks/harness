# harness

Run Claude Code, Codex, Kimi, and Antigravity from one command, or drive them from Go over the Agent Client Protocol (ACP). Each provider has an easy, medium, hard, and max tier. The model and effort for each tier ship in the module.

## Build from source

For now, run harness from source. The checkout supports Apple Silicon, Linux x86-64 and Linux ARM64, including WSL.

```sh
git clone https://github.com/Stonelinks/harness.git
cd harness
bin/bootstrap
bin/harness tiers
```

Bootstrap verifies a pinned mise executable, installs the locked development tools and builds the CLI, ACP adapters and SSH payloads. Install and sign in to the providers you use. Run `source env.sh` to use the checkout’s commands in your shell, or add its absolute `dist/bin` path to your shell profile. To use `harness` from anywhere, run `dist/tools/mise run install`: it builds the checkout and links `~/.local/bin/harness` to `dist/bin/harness`, so the link keeps following rebuilds and `harness update`.

### Updating

Run `harness update --check` for a fresh check or `harness update` to fast-forward and rebuild the CLI, adapters and SSH payloads. For a build that predates this command, run `git pull --ff-only` and `bin/bootstrap` once from a clean main checkout.

If another project pins Harness to a detached commit, use `harness update --check` to see whether `origin/main` has a newer commit. This requires a clean checkout with `HEAD` matching the unmodified build's embedded revision. Update the pin through the project that owns it.

The updater uses the checkout that supplied the executable, even when you run it from another project. Only a clean `main` checkout can self-update. The updater stops for Git operations in progress and refuses to overwrite ignored files or discard local commits. If the build fails after a fast-forward, the checkout stays at the new commit and the previous binary stays active. Run `harness update` again to retry.

In a terminal, a clean source build on `main` or a clean matching detached checkout checks `origin/main` at most once every five minutes and prints update instructions on stderr. Offline checks fail quietly. Set `HARNESS_NO_UPDATE_CHECK=1` to opt out. The Go library, CI, MCP server and daemon skip automatic checks.

## Use the CLI

```sh
harness tiers
harness resolve codex hard
harness --safe codex medium "Explain the tests in this checkout."
harness run --safe --workspace-write --dir ./project medium "Fix the failing unit test."
harness --safe --tui claude easy
harness setup
harness check --harness codex --tier easy
harness check --tools --manifest ./tools.json --harness codex
harness --title "Flaky parser tests" codex medium "Find out why the parser tests are flaky."
harness --continue SESSION_ID "Now fix the second finding too."
harness history "tests"
harness resume --safe SESSION_ID
```

To try another model on one tier without replacing the registry, set `HARNESS_TIER_<HARNESS>_<TIER>` to a model id and an optional effort, for example `HARNESS_TIER_CODEX_HARD="<model> xhigh"`. Kimi has a fixed model and takes an effort alone (`HARNESS_TIER_KIMI_HARD=max`), and Antigravity takes a model alone. The value replaces that tier, alias included, and the model does not have to be in the registry's list. `harness tiers` marks the tier `(override)` and `harness resolve` names the variable. A variable that names no harness tier, or a malformed value, is an error. Overrides apply where the command runs, and nested delegations inherit them.

`harness setup` makes this machine ready the way `harness remote setup` does a remote: it uses the provider CLIs built with harness, installs any the build lacks with its vendor's installer, opens each sign-in that is needed and runs `harness check --tier easy`. It repeats only what is missing. Kimi needs `~/.kimi-code/config.toml` with `default_effort`. `--no-login` stops after installing.

### Unattended file access

The default CLI run enables provider permission bypass and trusts the working directory. Claude’s interactive mode can save that trust. The Go API leaves permissions to the caller.

- For plans and reviews use `harness run --safe --dir ./project hard "Review the changes."` The checkout stays read-only. Only a fresh private temporary directory, including the isolated provider profile, is writable.
- For authorized implementation use `harness run --safe --workspace-write --dir ./project medium "Fix the failing unit test."` The named directory, or the current directory if omitted, also becomes writable. The write opt-in lasts one invocation. Repeat both flags for a follow-up that needs to edit.
- For remote work use `harness run --safe --on my-host --dir /srv/project easy "Review the code."` The same restrictions apply on the destination. Use an explicit checkout for remote writes. A new local `harness delegate --safe` task runs read-only over ACP. Safe remote delegation and safe ACP continuation are unavailable. Interactive `--safe` needs a terminal and uses the provider’s own permissions.

Safe one-shot runs require the system `sandbox-exec` on macOS or `/usr/bin/bwrap` with user namespaces on Linux. Harness refuses to launch if it cannot install the file restrictions. Use stable directories without nested mounts. Hard links must stay inside the writable tree. On Linux, `node_modules`, `.venv`, `.git/objects` and `build/intermediates` directories inside it are mounted read-only, including in nested projects. Protect additional existing subtrees with `--read-only-dir`, for example `harness run --safe --workspace-write --dir ./project --read-only-dir runtime --read-only-dir cache kimi medium "Fix the unit test."` Repeat all restrictions for each write-enabled follow-up. Other operating systems refuse this extra flag. Native safe sessions use a private provider profile. When history is enabled, Harness archives the matching conversation for a prompted continuation. A safe continuation cannot reopen this archive in a TUI. The host launcher still maintains its skill, history and configured memory bank.

These limits apply to filesystem writes by the provider and its children. The worker can read files, use the network and interact with services it can reach. Use trusted checkouts, providers and read-only tools. Safe one-shot runs reject custom agents, browser access, extra provider arguments and project manifests that could request mutations or external servers. Their built-in MCP server exposes the guide and configured recall without nested delegation.

A worker can still exit successfully after the provider denied an action. Inspect the actual changes and check results. Keep the same permission scope when handing unfinished work to another provider.

On macOS, the file guard can block pseudoterminal (PTY) creation even with `--workspace-write`. If `TestRelay` reports “operation not permitted”, keep the worker’s restrictions in place and have an authorized coordinator run `go test -race -count=1 -run '^TestRelay$' .` on the host. System Git can also report an `xcrun` cache write denial when reading the checkout. Check Git’s exit status and output to see whether the read succeeded.

- **Claude Code** (`claude -p`) can deny commands and file writes that need approval.
- **Codex** (`codex exec`) supports explicitly named text-only tasks with `--safe`. Its local sandbox cannot start inside the file guard on tested macOS and Linux systems. Safe automatic selection skips it. A request for `--workspace-write` with Codex fails before launch. Include any relevant non-sensitive excerpts in the prompt. The private profile preserves approval and shell-environment restrictions and rejects unsupported permission profiles or custom approval reviewers.
- **Kimi** (`kimi -p`) has been able to edit workspace files and run local checks without prompting in tested configurations.
- **Antigravity** (`agy -p`) can deny a command or file read that needs approval and end the turn without an answer. Harness reports a nonzero status when it detects this denial. For read-only analysis, include the relevant non-sensitive excerpts in the prompt. Check for partial work before handing a failed task to another permitted worker.

One-shot native Codex runs with a prompt argument use `/dev/null` for stdin. To pipe a prompt to a local Codex run, use `printf '%s\n' 'Explain the tests.' | harness run --safe codex medium -`. Remote one-shot runs reserve stdin for SSH connection monitoring.

Supply your own MCP servers and expected skills in the tool check manifest. For example, `{"servers":{"docs":{"url":"http://localhost:8000/mcp"}}}` checks an HTTP MCP server you run locally.

To work on another machine, set it up once over SSH. Setup uploads content-addressed payloads under `~/.harness/builds/<sha256>`, keeps each caller's daemon Unix socket (`serve.sock`), PID and isolated home under `~/.harness/clients/<client-id>`, walks through provider sign-in, and saves the SSH flags given after `--`, so later commands need only the destination. Each selected Claude, Codex and Antigravity CLI is downloaded on the remote at the same pinned version as the host build, with its locked SHA-512 checked before extraction and its `--version` checked before activation. Identical versions are shared read-only under `~/.harness/cli` and linked per client; repeated setup needs no download. Kimi is still uploaded with harness and its setup copies the local provider configuration to the isolated remote home. Provider self-updates are disabled. Multiple users on the same remote host — and multiple callers SSHing as the same remote user (such as `root`) — stay isolated from each other and share identical builds read-only. Use `--use-home` to prefer the remote account's existing CLIs and logins, installing a pin only for a missing CLI. Existing remotes with `~/.harness/use-home` or `~/.harness/home` keep working seamlessly and drain any legacy daemon on first upgrade. A delegation upgrades an outdated daemon after its active turns finish.

```sh
harness remote setup my-host
harness remote status my-host
harness --on my-host codex hard
harness --on my-host --dir project codex hard "Fix the tests."
harness run --safe --on my-host --dir /srv/project codex easy "Summarize the repository."
harness remote list
harness remote stop my-host
```

Use `--title <text>` to label a new session in `harness history`. Runs, the TUI and delegations take it, locally or with `--on`. The label stays through later turns, so `resume` and `--continue` reject the flag. Without it, history shows a title reported over ACP, in Claude's native transcript or in Kimi's session metadata. Recorded ACP sessions ignore provider titles after an image prompt and skip late title updates between prompts on resume. Otherwise it uses the prompt, skipping leading instruction blocks and long text ahead of a marked task such as `## Task` or `Task:`. The saved transcript is unchanged.

`--on` runs the provider’s CLI on that machine. Without a prompt, it opens a terminal that follows resizes and passes Ctrl-C. With a prompt, it runs once and returns the provider’s exit code. Use `--tui` to open the terminal with a first prompt. Relative paths in `--dir` start at the current directory locally and at the remote home over SSH. Arguments after `--` go to the provider for a run and to SSH for a remote delegation or setup.

Use `harness history my-host` to find a session by destination. Both `harness resume SESSION_ID` and `harness --continue SESSION_ID "Next task"` reconnect automatically. You can lower permissions with `--safe`. A continuation cannot change the saved host or directory. Remote delegations use ACP and need a prompt.

Set `HARNESS_RUN_TIMEOUT=10m` to limit one native run or prompted native continuation, locally or over SSH. Use a positive Go duration. The local limit applies to the provider process and timed one-shot runs receive no terminal input. The SSH limit starts after the memory check and includes SSH setup. On expiry Harness reports the timeout and any recorded session ID, stops the provider process group and exits with status 124 after cleanup. Remote history is available once the helper has opened the session. A disconnect can delay the last transcript updates until the next continuation. Leaving the variable unset keeps the default unlimited wait. Interactive sessions and ACP turns ignore it.

Use `--chrome` to enable Claude in Chrome for one local Claude invocation outside unattended safe mode. It works for one-shot runs, the TUI, native resume, `--continue`, delegation and continued delegations. Each invocation needs its own flag. Harness rejects the flag with `--on`, for remote saved sessions, and for every other provider. Native Claude receives `--chrome`. ACP sends `_meta.claudeCode.options.extraArgs.chrome = null` on both `session/new` and `session/resume`.

Use `--system-prompt-file <path>` to append a file's text to the agent's system prompt. One-shot runs, the TUI, `resume`, `--continue`, `delegate` and `delegate --continue` take it. Harness reads the file on each invocation and saves it nowhere, so a continuation without the flag gets no system prompt from harness. Native Claude gets `--append-system-prompt-file` with a temporary copy. Native Kimi gets an `AGENTS.md` in its throwaway `KIMI_CODE_HOME`, your own `~/.kimi-code/AGENTS.md` followed by the file. Codex and Antigravity take it only over ACP, so harness runs that turn over ACP: it needs a prompt and takes no TUI or `-- args`. Delegations carry the text to a remote daemon; `run --on` and continuations of remote native sessions reject it. Nothing is written to provider configuration. Claude fixes its system prompt at a conversation's first request and keeps it until compaction, so a file first given on a continuation takes effect only after the conversation is compacted.

The provider keeps its transcript on the destination. The caller imports updates into its own history and answers recall requests through a Unix socket forwarded for that session. The remote SSH server must allow stream-local forwarding. The caller’s daemon and bank URL stay private. After a disconnect, continuing the session recovers missed entries from the remote transcript.

Local delegation needs no setup: runs, resumes and delegations start one background daemon for this machine and replace it when the build changes, after its running turns finish. `harness serve status` and `harness serve stop` report and end it. Every run and delegation names its session on standard error. Use `harness --continue SESSION_ID "Also update the tests."` for any session. For a delegation, you can also use `harness delegate --continue SESSION_ID "Also update the tests."`. Run `harness --help` for the full command list.

The CLI stores session history, unredacted transcripts and remembered SSH destinations in `~/.local/share/harness/history.db`. Native resume uses the provider's original transcript and working directory. The CLI delivers every harness's conversations to one bank in a local Hindsight service, and gives each agent a `recall` tool that searches it, so a harness can use what another one learned. Agents learn what harness offers from a guide it generates from its own help text, tier table and tool list: `harness skill` prints it, every run keeps it installed as the `harness` skill of each agent CLI, and the same server gives it to agents as a `guide` tool. A delegated agent recalls from the memory of the machine that delegated, wherever it runs. Antigravity takes per-run tools over ACP. For native Antigravity sessions, run `harness mcp install` once to save the harness tools in its own configuration. Runs, resumes and delegations wait up to 15 seconds for an unreachable Hindsight, then refuse to start; set `HARNESS_MEMORY_OPTIONAL=1` to start anyway. `HARNESS_MEMORY_BANK` names another bank by URL, or is `off` for no upload, no recall tool and no check.

Set `HARNESS_HISTORY=off` to run without saving a harness session, printing a session ID or contacting Hindsight. The setting applies to nested delegations and leaves other callers on the same daemon unaffected. `history`, `resume` and `--continue` require saved sessions. For remote work use `harness delegate --on` because native `--on` requires recording. Providers can still keep their own transcripts.

### Questions from delegated agents

An MCP client advertising `capabilities.elicitation.form` can receive a delegated agent's questions through `elicitation/create`. Harness forwards the message and schema, with the ACP session and optional tool IDs and provider metadata under `_meta.harness`. The client can answer directly within its instructions or ask the person. The same channel serves remote daemon sessions and continuations. Form replies never grant tool permissions.

Command-line ACP runs, delegates without a form-capable client, and nested command-line delegations return an immediate `decline` with `_meta.harness.reason` set to `no_responder`. Provider tools may show only the decline. A native one-shot `run` uses the provider's own noninteractive behavior and has no ACP response channel. Safe mode's limits on remote work, continuation and nesting still apply.

### Project tools

Set `HARNESS_MCP_MANIFEST` to a trusted JSON file to add MCP servers alongside the built-in `harness` server. Only use files you trust because they can start programs. Supply the setting on each local run, TUI launch, resume, `--continue` or delegation. Harness reads the file from the caller's working directory. Delegations use the local Unix socket. Remote sessions and TCP daemons cannot receive a project manifest.

For example, save `{"servers":{"docs":{"command":"docs-server"}},"allow_read":{"docs":["search"]}}` in `tools.json` and run `HARNESS_MCP_MANIFEST=./tools.json HARNESS_HISTORY=off harness run --safe claude "Search the docs for setup"`. Project agents and skills still load from the provider's working directory. The manifest's optional `skills`, `read` and `token_env` fields are for `check --tools`.

Omit both `allow_read` and `allow_action` for normal permissions. Either field overrides permission bypass. Use `"allow_read":{}` alone to deny every ACP permission request. List only tools you have verified to be read-only. Each matching request receives a one-time grant. Claude must identify the dynamic MCP server and tool in structured metadata. Other adapters lack that evidence and receive no automatic grants. Shell commands, generic file edits, conflicting identities and persistent approvals are refused. The policy covers requests the adapter sends to Harness. It cannot restrict actions a provider or server takes independently.

To authorize one mutation, add `"allow_action":{"server":"docs","tool":"edit"}` to the manifest for that invocation only. Use a trusted server that checks the requested target and arguments on every call. Harness checks the server and tool and grants at most one matching request, even if the server rejects the target. An action cannot also appear in the read list. A continuation with the same manifest gets a fresh grant. Remove `allow_action` and keep `allow_read` for subsequent read-only turns.

Each restricted turn adds a fresh random suffix to each project server name, including on continuation. Use the original names in the manifest. For example, the agent sees `docs-<suffix>` and a request naming plain `docs` or an earlier suffix cannot receive a grant. Codex lacks an unambiguous link between an approval and a specific MCP call. Kimi supplies a display title and Antigravity lacks server provenance. Their requests remain denied.

The allowlist and Antigravity's per-run tools require ACP. Give those turns a prompt without native CLI arguments. Claude, Codex and Kimi can also use a servers-only manifest in their native TUIs.

### Other agents

Anything that serves ACP on its standard streams can be driven like a harness: a chat bot, a service, another program's agent. List such agents in a JSON file and name it in `HARNESS_AGENTS`:

```json
{ "agents": [{ "id": "helpdesk", "label": "Helpdesk bot", "acp": ["helpdesk-acp", "--team", "support"] }] }
```

`harness tiers` lists configured agents separately. `harness resolve helpdesk easy` shows the ACP executable and explains that the agent chooses its own model and ignores the tier. Both commands hide paths and arguments and leave the agent stopped. `harness check helpdesk` starts the configured command, checks for an ACP version 1 `initialize` reply within ten seconds, then closes the connection without opening a session or sending a prompt. Only use trusted agent commands. The default check and random pick skip agents.

`harness helpdesk "Is the VPN down?"` runs one turn and records it, `harness --continue <session> "And now?"` continues it, and `harness delegate helpdesk "…"` reaches it from another agent. An agent has no TUI. Delegation goes through the daemon, which knows the agents only when it was started with the same `HARNESS_AGENTS`. On a remote machine the agent's command has to be installed there. In Go, `Registry.Agent`, `Registry.Resolve` and `ACPCommand` treat an agent's id like a harness id, so `ACPPrompt` and `OpenACPSession` take it unchanged.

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

To pin a build, pass its Git commit hash in place of `main`. Go records the resolved version in `go.mod`. Registry lookups work offline. `harness.Embedded()` is the registry as shipped. `harness.Load` adds what the CLI sees: `HARNESS_REGISTRY` or the refreshed cache, `HARNESS_AGENTS`, and `HARNESS_TIER_*` overrides, each marked in `Tier.Override` and `Resolution.Override`. The build installs the provider CLIs beside the adapters: claude and codex at the versions the adapters depend on in `bun.lock`, and agy at the version and checksum in `scripts/agy-sha512`. Harness runs those copies from `Runtime`, from `<exe-dir>/.harness`, or from beside the `harness` executable, and otherwise the ones on PATH. Set `HARNESS_PATH_CLIS=1` to run claude, codex and agy from PATH instead. Sign-ins stay in your home directory. `env.sh` puts the bundled CLIs on PATH in a development shell. To bundle a pinned `harness` build inside an application without placing `harness` on PATH (where it would shadow a user's standalone CLI), either place or symlink the built `dist/` tree at `<exe-dir>/.harness` (not on PATH), or pass its path via `Runtime` on `harness.Local`, `harness.SSH`, `harness.Options` and `history.Config` (using an app-owned variable rather than exporting `HARNESS_*` into the user's shell). To build that tree for the module version in your `go.mod`, run `go mod download github.com/Stonelinks/harness && bash "$(go list -m -f '{{.Dir}}' github.com/Stonelinks/harness)/bin/runtime" "$PWD/harness-runtime"` from your module. It installs only Go and Bun, writes `harness-runtime/bin -> <id>/bin`, `harness-runtime/<id>` (the CLI, adapters, Kimi and the SSH payloads) and the provider CLIs in `harness-runtime/cli`, and can be re-run; a new revision adds a new `<id>` and switches `bin`. From a checkout, run `git checkout <rev> && bin/runtime DIR`, where a pseudo-version `v0.0.0-<time>-<hash>` names the commit `<hash>`. `ACPPrompt` streams updates through `OnUpdate` and returns the provider's session ID in `reply.Session`. Permission requests are denied by default. Set `Approve` to apply the calling application's policy.

Use `OpenACPSession` when a conversation spans multiple turns. The context passed to it controls the session lifetime. Keep the returned session for follow-up prompts, or pass its `ID` as `ResumeID` in a later call using the same provider and working directory. Set `Chrome` on `ACPRequest` or `ACPSessionOptions` to enable Chrome for a local Claude session. The zero value leaves the provider's default unchanged.

`ACPSessionOptions` (and, except `OnSettings`, `OnCommandsChanged`, `OnNotification` and `RequestPermissionRaw`, `ACPRequest`) pass provider options through. `Meta` is merged into the `_meta` of `session/new` and `session/resume`: for Claude, `claudeCode.options` takes `tools`, `allowedTools`, `disallowedTools`, `settings` (including shell-command hooks) and `extraArgs`, and `claudeCode.emitRawSDKMessages` streams SDK messages; set the model with `Model` and the mode with `PermissionMode`, not inside `Meta`. `ClientCapabilities` is sent in `initialize` (Codex sends notices for `{"session": {"notices": {}}}`). `PermissionMode` picks the mode, for example `bypassPermissions` for Claude (which has no `dontAsk` over ACP: use `default` with `allowedTools` for what may run unasked) or `agent-full-access` for Codex. `RequestPermissionRaw` (sessions only) replaces `RequestPermission` for a caller that must see all the agent sent: decoding drops malformed entries, such as one of a call's `locations`. `OnNotification` receives notifications other than `session/update`, such as `_claude/sdkMessage`. After opening, `SetModel`, `SetMode` and `SetConfigOption` change the session's config options. For an agent that lists `modes` or `models` in its open result but no such config option, `PermissionMode`, `Model`, `SetMode` and `SetModel` call `session/set_mode` and `session/set_model` instead, and refuse an ID that is not in the list. `Mode()` and `Model()` return the current values. An error the agent answers with is an `*ACPMethodError`, whose `Method` tells a refused `session/resume` from a refused mode. `Done()` is closed when the connection has ended, also between prompts, after the last callback; call `Close` afterwards as usual. Paths in `Meta` are read on the machine that runs the agent.

`session.Settings()` returns a detached snapshot of config options. Build a mode picker from `session.Settings().Mode().Values` using the provider’s names and IDs, then call `session.SetMode(ctx, id)`. Set `ACPSessionOptions.OnSettings` to receive the initial snapshot and later changes, including provider updates. It can run before open returns. Like `OnUpdate`, it must return before another reply can be handled.

Use `session.SetPlan(ctx, true)` to start planning and `session.InPlan()` to read the current state. On Codex this switches only `collaboration_mode` between `plan` and `default`, leaving the sandbox unchanged. Elsewhere `session.SetPlan(ctx, false)` restores the previous mode. If the session opened already planning and no prior mode is known, choose an explicit mode with `SetMode`.

`session.Commands()` returns the latest list of `SessionCommand` values in provider order. It returns nil until the first update. `ACPSessionOptions.OnCommandsChanged` receives a fresh snapshot on every update, including an empty list. Replace earlier entries each time, as Claude can report its list in stages. Clients that need suggestions before opening a session can cache the list by provider and working directory.

Display `/Name` with `Description` and the argument `Hint`. `Name` keeps plugin qualifiers. `Kind` is `command` or `skill`. Codex and Kimi mark skills explicitly. For local Claude and Antigravity sessions, harness matches names to project and user `SKILL.md` directories under `.claude/skills` and `.agents/skills`, respectively. Claude honors `CLAUDE_CONFIG_DIR` for user skills. Unmatched names and bare names over SSH remain commands.

Before sending a draft, call `text, ok := harness.RewriteCommand(draft, session.Commands())`. For example, `/example arg` becomes `$example arg` on Codex or `/skill:example arg` on Kimi for a skill named `example`. The helper matches only the first token at the start of the draft and preserves the rest exactly. Missing names and conflicting insertions return the original draft and false. For an explicit selection use the entry’s `Insert` directly. `Prompt` never rewrites a command automatically.

`SystemPrompt` gives the agent instructions alongside its own, and `SystemPromptReplace` asks to replace them. Claude and Codex take it in the session request (Codex can only append, so it appends), Antigravity in its own `_meta`, and an agent with no system prompt over ACP, such as Kimi, gets the text before the first prompt of a new session. A resumed session receives it again where the provider takes one; Kimi keeps the first prompt in its history. `Options.SystemPrompt` does the same for native commands, and `Command` returns an error for Codex and Antigravity.

For bundled Kimi, pass `{"_meta":{"jetbrains":{"air":{"version":1,"capabilities":["asyncTasks"]}}}}` as `ClientCapabilities` to `OpenACPSession`. In `OnRawUpdate`, add each `async_task_spawned` ID (`update.asyncTaskId`) to a set and remove it on `async_task_state_update` with state `completed`, `failed` or `stopped`. After `end_turn`, keep the session open until the set is empty. A detached Bash task (`shell`) includes its `toolCallId` and announces its follow-up (`turn`) before the shell's terminal update. Neither supports stopping over ACP. A session close or transport failure ends the event stream, so stop waiting if `Done()` closes.

```go
session, err := harness.OpenACPSession(ctx, harness.ACPSessionOptions{
    Harness: choice.Harness, Model: choice.Model, Effort: choice.Effort, Dir: workdir,
})
if err != nil {
    return err
}
defer session.Close()
turn, err := session.Prompt(ctx, "Summarize the changes in this checkout.")
if err != nil {
    return err
}
fmt.Println(turn.Text)
```

Call `s.SupportsImages()` to check whether the agent advertises image input. Both `harness.ACPSession` and `history.Session` accept `s.PromptWithImages(ctx, text, []harness.ACPImage{{MIMEType: "image/png", Data: pngBytes}})`. Pass the original bytes. Harness sends the text first and encodes each image for ACP in slice order without resizing. A nil or empty slice behaves like `Prompt`. Missing support, an invalid image MIME type or empty data causes an error before transmission or recording.

Recorded sessions keep the text prompt and reply. Harness removes image block data from recorded ACP updates before writing traces, events or memory uploads. While a session stays open, it also removes complete raw and standard base64 image payloads echoed in individual text values, including those in later turns. The filter keeps only lengths, rolling checksums and SHA-256 digests. Closing the session discards them. Reopening with the same ID extends history but cannot filter text echoes of earlier images. Partial, split and transformed echoes can also survive.

Provider errors on image prompts keep the RPC code and omit the provider message and error data. Raw callbacks and provider transcripts can still contain images. Treat them as sensitive. A later native CLI resume can import unredacted provider transcripts into local history.

The live image check uses a 1024×1024 synthetic PNG. Codex easy gave inconsistent results at 512×512 and smaller sizes. The offline tests verify exact image bytes and ordering independently of model answers.

To run on a machine set up with `harness remote setup`, pass `harness.SSH` as `Via`, in either call. `Dir` must be an absolute path on that machine. The connection uploads its versioned payload under `~/.harness/builds/<sha256>` on the remote — never stopping or replacing the CLI's daemon or another version's build — using `SSH.Runtime`, a private `<exe-dir>/.harness` bundle, payloads built beside the executable, `HARNESS_REMOTE_PAYLOADS`, or a `harness` on PATH. `Args` holds extra SSH flags, `Client` optionally names a remote client ID under `~/.harness/clients/` to reuse logins from (defaulting to the local CLI's `client-id` when present), and `Out` receives provisioning progress and remote diagnostics. Cancelling the context or closing the session ends the remote agent. `ResumeID` works as it does locally, and `history.Config` records the host. Old builds under `~/.harness/builds/` are immutable and may be pruned manually when unused.

```go
reply, err := harness.ACPPrompt(ctx, harness.ACPRequest{
    Via:     harness.SSH{Host: "my-host", Args: []string{"-p", "2222"}, Out: os.Stderr},
    Dir:     "/srv/project",
    Harness: choice.Harness,
    Model:   choice.Model,
    Effort:  choice.Effort,
    Prompt:  "Fix the tests.",
})
```

To run the agent inside your own sandbox, set `Wrap` on `harness.Local`: it receives the `*exec.Cmd` harness resolved, with `Runtime` lookup and the adapter's environment already applied, and can prefix it (set `Path` and `Args` together, for example to a bubblewrap argv; prefer `--die-with-parent` over `--new-session`, since cancelling kills the command's process group) or add variables. `Stderr` receives the agent's standard error, which is otherwise discarded. The command `Wrap` receives is the one that starts, so keep the pointer to learn about the process: `cmd.Process.Pid` is its process group ID once `OpenACPSession` returns, or as soon as the process starts if `Via` is your own transport that calls `Local.Connect` and then reads it. When a turn fails because the agent exited, call `Close` first, then read `cmd.ProcessState` and what `Stderr` received. Both are complete only then. `cmd.ProcessState` reports a kill if the agent outlived its grace. If `OpenACPSession` fails, it has already closed the connection, and `cmd.Process` is nil if nothing started. Closing the session closes the agent's stdin and gives its process group `CloseGrace` (one second by default) to finish, then kills what is left. Raise it for a CLI that needs longer to write its transcript. Cancelling the context kills at once.

For full control of launch and the protocol, import `github.com/Stonelinks/harness/acp`. Use `StartProcess` with the configured `*exec.Cmd`, connect its standard streams with `NewConn` and `Serve`, then call `Initialize` and `Open`. The returned session supports prompts, steering, cancellation, mode and model selection, and close. Pass a native session ID to `Open` to resume. The caller supplies the permission and notification handlers and decides when to save a native ID, retry a turn or start a new session. Both Go packages can run directly inside an application without starting a daemon or opening the CLI database.

Call `session.SteeringSupport()` on a `*harness.ACPSession` before offering live steering. It returns `(supported, known)` from the provider's `_meta.steering.supported` initialization field. Claude, Codex and Kimi advertise support. Treat missing or invalid declarations as unknown, including those from Antigravity. `Steer` still sends the extension request directly. An idle provider can return `promptRequired` to indicate the text needs a separate prompt.

History and memory are opt-in for an application, through `github.com/Stonelinks/harness/history`. Its zero `Config` records nothing and contacts nothing. Set `Path` to record turns in a SQLite file, and `Memory` to use a Hindsight bank, with a separate switch for each use:

```go
cfg := history.Config{
    Path: filepath.Join(dataDir, "history.db"),
    Memory: history.Memory{
        Bank:     "http://127.0.0.1:18888/v1/default/banks/my-app",
        Upload:   true, // deliver recorded turns to the bank
        Recall:   true, // give agents a recall tool over it
        Required: true, // fail a turn before it starts when the bank is down
    },
}
session, reply, err := cfg.Prompt(ctx, harness.ACPRequest{Harness: choice.Harness, Model: choice.Model, Dir: workdir, Prompt: prompt})
```

To label the session, call `cfg.PromptWithTitle(ctx, req, title)` or `cfg.OpenACPSessionWithTitle(ctx, id, opts, title)`. The title applies to a new history row only. An empty title behaves like the call without one, and a blank or invalid UTF-8 title is an error.

`Prompt` takes the same request as `harness.ACPPrompt` and also returns the turn's ID in the history file. `Recall` searches the bank directly and `Check` reports a configuration that cannot work or a required bank that does not answer. `OpenACPSession(ctx, id, opts)` does the same for a long-lived `harness.ACPSession`: it checks the bank, gives a local agent the recall tool unless `opts.MCP` already has a `harness` server, and records each prompt under `id`, or under the provider's session ID when `id` is empty. Opening again with the same `id`, or resuming the same provider session with an empty one, extends that history, so an application that opens a session per turn keeps one conversation. `history.FromEnv()` is the CLI's own configuration (its history file, its bank, required unless `HARNESS_MEMORY_OPTIONAL` is set), for an application that should share the CLI's history and memory. Explicit `history.Config` banks ignore any enclosing CLI delegation environment (`HARNESS_RECALL_TURN`). The recall tool is served by the `harness` binary from `Config.Runtime`, a private `<exe-dir>/.harness` bundle, or PATH. This package brings in SQLite; the other two do not.

### Native question forms

Set `RequestElicitation` on `ACPSessionOptions` or `ACPRequest` to enable `elicitation.form`. The callback takes a context and `acp.CreateElicitationRequest` from `github.com/coder/acp-go-sdk`. Return an `acp.CreateElicitationResponse` with exactly one of `Accept`, `Decline` or `Cancel` and its matching lowercase `Action`. The accepted `Content` maps field names to SDK values such as `acp.NewElicitationContentValueString("3")`. For the original JSON parameters, including all provider extensions, set `RequestElicitationRaw` instead. The raw handler takes priority. Without a handler, initialization and dispatch stay unchanged.

Callbacks may run alongside each other and other updates. Stop waiting when their context ends. Do not close the session inside a callback. A prompt can be cancelled while a form is open. Form submissions are separate from tool approvals and aren't recorded as standalone Harness events. Agents may repeat answers in tool output, responses and provider transcripts. Never ask for credentials in a form.

Use `requestedSchema` as the source of truth. Display the option's `title`, submit its `const`, respect `required` and preserve arrays for multiple choice. The [synthetic fixtures](internal/cli/testdata/forms) come from a two-question probe. Run `harness check --forms` to verify each installed provider receives both selected labels. Select one with `--harness` or change the default easy tier with `--tier`.

| Agent | Native tool | Fields and delivery |
| --- | --- | --- |
| Claude | `AskUserQuestion` | `question_0` and `question_0_custom` for free text. Blocks for a reply. |
| Kimi | `AskUserQuestion` | `q0`, `q1`, all required with no extra free-text field. Blocks in the default mode. |
| Antigravity | `ask_question` | `q1`, `q1_other`. The option ID is a string like `"1"`. Blocks for a reply. |
| Codex | `request_user_input_async` | `question_0`, `question_0_note` and a “None of the above” choice. The tool call ID may be absent. |

Codex can keep working after asking. For `_meta.codex.delivery` of `async`, the bundled adapter sends an accepted answer into the active turn. If the turn has ended without recording the answer, the adapter sends it once in a text-only continuation on the same session. If delivery is uncertain, the prompt fails without retrying the answer. The original `Prompt` stays open through the final reply. Decline and cancel dismiss the form without a new turn. Only the caller's context limits how long the answer can take. Harness rejects async forms from older adapters lacking this delivery support. Use a matching runtime.

## Development

After `bin/bootstrap`, run `source env.sh` or enable direnv in the checkout. Setup installs the pinned Ponytail coding rules for contributors. Run `mise tasks` to list the available tasks.

- `mise run check` runs setup, generated-code checks, linters, Go race tests, clean Linux bootstrap, SSH provisioning and upgrades, and signed-in provider tests. The full check needs Docker, tmux, network access and provider logins. The live tests spend provider turns.
- `mise run verify-bootstrap` builds a local image with a unique tag and label. Docker removes the container when it exits. On success, failure, or interruption, the task checks the label before removing its tag. Shared layers and Docker's build cache remain available for later runs.
- `mise run test-go` runs the Go tests and test fixtures. `mise run generate --check` compares the committed protobuf and SQLite bindings against their sources.
- `mise run test-live` checks sessions and delegation. `mise run check-tools` exercises model selection and a temporary MCP fixture across the providers. Fixture servers and skills are built or installed only for their tests.
- `mise run prune-cli` removes only provider version directories under `dist/cli` that no local build references. `harness remote prune DEST` does the same for unused versions under the remote `~/.harness/cli`, including stale client-link checks. Neither removes harness builds or arbitrary user files; no build runs cleanup automatically.
