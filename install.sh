#!/bin/sh
# Puts the ersava command of the newest release into ~/.local/bin, or into $ERSAVA_BIN.
# For Linux and macOS. One file; delete it to take it away again.
#
#   curl -fsSL https://raw.githubusercontent.com/Bey0ndStack/ersava-cli/main/install.sh | sh
#   … | ERSAVA_VERSION=0.1.0 sh        that version and not the newest
set -eu
RELEASES=https://github.com/Bey0ndStack/ersava-cli/releases

sums() { if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

fetch() { # address, file
    if command -v curl >/dev/null; then
        curl -fsSL --proto '=https' --retry 3 -o "$2" "$1"
    else
        wget -qO "$2" "$1"
    fi
}

main() {
    case $(uname -s) in
        Linux) system=linux ;;
        Darwin) system=darwin ;;
        *) echo "This script knows Linux and macOS, not $(uname -s). For Windows: $RELEASES" >&2; exit 1 ;;
    esac
    case $(uname -m) in
        x86_64) processor=amd64 ;;
        aarch64 | arm64) processor=arm64 ;;
        *) echo "This processor is not supported: $(uname -m)" >&2; exit 1 ;;
    esac
    target=${ERSAVA_BIN:-$HOME/.local/bin}
    mkdir -p "$target"
    target=$(cd "$target" && pwd)
    folder=$(mktemp -d)
    trap 'rm -rf "$folder"' EXIT
    cd "$folder"

    # the first line of the list says which version it is: "# Ersava programs 0.1.0"
    if [ -n "${ERSAVA_VERSION:-}" ]; then
        fetch "$RELEASES/download/v$ERSAVA_VERSION/checksums.txt" checksums.txt
    else
        fetch "$RELEASES/latest/download/checksums.txt" checksums.txt
    fi
    version=$(sed -n '1s/^# Ersava programs \([0-9][0-9.]*\)$/\1/p' checksums.txt)
    [ -n "$version" ] || { echo "This is not the list of a release; nothing was installed." >&2; exit 1; }
    archive=ersava_${version}_${system}_$processor.tar.gz
    fetch "$RELEASES/download/v$version/$archive" "$archive"
    grep "  $archive\$" checksums.txt | sums -c - >/dev/null 2>&1 || {
        echo "The download is not the file of the release; nothing was installed." >&2
        exit 1
    }
    tar -xzf "$archive" ersava
    chmod 0755 ersava
    mv ersava "$target/ersava"
    echo "ersava $version is in $target"
    case ":$PATH:" in *":$target:"*) ;; *) echo "That folder is not in your PATH yet." ;; esac
}
main "$@" # a broken download runs nothing: the last line starts everything
