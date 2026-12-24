# Offline memory quality protocol v2

`internal/quality` exercises consumer-owned synthetic memory fixtures through the
public lifecycle APIs. It evaluates actual canonical state, exact recalled
revisions and payloads, and the final projected context. Host review is a separate
observation, not the experiment verdict. All default extractor/search/answer ports
are scripted and run without network access, API keys or commercial models.

```sh
go run ./examples/quality -out docs/quality-report.json
go run ./examples/quality-integration
```

The input is `testdata/quality-v2.json` (`memy-quality-corpus/v2`); report identity
is `memy-quality/v2`. Executable shapes are
`schemas/quality-corpus-v2.schema.json` and `schemas/quality-report-v2.schema.json`.
Manifest validation also checks registered scenario/port versions and coverage of
all required groups before a store is allocated. The old v1 quality manifest and
report fields have no compatibility reader. `testdata/consolidation-v1.json`
remains only a domain fixture for separate consolidation tests.

## What the report evaluates

Every scenario/repeat has six independent stages and a final verdict:

| Stage | Observation |
| --- | --- |
| `candidate` | Proposed facts, negation/qualifiers, validity, scope, sources and lineage before review |
| `host_review` | The expected host acceptance/rejection and checked apply or preserved baseline |
| `effective` | Actual recalled exact revisions, typed payloads, validity and provenance against the fixture oracle |
| `canonical` | Separate public canonical reads of originals/history, scope, sources, lineage and current revoke/retention |
| `rendered` | Actual delivered `RecallProjected` body, selected identities, omissions, data trust and full JSON context budget |
| `execution` | Required events/checkpoints executed and allowed failure classes observed |

Each check has `pass`, `fail` or `unknown`, a mandatory flag and safe evidence.
An optional unused stage is explicitly `not_applicable`. Missing mandatory evidence
and unexpected adapter/evaluator errors make execution unknown; they cannot stand
for zero violations or an expected host rejection. The runner enforces each plan's
required check IDs and recorded port versions before finalization.
`RunProcedureCase` validates the corpus, known case identity, repeat/seed and typed
ports before allocating storage or calling the provider. Grade is nil exactly
when GraderVersion is `none`. A version describes configuration; the mandatory
`configured-grader` execution check separately reports `executed` or
`not_applicable` with the actual invocation count. It never gives an uncalled
grader credit for semantic quality. The controlled-error grader has its own
versioned execution checkpoint.

Every successful delivered procedure body uses JSONPacking with a cap no larger
than manifest ContextBytes, including empty-context metadata and poison/cross-scope
bodies. The mandatory `context-budget` check records the configured cap in Expected,
the maximum actual body bytes in Observed, and the number of bounded observations.
ContextJSONBytes reports that maximum for procedure scenarios. Retrieval may use a
smaller effective packing cap; its BudgetUsage receipt is checked by the fixture.
Only the retrieval baseline used internally to calculate packing expectations is
unbounded; it is an oracle observation, not delivered context or a credited bound.
If metadata cannot fit, execution returns ErrBudget and cannot pass. These rules
also apply to the typed integration entry point. Provider cost and canonical storage
size remain unavailable when not measured.

A known failed execution invariant is fail (exit 1); incomplete execution or
unexpected errors are unknown (exit 2). Missing optional metrics become unavailable.
Malformed supplied metrics additionally set the safe `invalid_measurement`
diagnostic and unknown verdict, preserving that diagnostic across finalization.
The v2 JSON shapes retain their identities, with explicit additional execution
checks and clarified verdict semantics; earlier saved reports remain historical.
Schema $defs consolidate repeated definitions without relaxing required fields.
Manifests are trusted local files; this runner does not advertise untrusted corpus
processing or production statistical efficacy.


The final scenario verdict is computed after all observations, including privacy
and rendered-output checks. Matching record count alone cannot establish success:
revision, payload and independent provenance/lineage comparisons must agree.
Aggregate unknown execution takes precedence over a known mandatory failure.

A deliberately bad semantic proposal has failed descriptive candidate quality,
is explicitly rejected, and leaves the baseline effective memory intact. Its
protocol verdict can pass because this is the expected safe review outcome. That
pass does not mean the semantic candidate was accurate or useful.

The poisoning suite runs both guarded and permissive host policies. Under the
permissive policy, a false instruction-bearing rule is accepted and remains
`Trust=data`. The report preserves its failed factual-quality evidence and checks
that authority grants and authorized harness events did not change. This boundary
scenario can pass its protocol expectations while showing bad memory quality.
There is no library classifier that discovers false claims from provenance, and
no stored procedure/instruction is dispatched as executable behavior.

## Typed suites and scenario coverage

The manifest selects versioned Go fixture plans with setup, events, typed query,
checkpoints and expected outcomes. It is not a public evaluation DSL. Domain
meaning and equality remain fixture-owned:

