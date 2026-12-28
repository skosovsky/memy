# Shell release

The common release implementation uses Bash, Git, Make, Python 3, govulncheck v1.11.0 and the standard Go CLI.
Bash owns the transaction. Python builds module archives and checks test discovery.

The caller must be on local `main` with a clean tracked/index state. Untracked
files are preserved and excluded. Preflight rejects indexed symlinks,
non-regular files and files under any vendor directory before writing the
private proxy. Each index entry must be a regular file at stage zero, even
when Git checks out symbolic links as text. Module roots must match discovery.
Keep VCS directories and module-root .hg_archival.txt out of the index and
move embedded resources out of vendor before release. Checkout bytes must match
the Git archive produced with core.autocrlf=input and core.eol=lf. Avoid
export-ignore and export-subst for tracked inputs. Go reads module manifests
and inherited licenses directly from Git. Keep go.mod and the root LICENSE
byte-identical to their blobs. Preflight checks portable ZIP paths and sizes
and checks the index again after preparing the release commit. Source defaults to HEAD; an explicit full SHA
must be an ancestor of local main. Origin must have exactly one push destination
and an existing main that can fast-forward to the selected source. An older
source cannot rewind remote main. The caller's branch, HEAD, files and tags remain
unchanged throughout the transaction.

Versions come from remote root tags. Patch increments patch; break increments
minor before v1. A breaking transition from v1 to v2 is blocked until an import-path
migration is implemented. The selected source's `make modules` discovers
all modules without a separate publication inventory. Root tags
use `vX.Y.Z`; nested module tags use their directory prefix.

Before creating an active record, preflight checks every module for regular
manifest files (go.sum may be absent), unsupported external replacements and
internal dependency cycles. It prepares and validates the candidate in a temporary
checkout, requiring clean `go mod tidy -diff` and `go mod verify` in every module. The active record appears only after
this succeeds. Correct rejected inputs in a new source commit.

Run the full matrix on source before invoking release. The script runs it again on candidate.
It updates internal requirements to the new version and removes internal development
replacements only there. When updating an already published internal dependency,
it removes that requirement's obsolete checksums before resolving the new archives. Only go.mod/go.sum files may change in the release commit.
A failed prerequisite, source gate, preparation or candidate identity check prevents push.

After displaying the source, candidate, destination and exact refs for confirmation,
one atomic push disables automatic following of tags and recursive submodule
pushes. Preflight rejects exact, parent and descendant tag conflicts. Ref
sources are the displayed object IDs, so a moving local tag cannot change
the approved objects. The push publishes only these refs:

- source SHA to `refs/heads/main`, keeping its development replacements;
- candidate SHA to the exact root/module release tags, with prepared manifests.

There is no force, broad `--tags`, or non-atomic fallback. Remote main is rechecked
before push; a concurrent incompatible update rejects publication. Remote tags must
match exact candidate identities. Remote main must equal source or contain it in
its history. Publication completes after these remote-ref checks; no consumer
installation or proxy polling runs after push. Artifact and consumer checks remain
ordinary Go integration/e2e tests in the source gate.

## Recovery

Format-5 plain-text records live under `library-releases/active` in the Git common
directory. They retain destination, branch, observed remote main, source, candidate,
version, phase, an explicit attempted flag (no or yes) and publication status.
Incomplete or malformed records block recovery. A changed local helper tag blocks
publication. After an attempt, recovery tolerates that change only with an intact
candidate, matching gate and verified complete remote delivery. Records are never evaluated as shell code.
A local lock prevents concurrent releases; after process termination, verify the
process is gone before manually removing a stale lock.

`inspect` refreshes remote observations. `resume` reuses the same version and
candidate; unknown results require inspection first. A lost response after push is
resolved by reading refs. Later forward movement of remote main is acceptable if
source ancestry is verified; a different tag is always a collision. Recovery never
rewinds main or overwrites/deletes a tag. `finish` archives only a verified release.

Historical records remain untouched. An active record under an older release state
directory, or an unsupported record format, blocks new publication: finish/recover
it using its original tooling revision before using the new script.

## Verification

Go tooling tests exercise the protocol against disposable bare repositories, including nested modules. Candidate integration checks validate every artifact and consumer composition. Published e2e checks use the pinned memy v0.5.1 baseline by default. These checks never publish to production. GitHub CI is disabled. Run [local CI](../verification.md#local-ci) on the committed source with `make act`, including both consumer profiles. Record the SHA, three check results and skips. A missing result blocks release. Keep the full candidate matrix below. SQLite requires CGO and a C compiler.

## Transaction contract

Before preparing a patch or break, run these targets in order on the same clean main
commit, without MODULES or test overrides. Capture output outside the tree.


```sh
set -e
export GOWORK=off CGO_ENABLED=1 GIT_ALLOW_PROTOCOL=https:file
for key in commit.gpgSign tag.gpgSign push.gpgSign; do
  n=${GIT_CONFIG_COUNT:-0}
  export "GIT_CONFIG_KEY_$n=$key" "GIT_CONFIG_VALUE_$n=false" GIT_CONFIG_COUNT=$((n+1))
done
readgit() { git -c commit.gpgSign=false -c tag.gpgSign=false -c push.gpgSign=false "$@"; }
source_sha=$(readgit rev-parse --verify HEAD)
make modules
make lint
make test
make test-integration
make test-e2e
make test-live
make vuln
make cover
make fuzz
make bench
test "$source_sha" = "$(readgit rev-parse --verify HEAD)"
readgit diff --exit-code
readgit diff --cached --exit-code
```

After verifying the logs, choose one operation. Use
`make release RELEASE_SOURCE="${source_sha:?}"` for a break or
`make release-patch RELEASE_SOURCE="${source_sha:?}"` for a patch.
Before answering the prompt check the destination, both commit IDs, the
version and every ref against the source inventory. Review the candidate's
`matrix.log` under the active record, including skips. Decline on uncertainty.
For recovery use `make release-inspect`, then `make release-resume` for
the same transaction. Compare all remote refs and run `make release-finish`
only after complete delivery.

Use only authorized test credentials and allow for a second live run on a
different candidate. Check JSON test events, skipped cases and discovery lists.
An unavailable scanner database, missing suite or unknown result blocks release.
Check the tracked docs/releases/<version>/NOTICE.md on the selected source.
Only github.com/skosovsky/memy over HTTPS (including canonical SSH origin
converted locally) or a disposable absolute local bare path is accepted.
URL rewrites, multiple destinations, dirty tracked state, divergent main,
reserved refs and invalid module paths must fail before publication.

The candidate uses a private file proxy and cache. Verify its external import,
module sums and full matrix before confirming. A saved gate binds both commits
and the module inventory. Missing evidence requires a new check. Mismatched
evidence, a changed version, partial publication or unexpected files block push.
If a candidate check fails with an active record, use make release-abandon only before any push attempt,
with the original remote main unchanged and all intended tags still absent. Resume preserves that initial observation. This archives
the preparation for diagnosis. Never discard an ambiguous transaction.
