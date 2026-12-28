#!/usr/bin/env bash
set -euo pipefail
readgit() { git -c commit.gpgSign=false -c tag.gpgSign=false -c push.gpgSign=false "$@"; }
sha=$(readgit rev-parse HEAD)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/home"
host=$(docker context inspect --format '{{.Endpoints.docker.Host}}')
image=catthehacker/ubuntu@sha256:6a02a73c40afee2b08159858a4c57fc1977da4c6f53a2e9b807f7677f16616f1
act --version
docker version --format '{{.Client.Version}} {{.Server.Version}}'
echo "$sha $image linux/arm64"
readgit clone --quiet --no-local . "$tmp/repo"
cd "$tmp/repo"
readgit checkout --quiet --detach "$sha"
readgit remote set-url origin https://github.com/skosovsky/memy.git
for file in .env .secrets .vars .actrc; do test ! -e "$file"; done
status=0
for ref in pull/25/merge heads/main tags/v0.5.2; do
    event=push
    if [[ $ref == pull/* ]]; then
        event=pull_request
        printf '{"action":"opened","number":25,"pull_request":{"number":25,"base":{"ref":"main"},"head":{"ref":"task/0025","sha":"%s"}}}\n' "$sha" >"$tmp/event.json"
    else
        printf '{"ref":"refs/%s","after":"%s"}\n' "$ref" "$sha" >"$tmp/event.json"
    fi
    code=0
    env -i PATH="$PATH" HOME="$tmp/home" DOCKER_HOST="$host" GIT_ALLOW_PROTOCOL=https:file \
        GIT_CONFIG_COUNT=3 GIT_CONFIG_KEY_0=commit.gpgSign GIT_CONFIG_VALUE_0=false \
        GIT_CONFIG_KEY_1=tag.gpgSign GIT_CONFIG_VALUE_1=false GIT_CONFIG_KEY_2=push.gpgSign GIT_CONFIG_VALUE_2=false \
        act "$event" -W .github/workflows/ci.yml -e "$tmp/event.json" \
        --container-architecture linux/arm64 -P "ubuntu-latest=$image" --container-daemon-socket - \
        --env-file /dev/null --secret-file /dev/null --var-file /dev/null --rm --pull=false 2>&1 | tee "$tmp/result" || code=$?
    if ((code == 0)) && ! grep -Eq 'memy-CI/check.*Job succeeded' "$tmp/result"; then
        echo "Missing check completion" >&2
        code=1
    fi
    echo "$event refs/$ref check exit=$code"
    if ((code)); then status=$code; fi
done
exit "$status"
