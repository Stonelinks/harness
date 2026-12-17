# Working on harness

Read the [Ponytail rules](.agents/skills/ponytail/SKILL.md) at the default full level for coding tasks. Run `bin/bootstrap` on a fresh checkout to install the pinned skills and toolchain. Source `env.sh` in Bash or Zsh, or use `direnv allow`, to put the built CLI, adapters and development tools on PATH.

## Development

The Go module lives at the repository root. Change protobuf or SQL inputs and run `mise run generate` to update their Go bindings. Use `mise run fmt` to format the project's sources. Pin tool versions in `mise.toml`, refresh `mise.lock` with `mise lock`, and commit both files. Use Bun and commit `bun.lock` with dependency changes.

Run `mise run check` to build from this checkout, compare generated bindings, run Go tests with the race detector, and check Go, JavaScript, shell scripts, Dockerfiles and environment setup. The host also runs the clean Linux bootstrap, SSH provisioning and daemon drain, signed-in provider sessions, and model and MCP tool checks. Run an individual stage by its name in `mise tasks`. Add new verification stages to `mise-tasks/check`.

The full host check needs a running Docker engine, OpenSSH, tmux, network access and signed-in provider CLIs. The bootstrap image has no provider logins or Docker socket and runs the unsigned development checks. Dependency installation and vulnerability databases use the network.

Work against the `main` branch in this repository. Work from the current checkout. Check `git status` before editing or committing, preserve concurrent changes, and stage your paths explicitly. Keep provider credentials and personal configuration outside the repository.
