# shellcheck shell=sh
# Remove only marked, unreferenced provider CLI version directories under a CLI root.
# Arguments: cli-root reference-root [reference-root ...]
prune_provider_clis() {
    cli=$1
    shift
    [ -e "$cli" ] || return 0
    if [ -L "$cli" ] || [ ! -d "$cli" ]; then
        echo "refusing to prune a symlinked or non-directory CLI root" >&2
        return 1
    fi
    (
        exec 9<>"$cli/.lock" || exit 1
        if command -v flock >/dev/null; then flock -x 9; else /usr/bin/perl -e 'flock(STDIN, 2) or die $!' <&9; fi || exit 1
        prune_provider_clis_locked "$cli" "$@"
    ) || return $?
}

prune_provider_clis_locked() {
    cli=$1
    shift
    # find does not descend through symlinks. Refuse hidden client or build links.
    for scan in "$@"; do
        if [ -L "$scan" ]; then
            echo "refusing to prune a symlinked reference root" >&2
            return 1
        fi
        for bin in "$scan"/*/bin; do
            if [ -L "$bin" ] || [ -L "${bin%/bin}" ]; then
                echo "refusing to prune a symlinked build or client" >&2
                return 1
            fi
        done
    done
    for path in "$cli"/*; do
        [ -d "$path" ] && [ ! -L "$path" ] || continue
        name=${path##*/}
        case "$name" in
            claude-*-linux-x64 | claude-*-linux-arm64 | claude-*-darwin-arm64 | codex-*-linux-x64 | codex-*-linux-arm64 | codex-*-darwin-arm64 | agy-*-linux-amd64 | agy-*-linux-arm64 | agy-*-darwin-arm64) ;;
            *) continue ;;
        esac
        [ -f "$path/.harness-provider-version" ] && [ ! -L "$path/.harness-provider-version" ] || continue
        referenced=0
        for scan in "$@"; do
            [ -e "$scan" ] || continue
            error="$cli/.prune-error.$$"
            [ ! -e "$error" ] || return 1
            refs=$(find "$scan" -type l -exec sh -c '
                candidate=$1
                name=$2
                error=$3
                shift 3
                for link do
                    target=$(readlink "$link") || { : >"$error"; exit 1; }
                    case "$target" in
                        "$candidate" | "$candidate"/* | */"$name" | */"$name"/*) printf yes; break ;;
                    esac
                done
            ' sh "$path" "$name" "$error" {} +)
            status=$?
            if [ "$status" -ne 0 ] || [ -e "$error" ]; then
                rm -f "$error"
                return 1
            fi
            case "$refs" in
                *yes*)
                    referenced=1
                    break
                    ;;
            esac
        done
        if [ "$referenced" = 0 ]; then
            chmod -R u+w "$path" && rm -rf -- "$path" && printf 'pruned %s\n' "$path" || return 1
        fi
    done
}
