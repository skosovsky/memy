---
id: 0006
title: "Исправить десять нарушений контрактов после ревью"
status: done
priority: high
created: 2026-10-06
---

## Зачем

Ревью выявило дефекты выпуска, кодеков, сроков, курсоров, проекций, очистки и отчётов.

## Что сделать

**Статус:** завершено — все 10 этапов приняты двумя независимыми ревьюерами и закоммичены.
**Дата:** 2026-10-06. **Проверенный SHA:** `e12c8fc0d6fc8346e7b67e5a6ecce4c569b932a2`.
**Совместимость:** разрешён полный clear break, удаление legacy и внутренняя реорганизация. Не оставлять молчаливые compatibility fallback.

### Итог

Подтверждены **10 дефектов: 1 P1 и 9 P2**. Один P2 относится к отчётности internal quality harness, а не к runtime memory budget. Отдельно разобраны архитектурные решения, naming, сложность и документация — они не выданы за доказанные runtime-ошибки.

Memy соответствует самостоятельной BYOT-библиотеке lifecycle знаний. Proposal → host acceptance → conditional commit, temporal read, canonical recall и managed revoke/purge принадлежат одной области. Обязательного выхода в harness, product permissions, retrieval engine или eval platform не обнаружено. Новая библиотека для исправления не требуется.

Сильные части: обязательные host ports без permissive defaults; immutable proposal identity и отдельное acceptance; transactional receipts/CAS; durable fences и неизвестный исход commit; metadata-only search с canonical revalidation; bounded purge queue и membership evidence; отсутствие автоматического принятия summary/semantic truth. Убирать эти механизмы только ради числа строк нельзя: многие прямо обеспечивают гарантии удаления и идемпотентности.

Семь субагентов проверили lifecycle/consolidation, forget/purge/sweep, storage, recall/projection, security/codecs, architecture/docs/release и quality/conformance. Основные repro повторены интегрирующим ревьюером. Source fixes, реальные релизы и внешние LLM calls в scope не входили.

### Проверки и пределы выводов

Штатный `make validate` завершился с exit code 0: проверка gofmt, `go vet ./...`, golangci-lint (0 issues), свежий `go test -v -race -count=1 -timeout=30m ./...` и все четыре executable examples — lifecycle, quality, retrieval, quality-integration. Root race suite прошёл за 762.387 s. Это baseline-проверки: они не покрывали все найденные ниже дефекты. Отдельный regression probe F05 намеренно завершается FAIL; остальные diagnostic probes подтверждают ошибочное поведение своими assertions. Исходники и HEAD после проверок не изменились.

Toolchain: Go 1.27.1 darwin/arm64, CGO включён, golangci-lint 2.14.0. Один Go-модуль; SQLite и JSON Schema зависимости в go.mod не означают imports из root runtime: root/reference memory используют stdlib. Probes SQLite выполнялись на временных локальных файлах. Release — только новые local Git repositories с local bare origins. Полный production quality benchmark, remote backends, Linux run, длительный fuzz и forensic erasure не проверялись.

`Материалы и команды` содержат семь исходных отчётов, логи и постоянные копии воспроизведений. Raw reports сохраняют первоначальную классификацию/временные пути; окончательная дедупликация и scope — здесь. Все номера строк относятся к указанному SHA. Исторические acceptance проценты не являются доказательством текущего состояния.

### Подтверждённые дефекты

#### F01 — P1: release включает посторонний untracked-файл и публикует unrelated tags

**Код:** `scripts/release.sh:31`, tracked-only precheck, `git add .` около 93, `push --tags` около 114.

Чистый tracked checkout с посторонним untracked `private-untracked.txt` проходит preflight. Файл оказывается в release commit/tag; локальный `scratch-local` тоже отправляется в remote. Фактический script воспроизвёл это на synthetic data/local bare origin. GitHub не использовался. Риск — непреднамеренная публикация локальных данных при обычном релизе.

**Исправить:** точный allowlist release-owned files и exact refspec создаваемых tags; исключить чужие untracked независимо от tracked cleanliness. Предпочтительно disposable checkout вместе с F02; обязательно сохранить исходные HEAD/index/worktree. Для одного модуля не нужен общий release framework и ненужная перезапись go.mod.

**AAA:** committed fixture + untracked marker + unrelated tag → release → marker отсутствует в опубликованном tree, unrelated tag отсутствует remote, целевой tag верен. Проверить clean happy path. При multi-ref publication явно выбрать atomic semantics либо отказ, не обещать транзакцию обычного push.

#### F02 — P2: failed release оставляет detached HEAD и неопубликованный tag

**Код:** `scripts/release.sh:78`, tag 103, push 114, branch restore 118.

Rejecting local pre-receive hook даёт exit1, пустой branch name и оставшийся local v0.0.1; remote tags пусты. `set -e` пропускает restore. Повторный запуск считает следующую версию от неопубликованного tag и стартует detached.

**Исправить:** isolate checkout или гарантированная cleanup/recovery на всех выходах; определить detached-start policy, сообщать local-prepared/published/unknown состояние. Не удалять refs вслепую при неизвестном исходе публикации.

