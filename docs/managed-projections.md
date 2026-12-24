# Managed projection contract

## Retrieval scores and evidence

`Score` is a detached value `{present: bool, value: number}`. The zero Go value
is absent (`present=false,value=0`). `ScoreOf(x)` records an observed or computed
finite value, including zero and negative values. `Validate` rejects NaN,
infinity, and a nonzero value marked absent. Native backend evidence lives only
in `SearchSignal`; candidate/ranked scores are host ranking results. A rank-only
adapter must leave native score absent. Fusion never infers native score from
candidate score. RRF computes a present aggregate score from deduplicated ordinal
positions; a supplied native rank is preserved separately. Missing signal metadata
in an ordered child means positional rank and absent native score, not an observed
numeric score. Native rank is positive and need not fit a truncated candidate count.

`ScoreRanker` orders present scores descending, then absent scores, with exact
record/revision tie-break. Rankers may replace ranking score/explanation and select
only canonical eligible references; they cannot replace native signals or payload.

`Projection.Retrieval` is optional `RetrievalEvidence{score, explanation, signals}`.
`RecallProjected` stamps it from the selected canonical ranked item; the containing
projection binds it to scope/record/revision. `Project` has no search evidence and
leaves it nil. Output policies receive detached evidence and select identities
only. Packing measures the entire serialized result, including retrieval evidence,
provenance and omission metadata. Revalidation covers omitted identities too.

## Complete JSON copies

A stored result depends on every revision that it selects or omits:
`Omissions[].Ref` reveals that the record exists. Revisions named only inside the
evidence of a projection, in `Reconciliation.Related` and `Provenance.Lineage`,
are not separate dependencies. The copy follows the record that names them: if
forgetting an ancestor also removes that record, as it does for a derived one, the
copy is deleted; if the record stays, so does the copy. Package `envelope` derives
that list, so the host does not walk the result by hand.

`envelope.PrepareJSON(scope, result, maxBytes)` returns `Copy{Data, Lineage}`.

- `Data` is the exact `json.Marshal(result)` body, the same bytes that
  `reference.JSONPacking` measures. It keeps provenance, retrieval evidence,
  coverage and progress. `BudgetUsage` stays outside.
- `Lineage` holds each record and revision pair once, in body order: projections,
  then omissions. Both fields are independent of the input.
- A result without any revision has nothing that could revoke it and is refused.
  A result of omissions alone is allowed.
- A result that belongs to another scope, contradicts itself, exceeds the limit or
  cannot be read back is refused before anything is stored.
- A result recalled with `IncludeConflicts` can be prepared, but a conflicted record
  is not an eligible dependency: `WithDerivedWrite` returns `ErrStaleInput` and
  nothing is stored.
- Pass the result of `RecallProjected` unchanged. An edit that keeps the result
  consistent, such as a replaced omission or a changed output, is not detected, and
  the copy then depends on the revisions that the edited result names.

`envelope.ValidateJSON(scope, lineage, data, maxBytes)` checks a loaded copy and
returns the typed result. Keep the original bytes for delivery. Never encode the
typed value again to restore them.

- The size limit applies before decoding.
- The envelope must be exactly what `PrepareJSON` writes. Unknown, missing,
  repeated or differently spelled fields, spaces and trailing data are refused.
- Projection scope, state, trust, evidence, coverage, omission reasons and the
  progress totals must be consistent.
- `lineage` must equal the set of revisions in the body, in any order and without
  repeats. A revision cannot be both selected and omitted.

| Problem | Error |
|---|---|
| Invalid scope or limit in the call, or an unsuitable result to prepare | `ErrInvalid` |
| A projection of another scope | `ErrScopeViolation` |
| Body over the limit | `ErrBudget` |
| Damaged body, or lineage that does not match it | `ErrSchema` |

Each refusal matches only one of these errors. Its cause is kept as text.

Scope and limit come from the authenticated host, never from the copy. Omissions
carry no scope of their own. If two scopes use the same record IDs, the bytes of
an omission-only copy cannot tell them apart, so the artifact key must bind the
scope. These checks are structural. They do not prove who wrote the bytes. The
host still owns authentication, the permitted purpose, the projector version and
the meaning of `O` and the source reference. Inside those types the body must hold
the same JSON value that the decoded value encodes to. Unknown, repeated, missing
and differently spelled fields are refused. Another key order or string escape
inside `O` has the same value and may be accepted or refused; only the bytes from
`PrepareJSON` are guaranteed to pass. Go fields that the type itself leaves out of
JSON are not stored. A type that does not survive this round trip cannot be
stored.

`checkpoint.ReadValidated` takes a decoder that the host chooses in advance from
its own contract. It never tries another decoder after a failure.