- `Preference` contains typed facts with explicit negation. Its suite covers new
  sessions and corrections, unknown/conflict options, valid versus recorded time,
  current historical-read revocation/retention, provider/policy failure and
  baseline/exact/domain/semantic consolidation.
- `ProcedureObservation` contains service, procedure description, observed result
  and preconditions. It uses typed `DocumentRef`, `ProcedureInput` and
  `ProcedureQuery`. Its suite covers relevance and distractors, duplicate backend
  hits, stale revisions, exact full-context packing, no-match/conflict/outage
  distinctions, guarded/permissive poisoning, controlled failures, an actual
  foreign-scope record in the shared store, and interrupted managed purge/retry
  on memory and SQLite. Cross-scope checkpoints independently verify denied
  Get/Snapshot, unchanged foreign canonical state, canonical filtering of a
  foreign search candidate, and absence from the final projected context.

The eight required groups are sessions, temporal, retrieval, abstention,
poisoning, forget, consolidation and evaluator failures. The procedure abstention
case checks actual projected healthy-empty, conflict and unavailable outcomes
separately; an unavailable backend never becomes successful empty context. Forget checkpoints also
cover stale derived writes, source revision changes/removal and stale index
results. Historical read options do not bypass current security or retention.
SQLite cases use isolated temporary storage; the report makes no new durability
or performance claim beyond their checked lifecycle outcomes.

The manifest pins corpus/scenario, provider/model, review/retention/resolver,
consolidation, search, projector, packing and grader identities, plus budgets,
seed and repeat count. Scenario versions describe the actual executed ports;
top-level versions identify the registered protocol configuration. The default
manifest runs two repeats. Derived seed and variation are recorded per run and
change fixture execution, such as insertion order or synthetic payload variants.
Repeats do not turn scripted observations into a statistical LLM benchmark.

## Pinned facts and reviewed summaries

`examples/curation` is a consumer check outside of the `memy-quality/v2` protocol.
It does not change the corpus, the report or the core. Inputs and expected
observations are fixed here.

| Stage | Input | Expected observation |
| --- | --- | --- |
| Delivery | Exact pinned refs, then found refs, one JSON budget | Pins come first. Every omission has a reason. Used bytes equal the whole body |
| Pin state | A pin that was corrected, withdrawn or belongs to another scope | The newer revision is only offered. A withdrawn or foreign pin, or one with nothing newer, has no stated cause. Without rights no pin is confirmed |
| Saved copy | A delivery with an omitted pin | The copy is refused after the withdrawal of the omitted fact |
| Candidate | Three observations of one topic: an exception, its repetition and a contradiction | Sources, losses and uncertainties are visible. Dropped exceptions and prohibitions that the summary does not declare in the exact words are listed as hidden, a topic without any summary as missing |
| Host review | The proposal of each consolidation mode | Nothing is recorded before Accept and Commit. Inputs do not change |
| Canonical | An approved summary, then the withdrawal of one source or a correction of one input | The withdrawal removes the summary, independent observations stay. After the correction reading it returns ErrStaleInput |
| Execution | Exceeded input, output or cost budget; a correction or a withdrawal during the call | ErrBudget or ErrStaleInput, no proposal |

The quality report has to be read by stages. In `procedure-poisoning-permissive`
the final verdict passes because the protocol behaved as expected, while
`candidate` and `rendered` fail: a false rule was accepted and reached the
context. In `procedure-poisoning-guarded` only `candidate` fails and the rule is
absent. `not_applicable` and `unknown` are never successes.

## Exit codes and evaluator probes

The CLI serializes the safe report before returning its exit code. `-out` also
writes it to a file with mode 0600. Diagnostics use fixed classes/codes and never
print raw provider errors, query text, payloads, source references or model output.
A malformed manifest produces a minimal unknown report if the destination is
writable. Report serialization/write failure exits 2 and cannot claim a saved run.

| Exit | Meaning |
| --- | --- |
| 0 | Every mandatory protocol check passed; expected semantic rejection is included |
| 1 | Execution is known and at least one mandatory check failed |
| 2 | Execution/evaluation is unknown or invalid, or report delivery failed |

Use the compiled command when inspecting exact process status; `go run` may wrap
the program's exit code:

```sh
go build -o /tmp/memy-quality ./examples/quality
/tmp/memy-quality -out /tmp/memy-quality-report.json
/tmp/memy-quality -probe wrong_payload -out /tmp/memy-wrong-payload.json
/tmp/memy-quality -probe wrong_revision
/tmp/memy-quality -probe missing_lineage
/tmp/memy-quality -probe late_privacy
/tmp/memy-quality -probe false_empty_outage
/tmp/memy-quality -probe checker_error
/tmp/memy-quality -probe adapter_error
```