**AAA:** отказ push, failure до tag, supported initial-ref matrix; исходный checkout сохранён, refs имеют явный recovery status, retry не перескакивает версию и не публикует чужое. Реальный release для теста не нужен.

#### F03 — P2: JSONCodec меняет точное число в полном lifecycle

**Код:** `codec.go:45`, payload decode `engine.go:212`, codec contract `conformance/ports.go:13`.

Для P=map[string]any с json.Number("9007199254740993") initial Encode сохраняет число, но второй decoder без UseNumber превращает его в float64. Remember→Accept→Commit→Get успешен и выдаёт `9007199254740992`. Пользователь может видеть значение, отличное от точных bytes принятого digest. Custom malicious codec не нужен.

**Исправить:** сохранить generic numeric representation через UseNumber, документировать json.Number-domain. Typed int64/float64 следуют явному типу хоста. Никакого float64 compatibility fallback. Не обещать восстановление произвольного dynamic Go numeric type: обещать сохранение принятого numeric value/bytes согласно canonical contract.

**AAA:** boundary integers, nested arrays/maps, decimal/exponent json.Number в payload и source reference; codec roundtrip и полный lifecycle сохраняют точность/digest. Добавить соответствующий CodecSuite/fuzz fixture: RawMessage-only fuzz не проверяет generic number decode.

#### F04 — P2: strict JSONCodec молча исправляет malformed Unicode

**Код:** `codec.go:30`, 39–47; strict wire protection отдельно в `identity.go:107`.

Decode байтов `22 ff 22` и JSON string с непарным `\ud800` возвращает U+FFFD с nil error. Encode Go string с byte ff даёт те же bytes, что корректный literal U+FFFD. Stock codec заявляет strict decode и reject malformed data, но данные меняются до digest/storage. **Persisted service envelopes уже защищены strictWireText**; обход Scope/authority не заявляется.

**Исправить контракт:** admitted JSON strings должны иметь valid Unicode scalars. Проверять malformed Unicode до normalization/replacement. На Encode учесть strings/map keys/custom raw JSON; на Decode можно переиспользовать пригодную Unicode-проверку, сохранив BYOT. Не применять metadataStringsValid ко всему доменному объекту: у неё другая семантика. Если выбирается permissive codec, это должен быть отдельно названный явный контракт, а не обещание strict.

**AAA:** invalid UTF-8, string key, unpaired surrogate RawMessage отклоняются до создания proposal/ledger; настоящий U+FFFD, emoji и корректная surrogate pair сохраняются. Проверить Encode/Decode отдельно и lifecycle boundary.

#### F05 — P2: ExactDedup наследует expiry от посторонних групп

**Код:** `consolidation.go:488`, expiry cap 499–503; правильный group lineage 407–411.

Дубликаты a/b живут 24h, несвязанный уникальный c — 1h. ExactDedup всех трёх возвращает один proposal с lineage a/b, но expiry=1h. Narrow lineage сохранён, expiry вычисляется по всем request inputs. Это преждевременное исчезновение derived result, не удаление originals и не disclosure.

**Исправить:** expiry по фактической группе/lineage ExactDedup, сохраняя более ранний explicit output deadline. Domain/Semantic modes по текущему контракту имеют all-input lineage — их bound не менять молча.

**AAA:** несколько duplicate groups с разными deadlines, unrelated finite record при unlimited группе, earlier output expiry; после принятия result читается после deadline постороннего c и до собственной границы. Existing domain/semantic all-input tests сохранены. Repro с expected +24h сейчас падает, показывая +1h.

#### F06 — P2: stores выдают cursor, который сами не принимают

**Код:** `internal/kv/cursor.go:14`, Resume 42–44, Next 80–93.

Valid Scope с тремя identifiers по 1024 символа `<`, два valid keys по 4096 bytes, Limit=1. Memory и SQLite возвращают первую страницу с cursor **36166 bytes**, Complete=false; следующая страница без mutations даёт ErrInvalid из-за maxCursorBytes=32768. Nested escaping и base64 расширяют допустимый вход больше decoder limit.

**Исправить:** общий доказуемый encoded bound по допустимому input domain либо компактный fixed-size binding digest с необходимыми raw last bytes. Нельзя успешно выдавать неисполнимую continuation. Простое увеличение magic limit без worst-case/property проверки недостаточно. Opaque cursor format можно изменить с явным stale rejection.

**AAA:** обе stores, максимальные scope/key/prefix/after/plan, escaped identifiers и binary keys; пройти всё только возвращёнными cursors, ровно один раз в порядке. Каждый issued cursor принимается при неизменном binding и укладывается в bound. Forged/oversized external cursor, changed plan/scope/generation по-прежнему отвергаются.

#### F07 — P2: projection output не соответствует возвращённому state

**Код:** `recall.go:282`, finishProjection 289–332; общий путь `projected_recall.go:241`.

Projector читает Active при IncludeConflicts=true. Во время callback законный commit меняет состояние той же exact revision на Conflicted. Final read разрешён, поэтому Project возвращает nil error, Output="active", State="conflicted". Content revision не является версией всей mutable metadata. Repro делает commit из callback, воспроизводя допустимый interleaving без data race.

