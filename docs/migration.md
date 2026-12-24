# Persisted format v4 — clear break

Database metadata and all persisted envelopes use version 4. Only v4 is supported.
Opening a v3 database returns `ErrSchema`. The engine checks each envelope
before using its data and rejects mixed versions. Never edit version markers
in place. Keep the source database unchanged for a separate offline migration. Existing audit snapshots describe
their historical version, not acceptance of this implementation.

Call `Accept` with the exact purpose intended for `Commit` and pass its
returned `Acceptance` unchanged. Schema 4 requires `purpose` even when its
value is the empty string. A new purpose requires another authorized review.
A mismatched first commit returns `ErrStaleAcceptance` and leaves the operation
ID available. A changed purpose on a committed ID returns `ErrConflict`.
Older facts carry no proof of purpose. Review pending decisions again and
verify the legal and policy basis for retaining each existing fact.

Provision a fresh v4 database or write a host-owned reviewed import using
Remember → Accept → Commit. Authenticate scope, register exact source revisions,
and supply current authority/retention/reconciliation policies. Do not forge
RecordedAt or reinterpret unknown valid-time. Consumer codec versions remain
independent of the library storage version. Restore/reapply the current durable
revocations before serving an imported/restored canonical database; an old backup
is not evidence of the current revocation ledger.

Record now carries AuthorityPolicyVersion and Reconciliation. The latter stores
the initial mode, resolver PolicyVersion, sensitive Basis and exact Related refs.
Record.Related and Record.PolicyVersion are removed. All callers and schemas
use the new contract directly. Basis is purged with knowledge, not retained in
content-free receipts. JSON wire rejects invalid UTF-8 and unpaired surrogates.

## Retrieval API break

The retrieval API changes directly; there are no compatibility aliases or
implicit defaults. These runtime changes leave persisted schema version 4
unchanged. Update each Search adapter and every Recall caller together:

- Set SearchOptions.MaxCandidates to 1..10000; zero is ErrInvalid. Declare
  SearchCapabilities.BoundedCandidates and honor the requested returned count.
  Missing support is ErrUnsupported; excess results are ErrBudget before core
  decodes or validates canonical records. Report intentional truncation through
  SearchResult.CandidatesTruncated. RecallOptions.Limit remains a separate
  maximum for selected records, also 1..10000.
- Replace RecallResult.Complete checks with the specific guarantee needed:
  Coverage for backend availability/visibility, MinimumSatisfied for an exact
  visibility token, and RecallProgress for returned candidates, canonical
  filtering, ranking omissions and truncation. Coverage status `complete` is
  replaced by `ready`; neither `ready` nor a short/empty result promises that
  all relevant knowledge was found. All-unavailable is ErrUnavailable.
- Return unique exact candidate refs with finite scores and typed SearchSignal
  values: backend identity, positive rank and finite raw score. Signals must bind
  to declared coverage identities. Ranked preserves these signals. At most 64
  backends/signals are supported. Core rejects duplicate final refs instead of
  discarding the second backend's evidence.
- Construct reference.Composite with []reference.Backend[Q] containing explicit
  IDs/Search ports and a positive finite RRFConfig.K. Each child has one coverage
  identity matching its ID. Optional positive finite weights bind to IDs, not
  slice positions. RRF deduplicates each backend before distinct ranks, sums
  weight/(K+rank), preserves signals and applies the final candidate bound.
  Raw scores are not summed; backend permutations and ties are deterministic.
  AllowDegraded does not weaken minimum visibility or cancellation. Nested
  composites are outside this reference adapter's contract.

Use RecallProjected for the optional ranked/projected output-budget flow.
Standalone Recall and Project remain available. A nil budget selects every
ranked projection; ProjectionBudget[O,R] supplies a positive uint64 Max, an
output Codec[O] and a versioned OutputPolicy[O,R]. Selection returns identities
and one valid omission per unselected projection, never replacement content.
Selection and measurement receive detached values. Final canonical checks
cover selected and omitted refs before any successful body is delivered.

Measure the complete final ProjectedRecallResult body, including provenance,
coverage, progress and omissions. BudgetUsage is an out-of-band receipt and is
excluded from JSON; measure any host envelope that includes it separately.
Zero cost is ErrInvalid; reported cost above Max is ErrBudget without integer
wrapping. Unit and Exact belong to the host policy. Estimated units do not
promise final bytes or model-specific tokens. reference.JSONPacking measures
exact json.Marshal body bytes, reports individually oversized projections
(or rejects them with RejectOversized), and rejects an unfit metadata-only body.
The offline examples/retrieval command demonstrates this representation.