- `host.Session` stores the JSON body itself, so its decoder is `ValidateJSON`.
- The consumer test stores a contexty `ConversationCodec` snapshot with that JSON
  inside an artifact of the optional
  [contexty bridge](../integration/consumer/README.md). Its decoder reads the outer
  snapshot from the same bytes, then checks the inner JSON against the artifact
  references and the lineage in the checkpoint key. The core does not import contexty.

The order is: load, detach, check the key, decode, `Fence`, final canonical gate.
The decoder gets its own copy of the bytes. A copy is withheld and deleted by its
exact key if its stored links do not match that key, if the decoder reports the
bytes as damaged, too large or from another scope (`ErrSchema`, `ErrBudget`,
`ErrScopeViolation`), or if its dependencies are no longer eligible. The host
rebuilds it from a fresh recall. A failed deletion is reported along with the
original error. If another writer repairs the copy with `Put` before that
deletion, the repaired copy is deleted too.

Any other failure withholds the copy but keeps it, because it says nothing about
the copy: any other error of the decoder, a canceled call, rights that are
missing, changed or impossible to check, pending maintenance of the scope, a
closed store. If an unrelated revocation completes between `Fence` and the final
gate, the gate runs again in the new epoch. After three attempts in total the read
fails and the copy stays.

The engine joins its verdict with the cause. The copy is deleted only if every
cause is `ErrStaleInput`, `ErrRevoked`, `ErrNotFound` or `ErrSourceUnavailable`. A
source resolver should therefore report a missing or changed source with one of
these, and an outage with any other error.

The example store treats a wrong link or write epoch as damage. Its remote service
reports the same `ErrSchema`, and `ErrBudget` for a copy that does not fit its
reply. Every reply with status 200, including a refusal, repeats the key of the
request: the key of the copy, or the operation ID of a purge. A refusal keeps its
class: `ErrInvalid`, `ErrStaleInput`, `ErrConflict`, `ErrNotFound`,
`ErrScopeViolation`, `ErrSchema` or `ErrBudget`. A storage failure inside the
service gives `ErrUnknownOutcome`. A request without a key is refused with
`ErrInvalid` before it is sent. A reply with status 200 that is too long,
unreadable or lacks this key does not come from the service. It gives only
`ErrUnknownOutcome`, whatever error it names, and a loaded copy is kept. Any other
status or a broken connection gives `ErrUnknownOutcome` with `ErrUnavailable`,
even for a wrong token or a malformed request: a gateway can answer the same way
after the service has committed. Redirects are not followed, so the copy and the
token go only to the configured address. Update the client and the service
together. The content of a reply is trusted, so use a protected channel.

Storing the same bytes again restores handle, links and epoch. `Put` and `Forget`
delete every copy of the scope whose write epoch is impossible, which reads the
epoch of each copy in that scope. If the bytes themselves are damaged, `Put`
returns `ErrConflict` until a read or a revocation deletes the copy.

`Forget` finds a copy by its links, so a copy that lost a link in a damaged file
is deleted only when it is read. It is never delivered. The epoch of the whole
scope is not repaired. If it is damaged, `Put` may refuse until the host starts a
new checkpoint file; the canonical gate still protects every read.

A copy written before this contract can lack the links to omitted revisions, and
`Forget` cannot find it by them. Start with a new checkpoint file and delete the
old one. If the file must stay in use, call `Invalidate` for each old key before
rebuilding. Do not use a scope-wide `Forget` for this: it also revokes the
canonical records. The canonical format does not change.

Preparation encodes the body and reads it back once. Each load decodes it again
and encodes the value to compare. Both costs grow with the body, which `maxBytes`
bounds. Copies are also invalidated more often, even if the text of an omitted
record was never included. Revoking it closes the copy at once, and the sink
deletes it during cleanup. Replacing it with a new revision makes the next read
refuse and delete the copy.

## Host persistence and recovery

Ephemeral context is rebuilt from fresh recall. Persistent context requires an
explicit registered `Sink`, durable deletion handles, full reverse lineage and a
host-owned storage protocol. The runnable managed-projections example uses SQLite
for canonical data and a separate SQLite checkpoint database. Its backend contract
is local transactional durability; it does not claim replicated or distributed
storage. An optional HTTP transport integration tests the same durable backend
across a process boundary: acknowledgements are emitted only after commit and
retries reconcile unknown transport outcomes. That guarantee does not extend to
other backends, HA, backups or forensic erasure.