**Исправить:** сравнить effective projection input snapshot, включая mutable state, с revalidated snapshot до выдачи. При изменении — ErrStaleInput без output; никаких скрытых повторных model/projector calls. Для historical RecordedAsOf сравнивать effective historical input, а не только текущий head.

**AAA:** blocked callback + separate conflict commit → ErrStaleInput; Project, RecallProjected без budget и с JSONPacking. Historical read до конфликта остаётся допустимым, если его effective state не менялся.

#### F08 — P2: CacheKey одинаков для разных projections после state transition

**Код:** `recall.go:300`.

Один детерминированный projector выдаёт state. Project до/после lawful conflict при неизменных scope/ref/projector/read options возвращает разные output/state, но одинаковый CacheKey. В key есть revision/epoch/policy, отсутствует effective state. Это самостоятельная identity-ошибка даже без concurrent callback.

**Исправить:** key должен включать identity всех доступных projector изменяемых canonical inputs либо отдельную версию effective snapshot. Не переносить cache storage в core. Синхронизировать публичное описание key и invalidation.

**AAA:** Active→Conflicted даёт различные keys; неизменённый snapshot с тем же projector — одинаковые; неизменный historical as-of стабилен. Это не разрешение обходить canonical authority проверки через host cache.

#### F09 — P2: Sweep теряет в ответе уже committed progress

**Код:** `sweep.go:80`, шаги 98–176, mutation результата 455–472.

Один Sweep делает несколько коротких transactions. Первый expired draft удалён, retention следующего падает. Ответ — нулевой SweepResult + error, хотя первый commit уже произошёл. Retry того же OperationID удаляет второй и возвращает ExpiredProposals=1; сумма доставленных ответов 1 при двух удалённых draft. Это ошибка progress reporting, не false-complete и не потеря canonical payload сверх запрошенной очистки.

**Исправить:** per-transaction result delta, merge только после успешного Update. На поздней ошибке вернуть ранее confirmed committed aggregate. Простое `return result, err` неверно: sweepStep меняет result до commit, rollback тогда выдаст несуществующий progress. Unknown outcome текущей страницы отражать честно; не обещать exactly-once metrics при потере ответа.

**AAA:** failed second retention + retry → aggregate=2; rollback после изменения delta не попадает в результат; cancellation между страницами и ранее накопленный pending sink receipt. Memory и SQLite/reopen. Сохранять false Complete на interruption.

#### F10 — P2: quality report обещает ContextBytes для сценариев, которые его не применяют

**Код:** `internal/quality/procedure.go:619`, budget только retrieval 758–765, nil в cross-scope 1558 и poisoning 1749; `docs/quality.md:32`.

Corpus ContextBytes=1; cross-scope/guarded poison/permissive poison/abstention procedure cases могут завершиться Final=pass. Repro cross-scope body=1246 bytes, одна projection, budget receipt отсутствует. Общий manifest budget и rendered-stage описание обещают проверку полного JSON context, но эти cases передают nil budget. Не утверждается, что весь corpus при 1 byte проходит; другие cases могут упасть.

**Исправить:** применять cap ко всем фактически delivered bodies либо ввести явную per-scenario applicability/effective cap и не заявлять неподтверждённый bound. Внутренние промежуточные наблюдения могут быть unbounded, если отделены от delivered context. Это internal harness/report defect, **не доказательство ошибки core ProjectionBudget**.

**AAA:** cap меньше полного body/metadata для каждого emitting case; ordinary и integration runners не дают pass по неподтверждённому budget assertion. Not-applicable/unbounded явно отражены в machine-readable report и docs. Positive cap проверяется против фактических bytes.

### Отдельные решения по архитектуре, naming и сложности

Статусы ниже не дополнительные bugs. По каждой строке записать итог: сохранить/изменить/измерить и обоснование. Полные code refs и tradeoffs — в профильных отчётах evidence.