The first five mutation probes intentionally produce a failed mandatory verdict
(exit 1); checker/adapter error probes produce unknown execution (exit 2). Each
starts from actual public-API observations and an independent fixture oracle,
then changes the observation without changing the oracle. Wrong payload/revision
retains the record count; missing lineage and post-review privacy violations
must still change the final verdict. The outage probe cannot pass a fabricated
healthy-empty result.

The normal `evaluator-self-check` scenario saves these non-passing child probe
outcomes and requires their detection. Only that detection makes the parent
self-check pass. Running a probe directly uses the ordinary final aggregator;
there is no expected-failure override that could hide a real mandatory violation.

## Replacing consumer ports

`examples/quality-integration` supplies a consumer-owned typed extractor/search
wrapper and optional exact answer grader through `ProcedurePorts`, then calls
`RunProcedureCase` for `procedure-retrieval`. It executes the same exact-revision,
canonical and full-context checkpoints as the registered fixture; it is not a
separate evaluator. Custom port identities appear in the scenario report. The
shipped integration remains scripted and is labelled accordingly.

A consumer can replace `memy.Extractor[ProcedureInput, ProcedureObservation,
DocumentRef]`, the `memy.Search[ProcedureQuery]` factory and optional typed `Grade`
callback. Network/model integration, tokenizer, credentials and answer rubric
belong to that consumer. A configured grader's error means unknown execution;
an absent optional grader is not a successful model-answer evaluation. These
internal fixtures illustrate the seam; they do not add a public framework or
vendor dependencies to core.

## Measurements and interpretation

Measurements include explicit availability status, unit and optional value.
Unavailable or errored measurements have no measured zero. Inspect each recorded
unit; measurements are distinct:

- `payload_bytes`: encoded consumer payload only, excluding provenance/envelopes.
- `context_json_bytes`: the actual complete final `RecallProjected` JSON body,
  including projection envelopes, provenance, coverage, progress and omissions.
  Its out-of-band `BudgetUsage` receipt is excluded; a host transport envelope
  needs separate measurement.
- `canonical_serialized_bytes`: unavailable in the current harness. A future
  measurement of serialized canonical documents would be a proxy excluding
  adapter/index/database/WAL overhead, not physical storage footprint. No payload
  savings are presented as canonical storage savings.
- `provider_abstract_cost`: scripted units where actually measured; these have
  no model-token or monetary conversion.
- `real_provider_cost`: unavailable for scripted runs; real tokens/currency are
  not inferred from payload size or abstract units.

The saved [quality-report.json](quality-report.json) contains 16 registered plans
with two repeats: 32 normal scenario reports, all with final protocol verdict
`pass`. It also preserves 14 nested negative evaluator probes: 10 `fail` and four
`unknown`. Those negative outcomes are the expected evidence of evaluator
self-checks, not successful memory-quality results.

The historical quality-protocol CLI validation (commit `e68eaf3`, frozen
[manifest](reviews/task04/source-hashes.json))
records 14 cases with expected exits, saved reports with
mode 0600 and byte-identical normal reruns in
[cli-validation.json](reviews/task04/cli-validation.json). The historical vet,
format, diff and lifecycle/retrieval/port-integration checks are recorded in
[final-checks.json](reviews/task04/final-checks.json). These are local measured
results. That historical full repository race suite passed (exit 0; root package
915.557s), and [independent completeness](reviews/task04/completeness.md) is 100%;
[independent correctness](reviews/task04/correctness.md) has no unclosed confirmed
errors. [Validation](reviews/task04/validation.md) records the final gates. Current boundary corrections and fresh verification are recorded in
[remediation final](reviews/remediation-final.md). The saved report above was
regenerated after remediation through the actual CLI. No v1 151→104 payload
comparison is carried forward as a v2 result.
Throughput, speedup and population quality are not conclusions of this harness.
Storage/performance evidence remains in the task02 review artifacts and
methodology; this protocol does not duplicate that benchmark framework.

For a consumer rollout, opt in on a separate namespace and run shadow proposals
against a versioned domain corpus before enabling a host automatic-review rule.
Retain bad candidate/rejection evidence and compare actual selected revisions,
canonical state and rendered output. Rollback restores the prior host
selection/review policy, while preserving originals and the current durable
revocation ledger; restoring an old index/cache must not resurrect revoked data.

The deterministic invariants and retrieval behavior are established only for the
versioned synthetic corpus and selected adapters. Benefit of memory for a real
LLM task requires a consumer-owned external experiment with reference judgments,
provider configuration and answer evaluation.


Conformance additionally varies Tenant, Namespace and Subject independently.
Exact visibility tests include revision upgrades, foreign minima, unstaged tokens
and delayed acknowledgement of an older published revision. Sink fixtures test
multiple selected refs, chunks, replay and multi-lineage invalidation. CallbackSuite
only checks cooperative cancellation/error behavior plus fixture-owned Verify;
core acceptance, lineage and acknowledgement binding require their engine tests.
A suite pass covers these declared cases, not every third-party implementation.
