#!/bin/bash
# Isolated, exact-source releases. No caller files or refs are changed.
set -euo pipefail
export GOWORK=off GIT_ALLOW_PROTOCOL=https:file GIT_OPTIONAL_LOCKS=0
unset MAKEFILES MAKEFLAGS MAKEOVERRIDES MODULES MFLAGS GOFLAGS VULN_DB MEMY_ARTIFACT_PROXY MEMY_CANDIDATE MEMY_RELEASE_VERSION
for key in commit.gpgSign tag.gpgSign push.gpgSign; do
  n=${GIT_CONFIG_COUNT:-0}
  export "GIT_CONFIG_KEY_$n=$key" "GIT_CONFIG_VALUE_$n=false" GIT_CONFIG_COUNT=$((n+1))
done
git() { command git -c commit.gpgSign=false -c tag.gpgSign=false -c push.gpgSign=false "$@"; }
fail() { echo "release: $*" >&2; exit 1; }
for key in GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_NAMESPACE GIT_CONFIG; do
  [[ -z ${!key:-} ]] || fail "unsupported repository selector: $key"
done
repo=$(git rev-parse --show-toplevel)
cd "$repo"
common=$(git rev-parse --git-common-dir)
[[ "$common" = /* ]] || common="$repo/$common"
base="$common/library-releases"
[[ ! -L "$base" ]] || fail 'state directory must not be a symlink'
mkdir -p "$base"
for legacy in "$common"/*-releases; do
  [[ "$legacy" == "$base" ]] && continue
  [[ ! -e "$legacy/active" && ! -e "$legacy/shell-active" ]] || fail "legacy active release at $legacy; inspect/finish with the previous tooling revision"
done
active="$base/active"
lock="$base/lock"
mkdir "$lock" 2>/dev/null || fail "another release is running; inspect stale lock manually: $lock"
preflight=
cleanup() {
  if [[ -n "$preflight" && -d "$preflight" && ! -L "$preflight" ]]; then
    python3 -c 'import shutil,sys; shutil.rmtree(sys.argv[1])' "$preflight"
  fi
  rmdir "$lock" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
put() {
  [[ ! -L "$active/$1" && ! -L "$active/$1.tmp" ]] || fail "record must not be a symlink: $1"
  printf '%s\n' "$2" > "$active/$1.tmp"; mv "$active/$1.tmp" "$active/$1"
}
get() { [[ -f "$active/$1" && ! -L "$active/$1" ]] || fail "invalid record $1"; cat "$active/$1"; }
clean() {
  local state
  state=$(git status --porcelain --untracked-files=no) || fail 'cannot inspect source'
  [[ -z "$state" ]] || fail 'tracked files and index must be clean'
}
main_source() {
  [[ $(git symbolic-ref --quiet HEAD) == refs/heads/main ]] || fail 'release requires local main checkout'
  git merge-base --is-ancestor "$source" refs/heads/main || fail 'source must belong to local main'
}
destination() {
  local raw effective push canonical=https://github.com/skosovsky/memy.git
  raw=$(git config --get-all remote.origin.url) || fail 'missing origin'
  [[ -n "$raw" && "$raw" != *$'\n'* ]] || fail 'multiple origin URLs'
  effective=$(git remote get-url --all origin)
  push=$(git remote get-url --push --all origin)
  [[ "$raw" == "$effective" && "$raw" == "$push" ]] || fail 'rewritten or multiple destinations'
  case "$raw" in
    "$canonical"|"${canonical%.git}"|git@github.com:skosovsky/memy.git|ssh://git@github.com/skosovsky/memy.git) echo "$canonical";;
    /*)
      if [[ -e "$raw" ]]; then
        [[ ! -L "$raw" && $(git -C "$raw" rev-parse --is-bare-repository) == true ]] || fail 'local origin must be bare'
      fi
      python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$raw";;
    *) fail 'unexpected origin';;
  esac
}
remote=$(destination)
check_url() {
  local dir=$1
  [[ "$(destination)" == "$remote" ]] || fail 'origin changed'
  [[ $(git -C "$dir" ls-remote --get-url -- "$remote") == "$remote" ]] || fail 'destination rewrite'
  # With -z, keys and values are separated by LF and each record ends in NUL.
  # A rewrite base may itself contain spaces, so splitting on whitespace is lossy.
  { git -C "$dir" config -z --get-regexp '^url[.].*[.]pushinsteadof$' || [[ $? == 1 ]]; } |
    python3 -c '
import os, sys
url = os.fsencode(sys.argv[1])
for row in sys.stdin.buffer.read().split(b"\0"):
    if row and url.startswith(row.partition(b"\n")[2]):
        sys.exit(1)
' "$remote" || fail 'push destination rewrite'
}
check_url "$repo"
notice() {
  local file="docs/releases/$version/NOTICE.md"
  if [[ $kind == break ]]; then
    [[ $(git ls-tree "$source" -- "$file" | awk '{print $1}') =~ ^100(644|755)$ ]] || fail "missing tracked $file"
    git show "$source:$file" | awk -v v="$version" '
      NR == 1 { valid = ($1 == "#" && $NF == v && (NF == 2 || $2 == "memy")) }
      END { exit !valid }
    ' || fail 'NOTICE version mismatch'
  fi
}
remote_main() {
  local rows
  check_url "$checkout"
  rows=$(git ls-remote --refs -- "$remote" refs/heads/main) || return 1
  remote_oid=$(printf '%s\n' "$rows" | awk '$2=="refs/heads/main" {print $1}')
  [[ "$remote_oid" =~ ^[0-9a-f]{40}$ ]] || return 1
  git -C "$checkout" fetch --quiet --no-tags -- "$remote" "$remote_oid" || return 1
}
fast_forward() {
  remote_main || fail 'cannot read existing remote main'
  git -C "$checkout" merge-base --is-ancestor "$remote_oid" "$source" || fail 'remote main cannot fast-forward to selected source'
  put remote-main "$remote_oid"
}
observe() {
  local rows ref oid found count=0 total=0 delivered=0
  if ! remote_main; then put status unknown; return 1; fi
  if git -C "$checkout" merge-base --is-ancestor "$source" "$remote_oid"; then delivered=1; fi
  if ! rows=$(git ls-remote --refs -- "$remote" 'refs/tags/*'); then put status unknown; return 1; fi
  while IFS=' ' read -r ref oid; do
    [[ -n "$ref" ]] || continue
    total=$((total+1))
    found=$(printf '%s\n' "$rows" | awk -v r="$ref" '$2==r {print $1}')
    if [[ -n "$found" && "$found" != "$oid" ]]; then put status collision; return 1; fi
    [[ -z "$found" ]] || count=$((count+1))
  done < "$active/refs"
  if (( count == total && delivered == 1 )); then put status complete
  elif (( count == 0 && delivered == 1 )) && same_record attempted yes && [[ "$source" != "$(get remote-main)" ]]; then
    put status partial
  elif (( count == 0 )); then put status none
  else put status partial; fi
}
load() {
  [[ -d "$active" && ! -L "$active" ]] || fail 'no active shell release'
  [[ $(get format) == 5 ]] || fail 'unsupported active record format; recover using its original tooling revision'
  [[ $(get branch) == refs/heads/main ]] || fail 'release branch record changed'
  [[ $(get remote) == "$remote" ]] || fail 'origin destination changed'
  source=$(get source); version=$(get version); kind=$(get kind)
  [[ "$source" =~ ^[0-9a-f]{40}$ && "$version" =~ ^v[01]\.[0-9]+\.[0-9]+$ ]] || fail 'invalid source/version record'
  [[ "$kind" == patch || "$kind" == break ]] || fail 'invalid release kind'
  validate_state
  checkout="$active/checkout"
  [[ -d "$checkout/.git" && ! -L "$checkout" && ! -L "$checkout/.git" ]] || fail 'invalid candidate checkout'
}
same_record() {
  [[ -f "$active/$1" && ! -L "$active/$1" ]] &&
    printf '%s\n' "$2" | cmp -s - "$active/$1"
}
validate_state() {
  local field value
  for field in status phase attempted initial-main remote-main candidate; do
    value=$(get "$field") || fail "invalid record $field"
    same_record "$field" "$value" || fail "invalid record $field"
    case "$field" in
      status) [[ "$value" =~ ^(none|unknown|collision|partial|complete)$ ]] || fail 'invalid record status';;
      phase) [[ "$value" == prepared || "$value" == preparing ]] || fail 'invalid record phase';;
      attempted) [[ "$value" == yes || "$value" == no ]] || fail 'invalid record attempted';;
      *) [[ "$value" =~ ^[0-9a-f]{40}$ ]] || fail "invalid record $field";;
    esac
  done
}
retryable() {
  if same_record status partial; then fail "partial publication, inspect before retry"; fi
  same_record status none || same_record status complete || fail 'run inspect before retrying an uncertain publication'
}
check_inventory() {
  local dirs paths file module
  dirs=$(git -C "$checkout" ls-tree -r --name-only "$source" | sed -n -e 's|^go.mod$|.|p' -e 's|/go.mod$||p' | LC_ALL=C sort)
  same_record modules "$dirs" || fail 'source module inventory changed'
  paths=$(
    scratch=$(mktemp -d "$base/manifest.XXXXXXXX") || exit 1
    trap 'rm -f "$scratch/go.mod"; rmdir "$scratch"' EXIT
    while IFS= read -r module; do
      file=go.mod; [[ "$module" == . ]] || file="$module/go.mod"
      [[ $(git -C "$checkout" ls-tree "$source" -- "$file" | awk '{print $1}') =~ ^100(644|755)$ ]] || exit 1
      git -C "$checkout" show "$source:$file" > "$scratch/go.mod" || exit 1
      go mod edit -json "$scratch/go.mod" | python3 -c 'import json,sys; print(json.load(sys.stdin)["Module"]["Path"])' || exit 1
    done < "$active/modules"
  ) || fail 'invalid source module path'
  same_record module-paths "$paths" || fail 'module paths changed'
}
validate() {
  local candidate parent changed path expected module ref allowed
  notice
  check_url "$checkout"
  local status
  status=$(git -C "$checkout" status --porcelain --untracked-files=all --ignored)
  [[ -z "$status" ]] || fail 'unexpected candidate files'
  for path in modules refs files module-paths; do get "$path" >/dev/null; done
  check_inventory
  [[ "$(cd "$checkout" && unset MAKEFILES MAKEFLAGS MAKEOVERRIDES MODULES && make --no-print-directory -s modules)" == "$(cat "$active/modules")" ]] || fail 'module inventory record changed'
  candidate=$(get candidate)
  [[ "$candidate" =~ ^[0-9a-f]{40}$ && $(git -C "$checkout" rev-parse HEAD) == "$candidate" ]] || fail 'candidate identity changed'
  [[ -z $(git -C "$checkout" status --porcelain --untracked-files=no) ]] || fail 'candidate is dirty'
  if [[ "$candidate" != "$source" ]]; then
    parent=$(git -C "$checkout" rev-list --parents -n 1 HEAD)
    [[ "$parent" == "$candidate $source" ]] || fail 'candidate ancestry changed'
  fi
  expected=$(while IFS= read -r module; do
    ref="refs/tags/$version"; [[ "$module" == . ]] || ref="refs/tags/$module/$version"
    printf '%s %s\n' "$ref" "$candidate"
  done < "$active/modules")
  same_record refs "$expected" || fail 'ref inventory record changed'
  allowed=$(while IFS= read -r module; do
    if [[ "$module" == . ]]; then printf 'go.mod\ngo.sum\n'; else printf '%s/go.mod\n%s/go.sum\n' "$module" "$module"; fi
  done < "$active/modules")
  same_record files "$allowed" || fail 'manifest allowlist record changed'
  changed=$(git -C "$checkout" diff --name-only "$source" "$candidate")
  while IFS= read -r path; do
    [[ -z "$path" ]] || grep -Fxq -- "$path" "$active/files" || fail "unexpected candidate file: $path"
  done <<< "$changed"
  while IFS=' ' read -r ref oid; do
    [[ "$oid" == "$candidate" ]] || fail 'ref record changed'
    if [[ $(git -C "$checkout" rev-parse --verify --quiet "$ref") != "$candidate" ]]; then
      # Local helper tags cannot block recovery of an already verified remote set.
      same_record attempted yes && same_record gate "$(proof)" &&
        observe && same_record status complete || fail 'candidate tag changed'
    fi
  done < "$active/refs"
}
seal() {
  local module ref oid existing
  : > "$active/refs"
  while IFS= read -r module; do
    ref="refs/tags/$version"; [[ "$module" == . ]] || ref="refs/tags/$module/$version"
    oid=$(get candidate)
    existing=$(git -C "$checkout" show-ref --verify --hash "$ref" 2>/dev/null || true)
    [[ -z "$existing" || "$existing" == "$oid" ]] || fail "isolated tag collision: $ref"
    [[ -n "$existing" ]] || git -C "$checkout" update-ref "$ref" "$oid" "$(printf '%040d' 0)"
    printf '%s %s\n' "$ref" "$oid" >> "$active/refs"
  done < "$active/modules"
}
prepare() {
  local module modpath file
  # Rebuild incomplete preparation from the same immutable source in the owned checkout.
  git -C "$checkout" reset --hard --quiet "$source"
  git -C "$checkout" clean -fdq

  : > "$active/files"
  while IFS= read -r module; do
    [[ "$module" == . || "$module" =~ ^[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$ ]] || fail "invalid module: $module"
    [[ "$module" != *..* ]] || fail 'invalid module traversal'
    modpath="$checkout/$module/go.mod"
    [[ -f "$modpath" && ! -L "$modpath" ]] || fail "invalid manifest: $module"
    file=go.mod; [[ "$module" == . ]] || file="$module/go.mod"
    printf '%s\n' "$file" >> "$active/files"
    if [[ "$module" == . ]]; then printf 'go.sum\n' >> "$active/files"; else printf '%s/go.sum\n' "$module" >> "$active/files"; fi
  done < "$active/modules"
  (cd "$checkout" && python3 scripts/candidate.py "$version" "$active" prepare)
  while IFS= read -r file; do
    [[ ! -L "$checkout/$file" ]] || fail "manifest must not be a symlink: $file"
    if [[ -f "$checkout/$file" ]]; then git -C "$checkout" add -- "$file"; fi
  done < "$active/files"
  if ! git -C "$checkout" diff --cached --quiet; then git -C "$checkout" commit --no-gpg-sign --quiet -m "chore: release $version"; fi
  (cd "$checkout" && python3 scripts/candidate.py "$version" "$active" check)
  put candidate "$(git -C "$checkout" rev-parse HEAD)"
  seal
  put phase prepared
}
next_version() {
    rows=$(git ls-remote --refs -- "$remote" 'refs/tags/*')
    latest=$(printf '%s\n' "$rows" | sed -n 's|^[0-9a-f][0-9a-f]*[[:space:]]refs/tags/v\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)$|\1|p' | sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1)
    IFS=. read -r major minor patch <<< "${latest:-0.0.0}"
    if [[ "$kind" == patch ]]; then patch=$((patch+1)); elif (( major == 0 )); then minor=$((minor+1)); patch=0; else fail 'v2+ requires a semantic import-version migration'; fi
    version="v$major.$minor.$patch"
}
check_tag_slot() {
  local wanted=$1 local_rows conflict scope inventory
  local_rows=$(git for-each-ref --format='%(objectname) %(refname)' refs/tags)
  for scope in local remote; do
    if [[ "$scope" == local ]]; then inventory=$local_rows; else inventory=$rows; fi
    conflict=$(printf '%s\n' "$inventory" | awk -v r="$wanted" 'NF==2 && ($2==r || index($2,r"/")==1 || index(r,$2"/")==1) {print $2}')
    [[ -z "$conflict" ]] || fail "$scope tag collision: $wanted with $conflict"
  done
}
fresh() {
  local saved=$version
  fast_forward
  next_version
  [[ "$version" == "$saved" ]] || fail 'remote version changed'
  while read -r ref oid; do
    check_tag_slot "$ref"
  done < "$active/refs"
}
proof() {
  printf '%s %s %s\n' "$source" "$(get candidate)" "$version"
  cat "$active/modules" "$active/module-paths"
}
gate() {
  if [[ -e "$active/gate" ]]; then
    same_record gate "$(proof)" || fail 'candidate proof changed'
    return
  fi
  printf 'Verifying candidate. Log: %s/matrix.log\n' "$active"
  (
    cd "$checkout"
    python3 scripts/candidate.py "$version" "$active" verify
    export MEMY_CANDIDATE="$checkout" MEMY_RELEASE_VERSION="$version"
    for target in modules lint test test-integration test-e2e test-live vuln cover fuzz bench; do
      make "$target"
    done
  ) < /dev/null > "$active/matrix.log" 2>&1
  validate
  put gate "$(proof)"
}
candidate_env() {
  export GOPATH="$active/gopath" GOFLAGS=-modcacherw GOMODCACHE="$active/cache-$source" GONOPROXY=none GOSUMDB=sum.golang.org
  export GONOSUMDB="$(head -n 1 "$active/module-paths")"
  export GOPROXY="$(python3 -c 'import pathlib,sys; print(pathlib.Path(sys.argv[1]).as_uri())' "$active/proxy"),https://proxy.golang.org"
}
operation=${1:-}
case "$operation" in
 inspect)
  load
  if same_record phase prepared || same_record attempted yes || [[ -e "$active/gate" ]]; then
    validate
    observe || true
  else
    [[ $(get phase) == preparing && $(get status) == none ]] || fail 'inconsistent preparation record'
  fi
  for field in format branch attempted initial-main remote-main source version kind phase candidate status; do [[ ! -f "$active/$field" ]] || printf '%s: %s\n' "$field" "$(get "$field")"; done
  exit 0;;
 abandon)
  load; check_inventory
  same_record attempted no && same_record status none || fail 'delivery possible'
  remote_main || fail 'unknown remote main'
  [[ "$remote_oid" == "$(get initial-main)" ]] || fail 'remote main changed'
  rows=$(git ls-remote --refs -- "$remote" 'refs/tags/*')
  [[ $(cd "$checkout" && make -s modules) == "$(get modules)" ]] || fail 'inventory changed'
  while read -r module; do
    ref="refs/tags/$version"; [[ "$module" == . ]] || ref="refs/tags/$module/$version"
    [[ -z $(printf '%s\n' "$rows" | awk -v r="$ref" '$2==r') ]] || fail 'tag exists'
  done < "$active/modules"
  mkdir -p "$base/history"
  mv "$active" "$(mktemp -d "$base/history/abandoned.XXXXXXXX")/record"
  exit 0;;
 finish)
  load; clean; validate
  same_record gate "$(proof)" || fail 'unverified candidate'
  observe || fail 'cannot confirm publication'
  [[ $(get status) == complete ]] || fail 'publication is not complete'
  mkdir -p "$base/history"; mv "$active" "$base/history/$version-$(get candidate)-shell"; exit 0;;
 resume)
  load; clean; main_source
  retryable;;
 patch|break)
  clean
  [[ -z ${2:-} || "$2" =~ ^[0-9a-f]{40}$ ]] || fail 'RELEASE_SOURCE must be a full commit SHA'
  requested=$(git rev-parse --verify "${2:-HEAD}^{commit}")
  source="$requested"; main_source
  if [[ -e "$active" ]]; then
    load
    [[ "$source" == "$requested" && "$kind" == "$operation" ]] || fail 'finish or resume the existing candidate first'
    retryable
  else
    kind=$operation
    next_version
    notice
    [[ ! -L "$active" ]] || fail 'invalid active path'
    preflight=$(mktemp -d "$base/preflight.XXXXXXXX")
    active=$preflight

    put format 5; put attempted no; put branch refs/heads/main
    put source "$source"; put version "$version"; put kind "$kind"; put remote "$remote"; put phase preparing; put status none
    checkout="$active/checkout"
    git init --quiet "$checkout"
    check_url "$checkout"
    [[ $(git -C "$checkout" ls-remote --get-url -- "$repo") == "$repo" ]] || fail 'local source rewrite'
    git -C "$checkout" fetch --quiet --no-tags "$repo" "$source"
    git -C "$checkout" config core.hooksPath /dev/null
    git -C "$checkout" checkout --quiet --detach "$source"
    for key in user.name user.email; do
      value=$(git config --get "$key" || true); [[ -z "$value" ]] || git -C "$checkout" config "$key" "$value"
    done
    (cd "$checkout" && unset MAKEFILES MAKEFLAGS MAKEOVERRIDES MODULES && make --no-print-directory -s modules) > "$active/modules"
    [[ $(head -n 1 "$active/modules") == . && $(sort "$active/modules" | uniq -d | wc -l | tr -d ' ') == 0 ]] || fail 'invalid release module inventory'
    : > "$active/module-paths"
    while IFS= read -r module; do
      [[ "$module" == . || "$module" =~ ^[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$ ]] || fail 'invalid module directory'
      [[ "$module" != *..* ]] || fail 'invalid module traversal'
      file=go.mod; [[ "$module" == . ]] || file="$module/go.mod"
      mode=$(git -C "$checkout" ls-tree "$source" -- "$file" | awk '{print $1}')
      [[ "$mode" == 100644 || "$mode" == 100755 ]] || fail "manifest must be a tracked regular file: $file"
      path=$(cd "$checkout/$module" && go list -m -f '{{.Path}}')
      [[ "$module" == . || "$path" == "$(head -n 1 "$active/module-paths")/$module" ]] || fail "unexpected module path: $path"
      printf '%s\n' "$path" >> "$active/module-paths"
      ref="refs/tags/$version"; [[ "$module" == . ]] || ref="refs/tags/$module/$version"
      check_tag_slot "$ref"
    done < "$active/modules"
    check_inventory
    fast_forward
    put initial-main "$remote_oid"
    candidate_env
    prepare
    validate
    mv "$active" "$base/active"
    preflight=
    active="$base/active"
    checkout="$active/checkout"
  fi;;
 *) fail 'usage: release.sh patch|break [SOURCE] | inspect|resume|finish|abandon';;
esac
check_inventory
candidate_env
notice
if [[ $(get phase) != prepared ]]; then
  if [[ -f "$active/candidate" ]]; then
    [[ $(git -C "$checkout" rev-parse HEAD) == "$(get candidate)" ]] || fail 'interrupted candidate identity changed'
    [[ -z $(git -C "$checkout" status --porcelain --untracked-files=no) ]] || fail 'interrupted candidate is dirty'
    seal; validate; put phase prepared
  else prepare; fi
fi
validate
observe || fail "publication $(get status); inspect before retry"
if [[ $(get status) != complete ]]; then
  [[ $(get status) == none ]] || fail 'partial publication, refusing fast-forward or tag retry'
  fresh
  gate
  confirmed_candidate=$(get candidate)
  confirmed_refs=$(get refs)
  validate
  same_record candidate "$confirmed_candidate" && same_record refs "$confirmed_refs" || fail 'confirmation changed'
  refs=("$source:refs/heads/main")
  while IFS=' ' read -r ref oid; do
    [[ "$oid" == "$confirmed_candidate" ]] || fail 'unexpected tag object'
    refs+=("$oid:$ref")
  done <<< "$confirmed_refs"
  printf 'Source: %s\nCandidate: %s\nVersion: %s\nDestination: %s\n' "$source" "$confirmed_candidate" "$version" "$remote"
  printf 'refs/heads/main %s\n%s\n' "$source" "$confirmed_refs"
  read -r -p 'Publish these exact refs? [y/N] ' answer
  [[ "$answer" == y || "$answer" == Y ]] || fail 'aborted; candidate retained'
  clean; main_source; validate_state; same_record status none || fail "status changed"; validate; fresh
  same_record candidate "$confirmed_candidate" && same_record refs "$confirmed_refs" || fail 'confirmation changed'
  same_record gate "$(proof)" || fail 'candidate proof changed'
  put attempted yes
  put status unknown
  git -C "$checkout" push --atomic --no-signed --no-follow-tags --recurse-submodules=no -- "$remote" "${refs[@]}" || true
  observe || fail 'publication unknown/collision; run inspect'
  [[ $(get status) == complete ]] || fail "publication $(get status); candidate retained"
fi
same_record gate "$(proof)" || fail 'unverified publication'
printf 'Published and verified remote refs for %s (%s). Run release.sh finish to archive the record.\n' "$version" "$(get candidate)"