| ID | Решение | Действие |
|---|---|---|
| D01 | Remember означает propose | Уточнить onboarding или clear-break `Propose`; не добавлять auto acceptance ради имени. |
| D02 | Replay proposal content vs mutable proposal state | Явно различить immutable result операции и текущий accepted/rejected state. Отдельный view type только если снижает путаницу. |
| D03 | ExactDedup сохраняет originals | Уточнить имя/proposal semantics; не добавлять автоматическое удаление originals. |
| D04 | Exact equality и ObservedAt | Документировать encoded payload+Interval+scope и выбор первого ObservedAt. Не выдумывать min/max aggregation без доменного требования. |
| D05 | Empty consolidation → ErrMissingEvidence | Рассмотреть NoChanges/empty-success для нормального отсутствия duplicates; изменить replay и tests вместе. Пустой provider output не объявлять автоматически достаточным evidence. |
| D06 | Consolidate переиспользует Extract pipeline/ledger | Документировать существующие Read + Consolidate + Propose permissions и общий operation-ID namespace. При необходимости отделить ledger operation kind; новая permission сама по себе не нужна. |
| D07 | Domain/Semantic all-input lineage | Сохранить conservative dependency. Subset lineage только через отдельный проверяемый контракт; F05 относится к уже узкому ExactDedup. |
| D08 | Отсутствующие provider Sources → union inputs | Сохранить как provenance completion, не factual proof summary. Host acceptance обязательна. |
| D09 | Lineage зависит от active current head | Сохранить и объяснить: historical revision сама по себе недостаточна; summary не может безопасно supersede свой ancestor по текущему контракту. |
| D10 | Content-free commit replay | Сохранить recovery receipt без повторной mutation; receipt не обещает, что record сейчас читается. |
| D11 | Reject затем Revise | Сохранить: Reject отменяет review текущей proposal revision, не означает durable record revoke. |
| D12 | Mandatory authority/sources/retention/clock/codecs | Сохранить explicit ports; никакого allow-all/no-evidence fallback. Sinks и Reintroduction отдельно описать как optional. |
| D13 | Identity/reconciliation у host | Сохранить explicit Append/Duplicate/Supersede/Conflict, не выводить истину/identity из embedding. |
| D14 | Scoped purge/sweep fence снижает availability | Сохранить safety, дать operational continuation guide. Нельзя снимать fence по TTL при недоступном sink. Selective online GC — отдельный redesign с доказательствами. |
| D15 | ErrRevoked означает и maintenance gate | Развести machine-readable transient maintenance и permanent revocation либо дать явный discriminant; это влияет на host retry/cache policy. |
| D16 | WithDerivedWrite держит fence на callback | Сохранить exclusion; bounded callback, no reentry, дорогая подготовка до fence. Не имитировать hard cancellation detached goroutine. |
| D17 | Sweep Work — charged, не actual work | Переименовать BudgetCharged либо считать фактическую работу; не смешивать лимит и observability metric. |
| D18 | completedPurges scan всей истории | Проверить необходимость scanAll в Reintroduce; при нагрузке bounded outstanding index/counter. Редкая admin операция не равна нарушению bounded Sweep. |
| D19 | Любой expired historical revision отзывает record | Сохранить явно заявленный conservative retention; record IDs retired forever. Новая политика требует privacy contract и migration. |
| D20 | MaxBytes — per scanned page | Переименовать MaxPageBytes/показать два бюджета. Это не полный response/callback batch limit по текущему контракту. |
| D21 | Sweep продолжает active Forget | Сохранить recovery, дать executable пример и объяснить исходный purge ID vs sweep pass. Авторизация exact scope обязательна. |
| D22 | Receipts/queues/tombstones/fence files растут | Сохранить idempotency/fencing; документировать lifetime metadata cost. Не вводить cleanup timer, удаляющий live locks/identity fences. |
| D23 | CanonicalComplete vs PurgeComplete | Сохранить; нужна таблица состояний canonical deletion и sink acknowledgements, чтобы State=RevocationCommitted не читался как отсутствие cleanup. |
| D24 | SQLite bootstrap vs existing schema validation | Разделить создание новой БД и проверку schema3. Missing data tables не восстанавливать молча, если обещается malformed rejection; repair indexes отдельно. Это hardening, не remote exploit. |
| D25 | SQLite busy 25ms/retry5s | Сохранить explicit context-aware contention policy; scope fence wait имеет другой предел. Параметры добавлять по host need, не fallback на memory. |
| D26 | Store.Close semantics | Определить общий minimum barrier/cancellation contract и conformance; не обвинять SQLite в ещё не обещанном barrier. |
| D27 | Memory View сериализует scope | Допустимый reference tradeoff; readers optimization только по workload benchmark. Scope независимы, это не global lock на callbacks. |
| D28 | Persistent AVL tree | Сохранить bounded ordered scans/path-copy rollback. Переход на map+sort вернёт O(scope); naming rotations улучшить локально. |
| D29 | Clone до admission memory Put | Перенести после ctx/key/read-only/CAS checks, ownership не ослаблять. Это resource hygiene, не отдельная data corruption. |
| D30 | Static capabilities | Сохранить: semantics, не health. Никаких paid probes или auto-downgrade. |
| D31 | Binary key domain vs Unicode Scope | Документировать byte limits/non-NUL; не нормализовать keys и не ломать identity. |
| D32 | Metadata-only Search и canonical filtering | Сохранить: backend не поставляет авторитетный payload; ranker выбирает refs, не переписывает record. |
| D33 | RRF в reference | Сохранить optional pure policy. Production search federation/vendor retrieval у ragy/host; не добавлять retries/circuit breakers/network pool. |
| D34 | Composite выбрасывает degraded candidates | Явная status/error/usable matrix. Либо принимать валидные partial candidates, либо честно документировать discard даже при AllowDegraded. Пока не доказанный текстовый контракт-баг. |
| D35 | ScoreRanker «detached» только slice | Уточнить GoDoc shallow copy; Engine сам защищает payload/signals. Не заставлять standalone sort принимать Codec ради deep clone. |
| D36 | JSONPacking O(N²) full marshals | Benchmark 100/1000/10000, reference applicability. Оптимизация обязана совпадать с full final JSON, не суммой payload bytes. |
| D37 | Reference Index собирает все matches под mutex | Сохранить offline designation; MaxCandidates — returned metadata bound, не CPU/heap backend. Top-k production — обязанность adapter. |
| D38 | Composite sequential backend order | Сохранить deterministic identity order; описать cumulative latency/per-backend caps. Parallelism не обязательная фича. |
| D39 | Minimum visibility требует deadline даже если ready | Уточнить reference profile/nonblocking semantics и conformance. Generic instantaneous Search не обязан копировать это ограничение без контракта. |
| D40 | Revalidate omitted refs | Сохранить: omission metadata тоже disclosure, забытый ref делает весь measured delivery stale. |
| D41 | Повторные read/source/retention checks | Измерить стоимость, не удалять разные disclosure/delivery boundaries и не переносить arbitrary callbacks под DB transaction ради экономии. |
| D42 | Temporal unknown/conflict | Сохранить explicit semantics; не считать unknown всегда-valid и latest всегда-truth. |
| D43 | Consumer JSON null и case aliases | Определить semantics `null→zero` и X/x aliases отдельно от strict service wire. Не внедрять metadata schema в BYOT; нет доказанного scope bypass. |
| D44 | Canonical JSON number lexemes | Документировать deterministic representation, не универсальную semantic/RFC equality: 1/1.0/1e0 могут иметь разные identities. |
| D45 | Codec mutation isolation | Усилить docs/CodecSuite: buffer lifetime, fresh decoded maps, concurrency, identity stability. Произвольный host codec не sandbox. |
| D46 | Field ACL unsupported | Сохранить fail-closed nonnil Fields, включая empty slice. Consumer может разделить records; не добавлять IAM/redaction heuristics. |
| D47 | IAM/source linearization | Сохранить rechecks и host leases для cross-system atomic revocation. Distributed IAM transaction не принадлежит core. |
| D48 | Merkle membership proofs | Сохранить при bounded purge/corruption требованиях; заменить только с эквивалентными guarantees/cost. Это consistency evidence, не authentication hostile DB. |
| D49 | Reflection validator по field names | Ограничить closed wire metadata, проверить coverage новых fields; typed/generated validators возможны. Не применять к domain types. |
| D50 | Регулярка RFC3339 компилируется на decode | Малый potential refactor package-level regexp после profile, не correctness issue. |
| D51 | Backup restore требует актуальных revocations | Сохранить host responsibility; old backup сам не знает о последующем Forget. Нет magic restore fallback. |
| D52 | GraderVersion при nil Grade | Проверить nil iff version=none; actual executed/not-applicable отдельно. Доверенный inconsistent fixture config не должен приписывать pass не вызванному grader; core не затронут. |
| D53 | Internal quality harness | Сохранить internal consumer fixture, не экспортировать DSL/общий runner и не делать evaly обязательной dependency. Live benchmarking у consumer/evaly. |
| D54 | Огромные procedure/preference/evaluator файлы | Разделить fixtures/oracles/case families, не создавать plugin framework. |
| D55 | RunProcedureCase слабее Run validation | Общие relevant checks, unknown case до seeding/provider; не новая public evaluation API. |
| D56 | Known execution failure агрегируется в unknown | Уточнить report contract: failed invariant vs incomplete execution. Менять вместе с exit codes/tests, не молча. |
| D57 | Malformed metrics → unavailable без diagnostic | Missing optional допустим; invalid measured value должен оставлять safe diagnostic/unknown. Никакого fabricated zero. |
| D58 | Repeated quality schema definitions | Упростить через $defs при сохранении schema conformance; repetition не runtime bug. |
| D59 | Conformance проверяет scope меняя только Tenant | Добавить независимые Namespace/Subject cases. Текущий pass не universal isolation certification, но конкретная утечка не найдена. |
| D60 | Search conformance visibility | Усилить exact returned revision, upgrade, foreign minimum, stale token. Сама coverage flag не доказывает весь advertised протокол. |
| D61 | CallbackSuite/SinkSuite coverage | Host Verify не заменяет core semantics; добавить multiple lineage refs/chunks/replay/ack mismatch в sink suite при заявлении этих guarantees. |
| D62 | Trusted manifest os.ReadFile без cap | Не считать network security bug. Read cap только при реальном поддерживаемом untrusted corpus сценарии. |
| D63 | Synthetic repeats не статистика качества | Сохранить explicit scripted limits и unavailable provider cost/footprint; all-pass не production memory efficacy. |
| D64 | reference смешивает fixtures и reusable policy | Разделить гарантии maturity; при росте capability subpackages/testkit, не новые репозитории. |
| D65 | Top-level generic functions вместо методов | Сохранить: методы Go не вводят новые type parameters. OO facade не нужен. |
| D66 | scanAll фактически collectAll | Переименовать/показать total-work complexity; paging сам по себе не bound полной памяти операции. |
| D67 | Zero-field boilerplate от lint | Упростить безопасные места, сохранив явные security states. Не фиксировать «золотой» linter template как неизменную архитектуру. |
| D68 | Release portability/major support | BSD sed требует явного macOS-only профиля либо portable editing. Generic v2+ bump должен учитывать semantic import version; сейчас v0, не заявлять воспроизведённый v2 failure. |
| D69 | Metadata-only packing может не поместиться | Сохранить документированный policy choice; receipt вне body требует отдельного transport accounting. Не объявлять greedy policy оптимальным knapsack. |
| D70 | Retain/Registry/Policy naming | При реорганизации предпочтительны FixedRetention/SourceRegistry/AuthorityPolicy по смыслу. Без compatibility wrappers и дополнительного manager layer ради имён. |