Host authenticates scope independently of query/payload. Artifact identities use
structural scope plus deletion handle and exact lineage. A multi-input checkpoint
stores every dependency; revocation of any input deletes every dependent copy.
[`envelope`](#complete-json-copies) supplies the full list for a JSON body.
Payload, lineage and handles commit in one checkpoint transaction. `Fence` precedes
projection preparation; `WithDerivedWrite` synchronously validates the exact
references and completes persistence while canonical scope revocation is excluded.
The callback must obey context and must not call the same canonical store recursively.
Callback failure can follow an external commit: reconcile; never assume rollback.

Before serving a checkpoint, load and detach all metadata/bytes, prove that the
declared lineage is the one in the bytes, then perform a fresh eligibility
check for all exact lineage. Do not call the canonical store from inside the write
callback. There is no storage or network I/O after the final canonical gate.
Recheck at delivery using the engine gate; checkpoint bytes are not an
independent authority. Every failure of this check withholds the checkpoint. It is
also deleted if a dependency is known to be missing, stale, revoked or expired. An
outage, lost rights or a canceled call keep it. [Complete JSON copies](#complete-json-copies)
lists the exact errors. The host may recompile with fresh recall.
Already delivered answers cannot be recalled. Restoring old canonical storage
requires the current revocation ledger before serving any content.

`Forget` commits revocation before invoking sinks. Each `PurgeBatch` binds a
scope, selector, selected records, operation ID, epoch and chunk. Scope and
subject selectors address the exact scope. Record and source selectors address
the listed records and their dependent artifacts. Each receiver applies the
batch only to matching artifacts written at an epoch strictly smaller than the
batch epoch. A later chunk of the same epoch still needs to be applied. The
SQLite checkpoint also deletes copies of the scope whose write epoch is damaged.

The reference index and projection sink accept the `EpochFence` captured before
reading canonical inputs. The index stores it on staged and visible candidates.
`Acknowledge` takes the same fence and the exact visibility token. An outdated
fence returns `ErrStaleInput`. If the revision is neither staged nor visible
at the requested epoch, a current fence returns `ErrNotFound`. After a scoped
revocation, an unaffected pending revision can be staged again and published
with a fresh fence after `WithDerivedWrite` revalidates it. Projection handles
are scoped. Fence epoch zero is valid for initial writes.

The receiver updates the greatest observed epoch of the scope with the write
or deletion under the same lock or in the same transaction. An older write
returns `ErrStaleInput`. Artifacts without a known write epoch must be withheld
from reads and rebuilt from canonical inputs under a fresh fence. Adapters that
permit a delayed Add to recreate a retired ID must place the epoch check at
the point where Add becomes visible.

`PurgeAck` identifies the applied batch by sink, operation ID, epoch and chunk.
For a durable receiver, the epoch barrier and deletions commit before it returns
the acknowledgement. Queue acceptance alone leaves cleanup pending. Reconcile
lost replies by repeating the same batch and treating out-of-order delivery
according to the epoch and chunk rules. The reference adapters apply these
rules in memory. SQLite checkpoint persists the barrier across reopen. A
validated rewrite of the same key and bytes advances the stored write epoch
in the same transaction. If a legacy checkpoint file cannot supply write
epochs, disable its delivery and rebuild into a fresh file from approved
canonical revisions.

The runnable `Example_autonomousDelivery` in
[`examples/managed-projections/autonomous_test.go`](../examples/managed-projections/autonomous_test.go)
keeps the provider upsert behind the receiver's check. The provider key
includes exact scope, record ID, revision and write epoch. Search publishes
only candidates registered in the adapter's visibility index. An old queued
Add reaches the receiver after Purge and is rejected before it touches the
provider. A legacy row stays outside the visibility index until it is removed
and rebuilt from an independently approved revision under a fresh fence.

## Verification and publication

Core conformance runs offline without importing consumer dependencies.
The [artifact profiles](verification.md#artifact-profiles) check both the
local candidate and published modules with `GOWORK=off` and no replacements.
The release publishes the root module, `integration/consumer` and `tools`
at the same version. Each backend needs its own integration tests to
establish its purge guarantees.

## Remote checkpoint example backend

`checkpoint.Remote` and `checkpoint.Handler` implement the explicitly selected
HTTP/SQLite host backend. The service credential authorizes privileged adapter
access, not a tenant: the caller must supply authenticated scope and use canonical
engine gates. Use TLS and credential management outside loopback fixtures. JSON
requests and responses are bounded; late effects and transport failures have
unknown outcomes, reconciled through deterministic handles and idempotent purge.
Write and purge requests carry an explicit epoch. A write may use zero in the
initial generation. A purge also carries a positive epoch and chunk number.
The transport uses the strict JSON codec to preserve identifier text. A
malformed string is rejected before it reaches the receiver's storage logic.
Both `Open` and the remote client validate the sink name before use.
`Remote.Purge` returns a zero acknowledgement on error, even if the response
also contains matching identifiers.

`TestE2ERemoteDurablePurgeUnknownReplyRestartAndFence` launches a separate OS process
with a real TCP listener and durable SQLite file. It tests post-commit reply loss,
process termination/restart, persistent deletion, exact retry acknowledgement,
late write rejection, cancellation and cross-tenant isolation. This is a real
network participant test of this backend. It does not certify unrelated production
backends, replicated storage, HA or global distributed transactions. Production
adoption of another backend requires its own integration suite.
