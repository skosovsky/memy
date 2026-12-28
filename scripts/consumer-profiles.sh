#!/usr/bin/env bash
set -euo pipefail
export GOENV=off GOWORK=off GOPROXY=https://proxy.golang.org GONOPROXY=none GOSUMDB=sum.golang.org GONOSUMDB=none CGO_ENABLED=1
root=github.com/skosovsky/memy
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for profile in minimum fresh; do
    dir="$tmp/$profile"
    mkdir "$dir"
    cp -R integration/consumer/. "$dir"
    (
        cd "$dir"
        go mod edit -dropreplace="$root" -require="$root@v0.5.1"
        ragy=v0.11.1 contexty=v0.14.2 toolsy=v0.22.2
        if [[ $profile == fresh ]]; then
            ragy=v0.12.2 contexty=v0.14.4 toolsy=v0.22.5
            for mod in ragy contexty toolsy toolsy/toolkits/memory toolsy/toolkits/rag; do
                name=${mod%%/*}
                go mod edit "-require=github.com/skosovsky/$mod@${!name}"
            done
        fi
        go mod tidy
        graph=$(go list -m all)
        printf '%s\n' "$profile" "$graph"
        if grep -q ' => ' <<<"$graph"; then exit 1; fi
        grep -Fx "$root v0.5.1" <<<"$graph"
        for mod in ragy contexty toolsy toolsy/toolkits/memory toolsy/toolkits/rag; do
            name=${mod%%/*}
            grep -Fx "github.com/skosovsky/$mod ${!name}" <<<"$graph"
        done
        go test -race -count=1 -timeout=30m -v ./ragy ./contexty
        go test -race -count=1 -timeout=30m -tags=integration,e2e -run '^Test(Integration|E2E)' -v .
    )
done