### Документация и Spec-First

- [x] Уточнить Config required/optional: комментарий «все ports обязательны» неверен для Sinks/Reintroduction. Defaults имеют safety meaning, их описать явно.
- [x] Свести current contract по операциям/гарантиям: docs/design.md ещё содержит iteration02 target и task labels после реализации. Historical rollout оставить историей с SHA, не выдавать его за текущий статус.
- [x] docs/maintenance.md говорит об удалённых release targets и двух examples; текущий Makefile имеет release script и четыре examples. Сохранить прошлые факты с датой/SHA, добавить ссылку на актуальное состояние.
- [x] Исторические 85/85 рядом с snapshot/date; новые findings не скрывать старым acceptance процентом. Не переписывать старые audits как новую проверку.
- [x] API operation/error table: propose/read/replay/commit/forget/sweep, ErrUnknownOutcome retry original identity, transient maintenance, revoked, stale cursor, budget, denied/unavailable. Короткий recovery guide с sink outage и sweep takeover.
- [x] Перенести Snapshot/Store описание из release footnote README в storage/API section. Общие platform/CGO/SQLite constraints и ownership/concurrency matrix сделать легко находимыми.
- [x] Обновить codec, projection snapshot/key и sweep partial-progress contracts **до** кода. JSON representation/cursor/state identity changes требуют явного migration/revision решения; никаких silently permissive readers.
- [x] Синхронизировать `feature-specs/memy.md` с реализованным MEM-001…006 и новой задачей; не трактовать старые conditional/MVP формулировки как отмену принятого scope.
- [x] Факты качества разделены по candidate/host acceptance/canonical state/rendered context. Для каждого budget/grader assertion указать executed/effective/not-applicable. Live gains не выводить из synthetic fixtures.

