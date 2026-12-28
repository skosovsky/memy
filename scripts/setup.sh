#!/usr/bin/env bash
# Bootstrap from the repository root, even before Make is available.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOWORK=off CGO_ENABLED=1 GOTOOLCHAIN=local
export GOBIN="$PWD/.tools/bin"
export PATH="$GOBIN:$PATH"
version=$(awk '$1 == "go" {print $2; exit}' go.mod)

if [[ $(uname -s) == Linux ]] && command -v apt-get >/dev/null &&
    { ! command -v git || ! command -v cc || ! command -v make ||
      ! command -v curl || ! command -v python3 || ! test -s /etc/ssl/certs/ca-certificates.crt; } >/dev/null; then
    admin=()
    if [[ $EUID != 0 ]]; then admin=(sudo -n); fi
    "${admin[@]}" apt-get update
    "${admin[@]}" env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        build-essential ca-certificates curl git python3
fi
for tool in git cc make curl python3; do
    command -v "$tool" >/dev/null || { echo "Missing $tool" >&2; exit 1; }
done
python3 -c 'import sys; sys.exit(0 if sys.version_info >= (3,9) else "Python 3.9+ required")'
mkdir -p "$GOBIN"
if [[ $(go env GOVERSION 2>/dev/null || true) != "go$version" ]]; then
    case "$(uname -s)-$(uname -m)-$version" in
        Linux-x86_64-1.27.5) arch=amd64; sha=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91 ;;
        Linux-aarch64-1.27.5) arch=arm64; sha=6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb ;;
        *) echo "Install Go $version for this platform first" >&2; exit 1 ;;
    esac
    # The Go source tree must stay outside the Git source inventory.
    dest="${XDG_CACHE_HOME:-$HOME/.cache}/memy/go$version-$arch"
    mkdir -p "$dest"
    if [[ ! -x "$dest/go/bin/go" ]]; then
        archive=$(mktemp)
        trap 'rm -f "$archive"' EXIT
        curl -fsSL --retry 3 "https://go.dev/dl/go$version.linux-$arch.tar.gz" -o "$archive"
        echo "$sha  $archive" | sha256sum -c -
        tar -xzf "$archive" -C "$dest"
    fi
    for cmd in go gofmt; do ln -sf "$dest/go/bin/$cmd" "$GOBIN/$cmd"; done
fi
go version
[[ $(go env GOVERSION) == "go$version" ]]
if ! "$GOBIN/golangci-lint" --version 2>/dev/null | grep -F 'version 2.16.0 ' >/dev/null; then
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
fi
if ! command -v govulncheck >/dev/null ||
    ! go version -m "$(command -v govulncheck)" | grep -E 'mod[[:space:]]+golang.org/x/vuln[[:space:]]+v1\.11\.0[[:space:]]' >/dev/null; then
    go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
fi
modules=$(make --no-print-directory -s modules)
while IFS= read -r module; do
    (cd "$module" && go mod download && go mod verify)
done <<< "$modules"
