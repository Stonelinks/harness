# shellcheck shell=bash
# Source in Bash or Zsh after bin/bootstrap.
_harness_root=$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)
if _harness_env=$(cd "$_harness_root" && dist/tools/mise env --shell bash); then
    eval "$_harness_env"
else
    echo "Run bin/bootstrap before sourcing env.sh" >&2
    unset _harness_root _harness_env
    return 1
fi
unset _harness_root _harness_env