### Границы библиотеки

| В memy | Снаружи |
|---|---|
| Canonical knowledge lifecycle, acceptance binding, revisions, bitemporal predicates | Domain identity/truth, business ontology, host decisions |
| Metadata search port, canonical filtering, exact projection | ragy/vendor retrieval, embedding/index services |
| Proposal consolidation и lineage/retention validation | Semantic model, prompt, принятие качества summary |
| Durable revoke/purge protocol и managed sink port | Scheduler, sink implementation, off-host backups, forensic deletion |
| Context projection port/output-size contract | contexty — сборка prompt/token context; consumer — tokenizer/pricing |
| Internal contract fixtures/quality examples | evaly/consumer — общий eval runner, реальные experiments и rubrics |
| Host authority checking | Auth/IAM, tool permissions, product Ask/Plan/Action, UI/harness |

Реорганизация внутри репозитория разрешена. Не добавлять лишние Repository/Service/Manager wrappers над тем же Store, универсальный state-machine framework, model clients, background scheduler или автоматический truthful-memory resolver.

## Критерии готовности

1. Зафиксировать admitted JSON domain, effective projection identity, cursor bound и partial Sweep contract. Решить break/migration для форматов, если нужны.
2. F01/F02 исправить локально с безопасными release fixtures.
3. F03–F06: codec, dedup retention и cursor continuation; общее boundary/property corpus для adapters.
4. F07–F09: snapshot consistency, cache identity и transactional progress accounting; не ослабить fences и historical reads.
5. F10/D52–D63: честная quality report applicability, затем docs/API cleanup и измеренные оптимизации.

- [x] F01–F10 исправлены; behavioral repro старого SHA сохранены, AAA regression tests проверяют новый контракт. Compile failure нового API на старом SHA не считается доказательством дефекта.
- [x] D01–D70 рассмотрены с явным решением; изменения не расширяют продуктовую область memy.
- [x] CodecSuite покрывает generic numbers/Unicode/ownership; StoreSuite — issued cursor roundtrip на domain boundaries; projection tests — concurrent state и stable historical snapshots.
- [x] Sweep rollback не публикует fake progress, а поздняя ошибка не стирает ранее committed progress. Unknown outcome не выдаётся за known success/failure.
- [x] Quality reports не заявляют неисполненный grader или неприменённый budget; scripted/live граница сохранена.
- [x] `make validate` проходит: format/vet/lint, свежие race tests и четыре examples. SQLite проверки выполняются на локальных temporary DB; schemas/conformance и touched fuzz seeds проходят.
- [x] Release happy/failure paths проверены local-only; exact refs и сохранность пользовательского checkout гарантированы. Реальная публикация не нужна для приёмки.
- [x] Contract/docs/examples/migration согласованы с итоговым кодом. Production quality, OS/FS durability и отсутствие всех гонок не объявляются доказанными одним test run.

### Первичные технические ориентиры

