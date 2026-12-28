# Repository verification

Make uses Go, golangci-lint and Python 3 (standard library). Modules are discovered
from go.mod files, excluding hidden directories and vendor. All commands use
GOWORK=off. Test discovery and release archive checks require Python 3.9 or newer.

| Command | Scope |
|---|---|
| `make setup` | Download and verify modules and install the pinned Go tools. On a minimal Debian 12 image run `bash scripts/setup.sh` first. |
| `make build` | Compile all module packages. No service is started. |
| `make run` | Run the lifecycle example with temporary SQLite data. |
| `make vet` | Run go vet across all modules. |
| `make fmt` | Apply the configured Go formatters. Review the diff. |
| `make check` | Build, vet, check formatting and lint, then run ordinary Go tests with caching and a 45 minute package timeout. |
| `make modules` | List all discovered development modules. |
| `make test` | Fresh ordinary race tests across all modules. |
| `make test-integration` | Files with integration build tag; execute TestIntegration… functions only. |
| `make test-e2e` | Files with e2e build tag; execute TestE2E… functions only. |
| `make test-live` | Files with live build tag; execute TestLive… functions only, including paid calls. |
| `make vuln` | Check govulncheck v1.11.0 and database timestamp, then scan every module. |
| `make lint` | Formatting diff and lint without rewriting files. |
| `make fix` | Go fix, formatting and lint fixes; modifies files. |
| `make fuzz` | Every discovered fuzz function separately, 30 seconds per function. |
| `make bench` / `make cover` | Benchmarks / per-module coverage. |

Build tags alone do not exclude ordinary test files. Profile targets combine the tag
with a matching test-name prefix so a module without such tests executes none.
Use the same convention for new tests; each profile runs directly through Go too:

```sh
GOWORK=off go test -race -tags=integration -run '^TestIntegration' ./...
GOWORK=off go test -race -tags=e2e -run '^TestE2E' ./...
```

Recipes use tools from PATH and explicitly propagate command failures.
Local CI runs `make setup`, `make check`, fresh race tests, integration and e2e.
Setup reads the Go version from go.mod. It installs golangci-lint v2.16.0
and govulncheck v1.11.0 in .tools/bin if matching versions are missing.
For direct Go commands prepend that directory to PATH from the repository root.
Use `make check` after setup for local verification. To reproduce a failed case,
change to the failing module and use `GOWORK=off go test -count=1 -v -run NAME ./...`
with its original build tags and race flag. Inspect the first failed package.
For race diagnostics retain the full report.
The scanner test uses a synthetic offline database. For a release, run the
[full matrix](release/runbook.md) on source and review the candidate log.
Each test profile lists available tests by package and reports JSON events.
Check `skip` events against the preceding test output. A tagged-only test
outside the profile prefix fails discovery. Coverage files are temporary.

## Project content

The modules are the root library (including examples), tools, and integration/consumer.
All discovered modules are tested and published; module paths follow github.com/skosovsky/memy and each directory. There is no separate publication inventory.

SQLite requires CGO_ENABLED=1 and a C compiler. Cross-process fencing uses integration; TCP checkpoint recovery and consumer lifecycle use e2e. Consumer compatibility uses integration with pinned ragy/contexty/toolsy dependencies and a local root replace.

Candidate integration checks construct artifacts for every module and remove internal replaces only in a temporary copy. Published e2e checks use memy v0.5.1 by default, checksum verification and an isolated module cache. MEMY_REF selects an explicit published version. Network/tool failures fail selected profiles. No Docker, PDF runtime, sibling checkout or go.work is required.

Live-provider tests are currently absent. Historical benchmark reports remain archived; their retired Python generators are not supported tooling.

## Artifact profiles

`testdata/consumer/revisions.json` is a historical fixture from the
[issue 1 review](reviews/issue-1/matrix.md). Its ragy v0.8.0, contexty v0.13.2
and toolsy v0.18.0 commits document that run. Current artifact checks read
the pins from the selected consumer ZIP's go.mod.

The published profile resolves the root, integration/consumer and tools at
v0.5.1 by default. MEMY_REF selects a single published version of all three.
Use the lifecycle example from that root archive and copy the corresponding
consumer archive recursively to a writable temporary directory. Its manifest
defines the expected dependency versions. Never modify a module cache entry.

The candidate profile exports indexed source, prepares internal requirements
and builds a file proxy. Development uses a relative replace only in the working
consumer. Both external profiles reject replacements, require exact internal
versions and compare package names and test identities, including all eight
baseline scenarios. A missing package, renamed scenario, failed or skipped
test or unavailable artifact fails the profile. The candidate profile also builds a
program from an empty module for each of integration/consumer/ragy and
integration/consumer/contexty and fails if one brings in the other, toolsy or
the SQLite driver. It also runs a copy of examples/domain in an external module
with cgo disabled. An explicit MEMY_CANDIDATE
must contain all three modules. An indexed checkout also rejects unindexed
Go sources in otherwise ignored packages such as dist. The check walks
the filesystem, including native sources and headers, explicitly imported
hidden packages and nested Git checkouts. It excludes Git metadata and the
repository's local .cursor/tasks evidence. For packages with `//go:embed`,
`go list -test` resolves package, internal test and external test patterns with and without race detection in
each local profile. Every matched file must be indexed, including ignored
files and resources with arbitrary extensions.
Each candidate ZIP must include every file of its module except Git metadata.
Nested modules are checked separately. Keep resources outside vendor trees
because module ZIP construction can omit them. The default test file inventory
uses Go's JSON output to preserve spaces in filenames. Tagged-only consumer
tests must use the TestIntegration or TestE2E prefix of their profile.
The archive and Make use scripts/discovery.go to distinguish a runnable
TestMain(*testing.T) from the TestMain(*testing.M) entry point. Executable
examples, fuzz tests and benchmarks confined to these tagged profiles also
fail discovery when their names fall outside the selected filter.

<a id="local-ci"></a>
## Local CI

GitHub workflow 374765352 is disabled manually. Keep ci.yml in Git.
From a full clone run `make act` on the committed SHA. It needs act 0.2.97,
Docker (tested with 29.9.2), network access and Linux arm64 support.
The script pins catthehacker/ubuntu by digest, clones HEAD without local
files, uses an empty HOME and passes no personal env, vars or secrets.
Run only one memy workflow at a time per Docker daemon. Its fixtures exercise PR to main, push to main and a synthetic v0.5.2 tag.
No refs are pushed. The only job is check, with no matrix or dependencies.
Require three completed jobs and inspect the step output, including skips.
A dry run, an empty plan or a missing job cannot establish acceptance.
For rollback the owner can re-enable that ID after checking branch rules.

`make lint` ends by checking that exhaustive reports the omitted enum member
in both a switch and a map literal. The two diagnostics are expected.
`make test-profiles` compares two disposable copies of the current consumer
against published memy v0.5.1. It rejects replacements and unexpected versions
in go list -m all. The minimum is pinned in integration/consumer/go.mod.
The second graph selects ragy v0.12.2, contexty v0.14.4 and toolsy plus its
memory and rag toolkits at v0.22.5. Run both with CGO and a C compiler.
For ragy expect a skip of TestSearchConformance/exact_visibility_bindings
and a pass of TestMinimumAcrossPublication. The adapter rejects Minimum.
Starting with v0.5.0, published e2e also installs each adapter separately and checks the build graph.