Neither the candidate count nor the output budget controls a remote backend's
internal CPU/network/billing. Production sparse/dense integrations implement
Search[Q]; tokenizer, model-specific cost, relevance and query types remain
consumer-owned. No embedding, vendor SDK or prompt builder is required by core.

## Persisted envelopes and maintenance

Executable JSON Schema 2020-12 contracts are in schemas/*-v4.schema.json.
Runtime additionally checks digests, source identity, scope, intervals, lineage,
retention, transitions and epoch fences. Passing shape validation is not host
acceptance. Core remains independent of the schema validator, which
only tests and the offline `cmd/memy-migrate` command link.

State transitions contain only the exact decision revision reference. Sensitive
Basis is stored once on that decision's revision and is removed by its Forget.
Schema identity assertions require the documented custom `memy-identifier`
format (see design); schema_test and the converter register it on the validator.

Store uses bounded Scan pages with authenticated scope/prefix/generation cursors.
SQLite metadata now persists cursor authentication and scope generations; old
databases are rejected before serving callbacks. A cursor never owns a live
transaction and cannot be transplanted into a fresh/imported database.

Sweep now accepts SweepRequest with a required operation identity, Limit and
MaxBytes. Each result describes one bounded invocation. The host repeats that
identity until Complete, handling pending/failed managed sinks. The maintenance
fence makes Engine payload unavailable in that scope until the durable pass
finishes; reopen preserves it. Use a new identity for another pass.


## Quality protocol break

The internal offline protocol now loads only `testdata/quality-v2.json` with
`memy-quality-corpus/v2` identity; reports use `memy-quality/v2`. Replace the old
tea-only protocol manifest and `Trial.Accepted`/count-based report readers.
There is no v1 compatibility mode. The retained `testdata/consolidation-v1.json`
is a domain fixture for separate consolidation tests, not a supported quality
manifest. These harness changes do not change persisted storage schema 4.

Read candidate, host_review, effective, canonical, rendered and execution stages
separately, then use the final verdict. Bad candidate quality may accompany a
passing expected-rejection protocol. Permissive host acceptance deliberately
exposes false memory as data and cannot be presented as successful semantic
protection. A known mandatory violation fails; adapter/checker errors and missing
checkpoints remain unknown. Never interpret unavailable measurements as zero.

The quality command saves safe evidence before returning 0 (all mandatory gates
pass), 1 (known mandatory failure) or 2 (unknown/invalid execution or report
failure). Raw payload/query/provider error text is omitted. Exact process status
is easiest to observe using a compiled binary; `go run` wraps nonzero exits.
`-probe` selects isolated evaluator mutation reports through the same aggregator.

The manifest pins scenario/port identities, candidate/recall/context and
consolidation budgets, meaningful seed and repeats. The Go fixtures own payload,
query, source and comparison types. The offline quality-integration example
replaces typed extractor/search and optional grader ports without changing the
checkpoint oracles. Model SDKs, answer rubrics and external evaluation remain
consumer-owned. See quality.md for the current command and report interpretation.

## Current remediation identities

See [remediation contracts](remediation-contracts.md) for the normative implemented upgrade
contract, approved before source changes. Stock json/v2 is implemented and rejects mismatched json/v1
records, projection/v2 requires host cache invalidation, and cursor v2 explicitly
rejects old continuations. Persisted schema stays v4. Import old codec data only
through fresh host review and the normal lifecycle; no silent relabeling or reader
fallback. Sweep callers must consume confirmed partial results alongside errors.
Implementation decisions and verification scope are recorded in
[remediation decisions](remediation-decisions.md) and the
[final remediation report](reviews/remediation-final.md).

Consolidation request digests now bind the actual stock codec identity json/v2.
An old consolidation operation ID with a json/v1-bound digest returns ErrConflict
on a new request; no silent replay reinterpretation occurs. Recover the old
receipt/state offline before issuing a newly reviewed operation identity. Old
proposal/canonical content still requires the explicit import described above.

Cursor v2 now uses the bounded binary representation specified in remediation
contracts, maximum 5563 bytes. An authenticated binding mismatch (scope, prefix,
After or Plan) is ErrStaleCursor, as is changed generation/old format within the
new bound. Oversized input is ErrInvalid before authentication, including oversized
old cursors. Restart old scans or continue durable maintenance jobs through their
fresh scans; schema 4 and the existing database secrets/generations are unchanged.

Projection identity uses projection/v2 with the entire effective Record snapshot,
consumer codec identities and authority/read/projector bindings. Invalidate all
old host cache keys on upgrade; cached output never replaces current canonical
checks. State changes during projection or packing return ErrStaleInput without
output or implicit callback retries. Unchanged RecordedAsOf snapshots remain
stable through later current-state transitions. Persisted schema remains 4.

Sweep now returns confirmed partial progress alongside late errors. Consume both
result and error: earlier committed proposal counts, charged BudgetCharged and pending
purge receipts remain available. A rolled-back or unknown transaction contributes
no confirmed delta; retry the same OperationID to recover durable state. Complete
is false on interruption. This does not promise exactly-once aggregate counters
after a lost response, or change the persisted pass schema.

A purge receipt may be complete even while Sweep.Complete is false: the purge
acknowledgements committed before a later final authority/cancellation error.
On continuation failure, BudgetCharged includes confirmed callback acknowledgement steps;
on success it retains the conservative supplied callback budget charge.


## API and storage contract cleanup

Replace SweepResult.Work with BudgetCharged; no compatibility field is retained.
It reports charged allowance, not actual backend work. MaxBytes remains the bound
on one scanned page; ProjectionBudget.Max independently bounds delivered output.
This response-field rename leaves durable job identities and schema 4 unchanged.
Inspect ErrMaintenance before ErrRevoked: active purge/sweep gates satisfy both,
while retired identities do not have the maintenance discriminator. Continue the
original pass/purge operation; no timer or retry may bypass its exclusion fence.
Existing SQLite files must retain all required data tables, columns, primary keys,
schema row and cursor secret. Missing state is ErrSchema and needs reviewed restore,
not silent bootstrap. Only a genuinely empty file bootstraps; secondary indexes
can be repaired after table validation. Close prevents future callback entry; hosts
must drain their operations before shutdown rather than assume forced cancellation.

## Explicit score presence and projected evidence

Replace numeric scores with `ScoreOf(value)` for a finite observed/computed score.
Use `Score{}` for absence; a present numeric zero is `ScoreOf(0)`. `Value` with
`Present=false` must be zero. JSON now contains `{present,value}`; update decoders
and fixtures. Candidate/Ranked scores describe host ranking; only SearchSignal
carries native evidence. Rank-only search must not populate native score from a
rank or fusion value. A native rank may exceed the returned candidate count.

```go
// Before: a numeric zero ambiguously meant absence or an observed zero.
// Candidate{Score: 0, Signals: []SearchSignal{{Backend: "search", Rank: 1, Score: 0}}}
// After: explicit observed ranking zero with absent native score.
candidate := Candidate{
    RecordID: "record", Revision: 1, Score: ScoreOf(0),
    Signals: []SearchSignal{{Backend: "search", Rank: 1, Score: Score{}}},
}
_ = candidate
```

Read `projection.Retrieval` for ranking score/explanation/native signals returned
by RecallProjected. It is nil for Project. Include it in your serialized body and
budgets; payload-only context materialization must explicitly retain the complete
canonical envelope/evidence in a typed sidecar or host serialization.

Persistent copies require a registered Sink, structural scoped deletion handles,
full exact lineage, and synchronous writes inside WithDerivedWrite with a fence
captured before projection. Use the [host checkpoint example](../examples/managed-projections)
and [contract](managed-projections.md); do not mistake temporary memory for durable
acceptance or call the canonical store recursively from a gate callback. Revalidate
restored checkpoints before serving, invalidate stale dependencies, and schedule
pending purge retries until every registered sink acknowledges durable deletion.
The canonical persisted envelopes do not change in this migration.

## SQLite driver matrix on schema 3

Run `make test-integration MODULES=tools` with Go 1.27.5, CGO enabled and a C
compiler. Use the bundled SQLite engine without vec1 on one host with local
storage. The fixture uses the published memy v0.4.2 root in a disposable copy.
It does not use the schema of the working tree. Each row runs in a new process
against the same temporary database.

| Step | go-sqlite3 | Expected SQLite | Read version | Committed CAS version |
| --- | --- | --- | --- | --- |
| 1 | v1.14.52 | 3.53.4 | absent | 1 |
| 2 | v1.14.55 | 3.55.0 | 1 | 2 |
| 3 | v1.14.52 | 3.53.4 | 2 | 3 |

Check the actual engine version, WAL, synchronous FULL, secure_delete=1,
schema 3 and integrity_check=ok separately on the write and read pools.
The last row tests a driver rollback only. It does not establish compatibility
across storage formats. Never downgrade the schema or truncate a rejected file.

### Disaster recovery on the same schema

1. Fence writers, readers and background jobs on every handle. Drain outstanding
   operations and reconcile ambiguous commits. Keep the current revocation log
   independently durable. Keep it fenced through cutover or catch up under a
   final barrier. Quiesce dependent stores at the same application boundary.
2. With the source still open, use SQLite Online Backup API to a fresh local
   file. Copying only the main file can lose committed WAL frames. Check both
   completion and Finish, close the backup connections and then close the source
   handles. Preserve the original database and sidecars together.
3. Restore the snapshot into a new sibling database with serving disabled.
   Verify integrity, schema, application checkpoint and expected committed
   revisions through a private maintenance handle. Re-provision policies and
   source metadata. Replay the complete current revocation log and reconcile
   dependent stores before exposing any read path. Missing, stale or unverified
   logs, failed replay, pending cleanup or validation errors keep serving closed.
4. Discard prior cursors and restart pagination. Switch to the verified database
   only after closing maintenance handles. Retain the original per host policy.
   Never reset an incompatible database. Format conversion needs a separate
   migration on a copy.

Run `make test-integration MODULES=.` for the synthetic WAL recovery test.
The host owns the external log, its freshness guarantee and the serving gate.

## Offline SQLite migration from v3 to v4

The application owner stops reads, writes and background work, drains callbacks,
resolves unknown commit outcomes against receipts and finishes every Sweep and
Forget using the original operation IDs on v0.4.2. Reconcile the authoritative
revocation ledger, including changes after backup. Keep the old executable and
an isolated SQLite Backup API snapshot. Use a complete, closed copy with no
pending WAL. Never run the converter on an active database. Memory is only
suitable for synthetic exports. A custom durable Store owner must provide
equivalent inventory, exclusive access, durable publication and recovery.

A database without any stored scope has nothing to convert and is refused; start
version 0.5.0 with a new file instead.

Authorize the exact snapshot and destination scopes offline. Check the owner,
scope set, codec versions, retention deadlines, outstanding decisions and basis
for each retained fact. Old approvals cannot establish a new purpose. Refuse
cutover if any decision or outcome remains unresolved. Re-enter verified facts
through Remember, Accept and Commit in a separate scope if faithful migration
is impossible. Keep unknown dates unknown.

| v0.4.2 envelope | Action before enabling v4 |
|---|---|
| proposal | Check content digest and proposal_revision history. Reset the current Accepted proposal to Proposed for review, close expired proposals and retain rejected decisions. Preserve historical revisions. |
| acceptance | Check proposal, digest, scope and revision. Replace with a tombstone, never infer purpose. |
| record | Compare head and revision history. Keep original RecordedAt, transitions, lineage and embedded Accepted proposal. Preserve revoked heads. |
| operation | Preserve identity, digest and receipt. Compare each commit ID with its saved receipt offline. Even a request with the same purpose now has a different encoding and returns ErrConflict on that ID. |
| epoch | Preserve the scope fence and timestamp. |
| revocation | Preserve selectors, epoch and reason digest, reconcile against the current ledger. |
| membership | Recompute the forward and reverse bindings and proofs for every retained revision. |
| purge | Require completed canonical work and acknowledged participants. Retain the receipt. |
| purge-active | Reject any live pointer. |
| purge-job | Verify terminal state and receipt before copying. |
| purge-item | Verify retained queue and selection entries against the completed job. |
| purge-evidence | Check scope, job and revision binding and carry the evidence forward. |
| sweep-active | Reject any live pointer. |
| sweep-job | Copy only completed passes. |

Read all rows, including NULL values. In each scope the sum of the per-key
versions must equal its generation. Preserve both on a pure envelope rewrite.
Increment CAS and generation once for each logical change, including approval
removal. Reject overflow. Bootstrap a fresh v4 cursor secret, discard all
previous cursors and restart scans. Never copy derived stores. Rebuild under
fresh fences after verifying authority, retention and the revocation ledger.

Compare the dry run and write reports before changing routing. Reports use
opaque identifiers and counts. Keep the mapping to real operation IDs with
the owner. Check the closed destination independently in a fresh process.
A partial staging directory is never a target. After a crash, keep serving
disabled and retry from the same snapshot in a new destination. Before any
new write, rollback means stopping v4, restoring the v3 application and
consistent v3 copy, then replaying all current revocations before reads.
After any new write, stop service, reconcile the delta and migrate it safely
or repair forward. Never run concurrent owners or downgrade metadata.

### Run the one-time converter

Use a private working directory on a filesystem supporting hard links and
directory sync. The converter accepts standalone v0.4.2 databases with
`json/v2` payload and reference codecs. It holds the inventory in memory.
For other codecs or an unrecognized layout, stop and have the owner reconcile
the data separately. There is no v3 reader in the running engine.

Prepare a private approval file. Replace the example hash with the SHA-256 of
the closed file, set the actual UTC review time and list every scope exactly
once. The destination preserves these identities. The owner attests to the
completed checks above. The file records that decision, it does not authenticate
the owner or obtain external revocations. Restrict access to it and the snapshot.

```json
{
  "owner": "fixture",
  "sha256": "19c9fbada2addffc535676e39b92d4f042ad87998d1b5eea328f2d4860fb7371",
  "reviewed_at": "2026-01-01T00:00:00Z",
  "scopes": [
    {"tenant":"north","namespace":"notes","subject":"person"},
    {"tenant":"south","namespace":"notes","subject":"person"}
  ],
  "stopped": true,
  "commits_resolved": true,
  "revocations_current": true,
  "history_approved": true
}
```

Build from the release root. Keep the converter outside application startup.
Run each command only after the previous one succeeded. Use new paths for
the reports and a nonexistent destination. Shell redirection truncates files.

```sh
umask 077
go build -o "$work/memy-migrate" ./cmd/memy-migrate
cd "$work"
./memy-migrate -source snapshot.db -approval approval.json > check.json
./memy-migrate -source snapshot.db -approval approval.json -out fresh.db > write.json
cmp check.json write.json
```

Omitting `-out` performs the entire inventory and conversion in memory.
Any argument that is not a flag is refused.
A nonzero exit, missing report or difference blocks switching, even if the
file already appeared. Keep abandoned `.memy-stage-*` directories isolated.
Treat their contents like the original data and dispose of them under the
owner's retention policy after recovery.

In approval order the report gives the scope hash, target generation, total
rows including tombstones, hashes of the excluded acceptance keys, a map from
commit ID hashes to saved receipt hashes and an inventory checksum. Individual
hashes are SHA-256 over canonical JSON encoded by memy.JSONCodec. For each
ordered key the inventory hashes the UTF-8 line `key/version/hash(value)\n`
with decimal CAS and JSON byte-slice encoding (null for tombstones).
These hashes can be linked to known IDs. Keep reports private. The two-scope
synthetic rehearsal produced 58 rows per scope, generation 93 → 103, five
excluded approvals and four preserved receipts each. Check outstanding
deadlines again before reads. If the snapshot or review changes, repeat the
approval and dry run. Never reuse an old commit ID to apply a new decision.

The offline check requires one creating operation per proposal revision and
one receipt per committed revision, including deleted revisions. Deleted
membership keys must pair in both directions. Selection by source requires
retained evidence for each matching revision. The scope clock bounds commits
and withdrawals. A decision must point to a prior revision and match the
recorded transition in both directions. An incomplete history blocks import.

Forget can remove one side of such a relation. A surviving record may then name
a forgotten revision in `related` or in a transition, or keep the snapshot of a
proposal that was erased with another record. The converter accepts this only
when the missing value is a tombstone, the transition precedes the withdrawal
and the embedded snapshot matches its own digest. A missing row, a forgotten
`lineage` input or a forgotten duplicate blocks import.

Epochs and recorded times must advance together. Content selected by a completed
Forget may exist only after a reintroduction. An erased proposal needs a matching
withdrawal or a Sweep, and an erased or committed record needs its approval key.
CAS values must fit the writes that produced the visible state, and content
stored after a cleanup or a Sweep, or erased before it, does not explain them.
The version of a Sweep must also match the revision at which its scan stopped. Every
reintroduction must follow a withdrawal that it could lift, so a ledger row is
empty only when its latest withdrawal was lifted. New work may depend only on
revisions that were current and active at that time, and a commit may not
supersede or dispute its own inputs. An erased revision must come from a
proposal revision that was current in the same epoch. Links to erased revisions
must still agree with each other and with the withdrawal that erased them. All
revisions of a proposal share one creation time. The cleanup queue and its proofs
must match a replay of the withdrawal over the erased links. A Sweep closes the
scope, so nothing else may fall between its withdrawals, which follow the order
of record keys. A proposal may not depend on its own result, and a record may
not depend on itself through its inputs. An erased revision must still fit
between its inputs, the revisions around it and everything that survivors say
about it. Every write moves the clock of its scope by at least one nanosecond. A
Sweep must have made at least one step for every call of a cleanup that it
started. No record or proposal may have more than 10000 direct and
indirect inputs. Rows of an erased record do not tell which revision of an input
it used, so the converter tries the possible ones, up to 100 for each record or
proposal. Each record has one revision there, and all of them must have been active
at the same time. The possible revisions of all unclear inputs in a scope must
also fit together. This search makes at most 1000 attempts, and fewer in a
scope with thousands of erased revisions or hundreds of unclear inputs. The
answer for one file is always the same.

A Sweep names its own withdrawals by a digest and gives them a fixed reason. The
converter treats a withdrawal with that name and that reason as part of the
Sweep. A host could copy both into its own Forget. The converter may refuse such
a file. A later withdrawal of the same record replaces the stored reason. Then
either origin is accepted. The converter tries all combinations for up to five
such withdrawals and may refuse a file with more of them.

These rules compare rows with each other. A scope with at most 16 erased rows
(record revisions, proposal revisions and Sweeps together) must also have one
order of writes that explains all of its rows at once. The converter searches for
it and stops after 100000 states. It also skips a scope with more than 32
withdrawn sources, scopes or subjects that were later allowed again, with one of
them allowed again 255 times or more, with 255 or more state changes of an
erased record, or with an erased proposal that more than 8 cleanups marked. A
larger scope, or a search that stops early, passes on the rules above alone.
There an edit may fit every rule although no single history of writes could
produce it. For example, a scope may have too many unclear inputs to try all
their revisions together, or several writes may share too few nanoseconds.

The file does not retain every write, so some edits look exactly like another
valid history. The converter accepts every such edit and cannot report it. The
usual ones are:

- a higher `purge` CAS, also produced by repeated participant callbacks, and a
  higher `sweep_job` CAS of a Sweep that started a withdrawal or could have met
  an unfinished Forget;
- a `purge_job` CAS within the range of another request limit;
- a `proposal` CAS with one more rejection for a superseded or erased revision,
  or a lower `acceptance` CAS with that rejection in its place;
- a higher `acceptance` CAS with one approval more and one rejection less, as if
  the owner had approved again under another policy version;
- a missing or an added empty `acceptance` key of a revised or erased proposal
  that no surviving commit used, as if that revision had been rejected instead of
  approved, or approved instead of rejected. The key also disappears from, or
  appears among, the excluded approvals in the report;
- a missing cleanup marker of an erased proposal that a Sweep could have erased
  instead, or that another marker still explains;
- a missing erased proposal, together with its operation, when another erased
  proposal could have produced the same records;
- another CAS of an erased `record` revision and its head when an erased revision
  of another record may or may not have changed its state;
- another `sweep_job` CAS or scan position that fits a different place of that
  Sweep among the stored epochs;
- a scope clock moved further by a later Sweep, or a recorded time moved between
  its neighbouring events;
- another epoch of an uncommitted proposal, or other `related` references of an
  append decision, when the new value was also possible at that time;
- an extra lineage link of an erased record that a `duplicate` decision could
  have added;
- another `root` in a cleanup proof of a revision with more than three sources
  or three lineage inputs, or with an input whose ID is no longer stored. Only
  hashes of these inputs remain, without their order;
- another value that the host or caller chose and that nothing else repeats:
  request digests, reason digests of a direct Forget, actors, participant names,
  policy versions except the one shared by an approval and its commits,
  deadlines, or proposal content whose digest was recalculated in every copy.
  Creation times and deadlines come from the host clock, which may be set back,
  so they are not compared with commit times, with each other, or with the
  current date.

Rely on the approved SHA-256 of a trusted backup for these cases and compare
the excluded approvals with the owner's own list.