[encoding/json](https://pkg.go.dev/encoding/json#Unmarshal) описывает float64 для interface-valued numbers и replacement malformed Unicode. Более строгий stock Codec обязан обеспечить собственный заявленный контракт; использование стандартного decoder само по себе этого не доказывает. [UseNumber](https://pkg.go.dev/encoding/json#Decoder.UseNumber) сохраняет generic number representation, не произвольные Go dynamic types.

[Git push](https://git-scm.com/docs/git-push) различает exact refspec, --tags и atomic publication. F01 основан также на выполнении конкретного script, а не только рекомендации из документации.


#### Этап 1 — контракты и migration
- [x] Admitted JSON domain: generic numbers, typed fields, Unicode, raw/custom JSON, ownership и числовые lexemes.
- [x] Полный effective projection snapshot, stale без output/retry, historical semantics, общий Project/RecallProjected contract.
- [x] Cache identity связывает все projector inputs и authority/read bindings; явная invalidation.
- [x] Cursor: проверяемый worst-case bound, exact binary binding, обе stores, stale old format без fallback.
- [x] Sweep: delta после подтверждённого commit, rollback/unknown, поздняя ошибка, cancellation, pending receipts и retry identity.
- [x] Явные version/migration решения; актуальные документы ссылаются на target и не объявляют baseline исправленным.
Коммит: e0dd446 — docs: define remediation contracts.
#### Этап 2 — F01/F02 release
- [x] Single-module release не изменяет go.mod; точный allowlist пуст, tag указывает на исходный committed HEAD.
- [x] Только exact tag refspec; unrelated tags/untracked исключены, исходные HEAD/index/worktree/refs сохранены.
- [x] Happy path, rejecting push и retry, failure до tag, attached/detached starts проверены local-only fixtures.
- [x] Версия определяется по опубликованным remote tags; неудачный retry не перескакивает версию.
- [x] Prepared/published/unknown/rejected состояния явные; неизвестный исход сохраняет recovery checkout без слепого удаления refs.
- [x] Явные single-module/major/portability и confirmation contracts; документация и executable checks согласованы.
Коммит: 4454c69 — fix: isolate release publication (локальный unsigned;
#### Этап 3 — F03/F04 codec
- [x] Stock json/v2, explicit rejection json/v1; docs/examples синхронизированы, persisted schema3 не меняется.
- [x] Generic json.Number точность/lexemes сохранены для boundary integers, nested arrays/maps, decimals/exponents в payload/source reference; typed numeric fields по declared type.
- [x] Unicode Encode/Decode: invalid UTF-8 values/keys и unpaired surrogates/RawMessage/custom JSON/Text отклонены; literal U+FFFD/emoji/paired escapes допустимы.
- [x] Полный Remember→Accept→Commit→Get сохраняет canonical payload/reference bytes и digest; invalid Encode не создаёт proposal/operation ledger.
- [x] CodecSuite и generic-number fuzz seeds подтверждают byte fixed point и независимую ownership mutable decode/encode buffers.
- [x] Behavioral repro старого SHA сохранены; targeted fresh race tests, touched fuzz seeds, format/vet/lint проходят; обе независимые приёмки.
Коммит: 319fdfe — fix: preserve exact JSON values.
#### Этап 4 — F05 ExactDedup expiry
- [x] ExactDedup deadline вычисляется по exact revision refs фактической группы, не посторонним request inputs.
- [x] Несколько duplicate groups с разными deadlines, finite unrelated input при unlimited группе и более ранний explicit output deadline покрыты AAA tests.
- [x] Accepted derived result читается после expiry постороннего input и до собственного deadline; originals/lineage semantics сохранены.
- [x] Domain/Semantic conservative all-input lineage и expiry bounds не ослаблены; соответствующие tests проходят.
- [x] Контракт до кода синхронизирован; fresh targeted race, format/vet/lint и baseline behavioral failure подтверждены; обе приёмки.
Коммит: f60f78b — fix: bound dedup expiry by lineage.
#### Этап 5 — F06 cursor bounds
- [x] Cursor v2 fixed binding digest/raw last key, MAC/generation/exact scope-prefix-after-plan сохраняются; worst-case5563 bytes доказан форматом, не magic-limit bump.
- [x] StoreSuite обеих adapters проходит issued-only traversal на escaped max scope, binary/max key, prefix/After/Plan boundaries; ровно один раз по порядку.
- [x] Every issued cursor принимается при unchanged binding; property/unit domain corpus подтверждает bound и изменяемые transport budgets.
- [x] Forged/oversized/malformed external cursors, changed binding/generation, old authenticated format отвергаются явно; oversized priorityErrInvalid документирован.
- [x] Snapshot/store migration/docs согласованы; schema3 неизменна, old behavioral regression compiled FAIL сохранён.
- [x] Fresh race store/conformance, touched tests, format/vet/lint проходят; двойная приёмка.
Коммит: 2649735 — fix: bound authenticated cursors.
#### Этап 6 — F07/F08 effective projection identity
- [x] Full effective Record snapshot identity uses configured BYOT codecs; all exposed mutable/immutable fields covered, detached callback mutation cannot change captured identity.
- [x] Concurrent legal conflict during blocked callback returns ErrStaleInput and zero output without retry for Project/RecallProjected nil budget/JSONPacking, Memory/SQLite.
- [x] Cache domain projection/v2 includes complete effective snapshot plus actor/scope/policy/purpose/projector/epoch/read bindings; Active→Conflicted keys differ, unchanged keys stable.
- [x] RecordedAsOf before later conflict keeps effective historical snapshot/output/key stable; current authority/revocation/retention checks remain enforced.
- [x] Packing final boundary revalidates full captured snapshot for selected AND omitted refs, preserving existing fence and disclosure semantics.
- [x] Docs/migration and compiled old-SHA behavioral repro agree; targeted fresh race, format/vet/lint and both independent acceptances pass.
Коммит: 6a8494d — fix: bind projections to effective snapshots.
#### Этап 7 — F09 transactional partial progress
- [x] Each Sweep Update stages an independent delta, merged only on confirmed success; late errors preserve earlier counts/Work.
- [x] Failed second retention plus same-identity retry reports 1+1 deleted drafts; Memory and SQLite/reopen.
- [x] Rollback after delta mutation, cancellation between pages and unknown commit outcome exclude attempted progress and preserve earlier confirmed progress; Complete=false.
- [x] Committed purge continuation preserves pending receipt on sink cancellation without fabricating acknowledgement; retry finishes cleanup.
- [x] Documentation explains result+error consumption and no exactly-once counters after lost response; schema/identity unchanged.
- [x] Behavioral old-SHA repro, targeted race, format/vet/lint and two independent acceptances pass.
#### Этап 8 — F10/D52–D63 quality applicability и conformance
- [x] All delivered procedure bodies enforce configured ContextBytes; one-byte cap fails every emitting case in ordinary/integration runners; positive caps measured against actual bytes.
- [x] Machine-readable context-budget and configured-grader evidence distinguishes effective/actual/not-applicable; nil Grade iff version=none; RunProcedureCase validates before provider/store setup.
- [x] Known execution invariant failure=fail/exit1; missing/error execution=unknown/exit2; invalid supplied metrics emit safe diagnostic, optional missing remain unavailable.
- [x] Fixture/oracle/case families split without framework/dependency/public evaluation DSL; schemas share $defs and conform to actual reports.
- [x] Tenant/Namespace/Subject isolation, exact visible revision upgrade/foreign/stale minima, multiple refs/chunks/replay/multilineage sink cases; core invalid ack/chunk fixtures stay enforced.
- [x] D52–D63 explicit decisions, synthetic/trusted-file limits docs, old-SHA runtime reproduction, targeted race/format/vet/lint and independent dual acceptance pass.
Коммит: bd1212d — fix: report applied quality boundaries.
#### Этап 9 — D01–D70 explicit decisions и необходимые fixes
- [x] docs/remediation-decisions.md gives explicit final decisions for all D01–D70 with reasoning; no unsupported product expansion or invented reproduced bugs.
- [x] ErrMaintenance discriminates active purge/sweep gates and preserves ErrRevoked matching; retired identity has no maintenance discriminator, Memory/SQLite fixtures.
- [x] SweepResult.BudgetCharged clear API break replaces Work, migration/semantics accurate, MaxBytes per-page and separate output cap explicit; internal collectAll communicates total traversal complexity; Config/ScoreRanker docs accurate.
- [x] SQLite empty-file bootstrap separated from existing schema3 required tables/row/secret/column types/PK validation; missing state not recreated, secondary index repair lawful and tested; Store.Close minimum executable conformance.
- [x] Memory admission-before-clone zero rejected payload allocations and accepted ownership retained; JSONPacking100/1000/10000 benchmark truthful about censoring, no unproved optimization or production cost claim.
- [x] Old-SHA behavioral probes, targeted fresh race/format/vet/lint, durable docs and dual independent acceptance pass.
Коммит: 2a04dc9 — refactor: clarify maintenance contracts.
#### Этап 10 — документация, examples и final DoD
- [x] Config required/optional, operation/error/recovery, ownership/concurrency/platform contracts consistent with source and readily linked from README.
- [x] Current design/migration labels reflect implemented contracts; historical maintenance/audits retain dates/SHA/snapshot and do not hide new findings.
- [x] Snapshot/Store documentation is in README storage section; sink outage plus Sweep takeover executable lifecycle example completes original Forget identity.
- [x] External feature-specs/memy.md synchronized with MEM-001–MEM-006 and current remediation scope; historical conditional analysis preserved.
- [x] Actual quality CLI regenerates report with effective/executed/not-applicable boundaries; synthetic/production limits preserved.
- [x] Durable baseline runtime evidence and D01–D70/cost/recovery links correct; no old-SHA API compilefail counted as defect reproduction.
- [x] Fresh final make validate (format/vet/lint, all-package race-count1, four examples, local release fixtures), schemas/conformance/touched fuzz seeds pass terminally.
- [x] Two independent final fullscope reviews complete: completeness100%, correctnessACCEPT; no open confirmed findings, then local short commit.

## Заметки

Архивная постановка. [Результат 452128d](https://github.com/skosovsky/memy/commit/452128d).
Актуальные команды приведены в [руководстве](../verification.md).
