# memy

Go-библиотека для lifecycle знаний: typed proposal → отдельное host acceptance →
conditional canonical commit → scoped recall → durable revoke и managed purge.

Payload, source reference, extraction input, query, projection output и
authenticated authority — типы потребителя. Core содержит небольшие envelopes,
ports и lifecycle; работает без сети, API keys и соседних библиотек.
Знание остаётся данными. Запись о разрешении платежа не выдаёт разрешение tool,
а запись о процедуре не меняет исполняемый prompt.

## Запуск

Используйте Go 1.27.5. Для `store/sqlite`, `cmd/memy-migrate` и примеров, кроме
`domain`, `history` и `retrieval`, нужны CGO и компилятор C. Ядро и адаптер в памяти
работают без CGO. Версия драйвера `github.com/mattn/go-sqlite3 v1.14.55`.

Карта репозитория и задачи находятся в [docs/README.md](docs/README.md).
Начните с [AGENTS.md](AGENTS.md). В Git-клоне с Bash, Make, Git,
Python 3.9+ и Go выполните из корня

```sh
make setup
make run
make check
```

В чистом Debian 12 вместо первого шага запустите `bash scripts/setup.sh` с правами
на установку пакетов. Скрипт рассчитан на amd64 и arm64. Make видит
установленные инструменты в `.tools/bin`. Для прямых команд Go выполните
`export PATH="$PWD/.tools/bin:$PATH"`. Настройки описаны в [.env.example](.env.example).

GitHub CI отключён. Перед отправкой проверьте коммит через
[`make act`](docs/verification.md#local-ci). Для отдельных прогонов используйте

```sh
make test
make test-integration
make test-e2e
```

Команда `make test` запускает обычные тесты с race. Цели `test-integration`, `test-e2e` и `test-live` выбирают тесты по тегу сборки и префиксу имени. Для каждого пакета действует таймаут 45 минут. Внешние сценарии запускайте только в разрешённой тестовой среде.
`make fix` запускает go fix, форматирование и автоматические lint fixes.
Все команды используют GOWORK=off. См. [verification](docs/verification.md).

Offline quality protocol v2 проверяет два typed domain: preferences и знания о
процедурах/наблюдаемых результатах. Candidate, host review, фактические revisions,
canonical state и полный JSON-контекст оцениваются отдельно; итог вычисляется
после всех проверок. [Контракт, exit codes и mutation probes](docs/quality.md):
`go run ./examples/quality -out docs/quality-report.json`.
`go run ./examples/quality-integration` заменяет consumer ports и выполняет те же
checkpoints. Оба примера scripted; результат не является LLM benchmark.

Examples компилируются при `make test`; запускать их можно штатным `go run`.
`go run ./examples/lifecycle` запускает lifecycle.
Lifecycle выполняет полный offline сценарий на временном SQLite-файле:
extraction, acceptance одного proposal, commit, corrected revision, close/reopen,
canonical read в новой сессии, search visibility, typed projection и forget
со сбоем одного sink и восстановлением через bounded Sweep. Данные и файл удаляются после примера.
Никаких credentials не нужно.

`go run ./examples/domain` показывает версии предметных типов, импорт со сменой
единиц и две политики исправления. SQLite и сеть не нужны. См. [описание](examples/domain/README.md).

Эти примеры работают без сети и моделей:

- [examples/extraction](examples/extraction/README.md) — извлечение только из новых событий;
- [examples/history](examples/history/README.md) — дата действия, дата записи и история исправлений;
- [examples/curation](examples/curation/README.md) — закрепление фактов и проверка сводки.

`go run ./examples/retrieval` запускает отдельный offline пример: два backend
с разными ranks и масштабами scores, RRF, stale candidate, partial failure и
точный бюджет JSON-выдачи. Query — структура потребителя. Пример проверяет
контракт и размер выдачи, а не качество production retrieval.

## Типы и ports

```go
type Preference struct {
    Key   string `json:"key"`
    Value string `json:"value"`
}
type SourceRef struct { URI string `json:"uri"` }
type AuthenticatedUser struct { ID string }

// Engine[Preference, SourceRef, AuthenticatedUser] принимает эти типы напрямую.
// Authority[AuthenticatedUser] проверяет права host identity.
// Sources[SourceRef] проверяет source identity/revision и typed reference.
// Extractor[string, Preference, SourceRef] создаёт предложения, не commits.
```

Рабочая сборка находится в [examples/lifecycle](examples/lifecycle/main.go).
Все host ports задаются явно через `memy.Config`: transactional store, authority,
source validation, clock, retention и versioned payload/reference codecs.
Короткая сборка всех портов есть в [example_test.go](example_test.go), полный пример
с типами сотрудника и заявки — в [examples/domain](examples/domain/README.md).
Опциональный список `Sinks` определяет managed deletion boundary. Опциональный `Reintroduction` разрешает
host-controlled повторный ввод после scope/source tombstone; по умолчанию
tombstones сохраняются бессрочно. Retired record IDs не переиспользуются.

`reference` содержит offline policy grants, source registry, clock, deterministic
index с manual acknowledgement, summary/cache sink, typed extractor/merge/
projection scripts, RRF composition и JSON packing. Это reference adapters,
не vendor integrations.

Смысл данных задаёт приложение. Эти решения библиотека за него не принимает:

| Где | Что решить | Если ошибиться |
|---|---|---|
| `Codec` | Дать каждому смыслу payload и ссылки собственную `Version`. Менять её при смене единиц или значения поля | У штатного `JSONCodec` одна версия `json/v2` на все типы. 15 минут прочитаются как 15 часов без ошибки |
| `Resolver` | Сопоставить бизнес-ключ с текущими записями и выбрать политику исправления | Ядро не ищет дубликаты и не выбирает более новое утверждение само |
| `CommitTarget` | Прежний `RecordID` с `Expected` или новый ID с `Expected: 0` | История живёт и отзывается целиком по `RecordID`. Исправление под прежним ID исчезнет вместе с источником первой ревизии |
| `Reconciliation.Related` | Указать точные ревизии, которые заменяет или оспаривает решение | Для `Append`, `Supersede` и `Conflict` это не зависимость: отзыв ревизии из `Related` не удаляет новую запись. Только `Duplicate` добавляет `Related` в `Lineage` |
| `Suggestion.Lineage` | Указать ревизии, из которых получен факт | Без неё производный факт переживёт отзыв исходного. Одну и ту же ревизию нельзя одновременно заменить и взять во входы: `Commit` вернёт `ErrStaleInput` для нового `RecordID` и `ErrInvalid` для прежнего |

## Retrieval и бюджет выдачи

Каждый вызов `Recall` задаёт `SearchOptions.MaxCandidates` от 1 до 10 000
и отдельный `RecallOptions.Limit` для выбранных результатов. Search adapter
объявляет `BoundedCandidates`, возвращает не больше запрошенного количества
и отмечает намеренное усечение через `CandidatesTruncated`. Oversized result
отклоняется с `ErrBudget` до декодирования canonical records. Этот bound
ограничивает возвращённые metadata и работу core; внутренние расходы backend
определяет host.

`Coverage` описывает availability и index visibility; `ready` не обещает
полноту релевантных знаний. `MinimumSatisfied` относится к exact visibility
token. `RecallProgress` отдельно считает candidates, canonical filtering,
ranking omissions и truncation. Поле `RecallResult.Complete` удалено.

Candidate содержит отдельный optional ranking `Score` и typed `SearchSignal`:
backend identity, native rank и optional native score. `Score{}` означает отсутствие;
`ScoreOf(0)` — наблюдавшийся ноль. `reference.Composite[Q]` принимает именованные `Backend[Q]` и явный
`RRFConfig{K: 60}`; положительные weights привязаны к identity. RRF использует
rank, удаляет дубликаты внутри backend и сохраняет каждый независимый сигнал.
Отсутствующий native score не выводится из ranking score. Native ranks сохраняются,
RRF использует отдельные ordinal positions. Порядок backend не влияет на fusion; ties разрешаются по ID и revision.
Таблица расчёта и решения о диагностике и поиске по связям — в [examples/retrieval](examples/retrieval/README.md).
Каждый child возвращает одну coverage identity, совпадающую с его именем;
nested composites этот reference adapter не поддерживает. `AllowDegraded`
разрешает partial failure, но не ослабляет minimum visibility. Если все backend
недоступны, возвращается `ErrUnavailable`.

`RecallProjected` соединяет Search → canonical checks → Ranker → exact-revision
Projector → optional output policy → final canonical checks. Для бюджетирования
host передаёт `ProjectionBudget[O,R]`: положительный `Max`, output `Codec[O]`
и versioned `OutputPolicy[O,R]`. Policy выбирает только разрешённые exact refs
и объясняет каждый пропуск (`budget` или `oversized`); изменить canonical payload,
provenance или trust через selection нельзя. Изменение source, authority,
expiry или revoke во время callback отклоняет всю выдачу, включая metadata
пропущенных projections.

Policy измеряет полный финальный `ProjectedRecallResult`: output, provenance,
projection envelopes, coverage, progress и omissions. `BudgetUsage` — отдельный
receipt, исключённый из JSON через `json:"-"`; transport envelope с receipt
требует своего измерения. `reference.JSONPacking[O,R]` считает точные bytes
`json.Marshal(result)` и сохраняет ranked order. `RejectOversized` выбирает
ошибку вместо omission для слишком большой projection. Если финальный body
или metadata-only body не помещается, результат — `ErrBudget`. Host policy
может использовать estimated units; `Exact=false` не обещает точный размер
байтов или model-specific tokens. Tokenizer и модель стоимости принадлежат host.

Готовые адаптеры для ragy и contexty лежат в отдельном модуле
`integration/consumer`. Пакеты подключаются независимо, ядро их не импортирует.
См. [README модуля](integration/consumer/README.md).

## Гарантии

- `store/memory`: atomic transactions и CAS внутри процесса, без durability.
- `store/sqlite`: real transactions, WAL/FULL, CAS, content-free durable receipts.
  Оба adapter проходят общую [StoreSuite](conformance/store.go).
  Для остальных ports поставляются reusable [conformance suites](conformance/ports.go):
  Search, Sink, Codec, Authority, Sources, Clock и typed callbacks. Примеры
  consumer-owned fixtures исполняются в [reference tests](reference/conformance_test.go).
- Повтор operation ID с тем же input восстанавливает результат; другой input
  конфликтует. `ErrUnknownOutcome` требует повторить исходную operation identity.
- Proposal и acceptance хранятся отдельно от canonical records. Digest, source
  revisions, scope epoch и host policy проверяются перед commit.
- `Get` читает canonical state. `Recall` ищет IDs/revisions и перечитывает их
  канонически перед выдачей. Search acknowledgement — отдельная гарантия.
- Valid-time и recorded-time — разные predicates. Unknown valid-time не
  означает «всегда». Перекрывающиеся активные revisions требуют resolution.
- Forget сначала фиксирует revoke и закрывает reads, затем очищает sinks.
  Pending receipt означает незавершённую очистку; retry не создаёт revisions.
- Late jobs используют epoch fences. Managed derived writes выполняются через
  `WithDerivedWrite`, который исключает гонку с durable revoke.
- Consolidation opt-in: exact dedup, typed domain merge, semantic provider.
  Outputs проходят обычные acceptance/commit; автоматического применения нет.

## Границы

Host отвечает за authentication, provisioning, scheduler, backup restore и
deployment. Field-restricted profiles в v4 отклоняются как unsupported;
потребитель может разделить запись. Это предотвращает использование private
поля при создании публичного summary.

Purge гарантирует логическое удаление из canonical API и зарегистрированных
sinks. Уже доставленные ответы, unmanaged backups, filesystem snapshots и
forensic disk erasure не входят в receipt. Перед обслуживанием восстановленной
canonical базы host должен восстановить актуальный revocation ledger.
Direct store/index access является privileged adapter API и не обходит
authority для безопасного использования через engine.

Внешние IAM/source/provider решения не участвуют в распределённой транзакции:
их порт должен давать valid decision/lease на момент проверки. Произвольные
внешние эффекты не получают exactly-once гарантию.

## Storage и восстановление операций

`Snapshot` возвращает одну `SnapshotPage`: host задаёт `SnapshotOptions.Read`,
`Limit` и `MaxBytes`, затем явно продолжает `Cursor` до `Complete`. Бюджет
ограничивает просмотренные revisions, включая не прошедшие read predicates.
Изменение данных или read policy отклоняет продолжение; старый cursor не
означает полный актуальный обход.

Store использует `Scan` вместо `List`. `View` даёт consistent read,
`FencedView` исключает изменения в точном scope до завершения callback.
SQLite fencing работает между процессами на поддерживаемых локальных Unix
файловых системах; directory `.memy-fences` сохраняется, пока база используется.
Текущий persisted формат — schema 4; переход описан в [migration](docs/migration.md).

Ошибки, ownership и поддерживаемые платформы — в
[API recovery guide](docs/api-recovery.md).

Контракт описан в [design](docs/design.md), версии и импорт — в
[migration](docs/migration.md). Полные wire-контракты лежат в [schemas](schemas/).
Фиксированный scope и evidence matrix — в [acceptance](docs/acceptance.md).
Реализован полный lifecycle знаний. Историческая независимая приёмка исходной реализации
(до remediation; [frozen manifest](docs/reviews/snapshot-final.json),
SHA256 `b39c2bda626b751dfbd035669d6e67852d8e25898ce547819e2ed82c5e9880e1`) подтверждала 85/85 требований
(100%): [полнота](docs/reviews/completeness-final.md),
[корректность](docs/reviews/correctness-final.md). Подтверждённые дефекты C1–C13
закрыты; результаты проверок и границы аудита — в
[итоговом отчёте](docs/reviews/final-audit.md).

Актуальные исправления F01–F10 и решения D01–D70 описаны в
[remediation](docs/reviews/remediation-final.md). Исторические проценты выше
не заменяют эту приёмку.

Обновление toolchain, зависимостей и конфигов описано в
[maintenance](docs/maintenance.md); прежние audit snapshots относятся к
состоянию до этого обновления.

## Установка и релиз

```sh
go get github.com/skosovsky/memy@v0.5.1
```

Переход с v0.4.2 требует правок кода и переноса данных. Порядок описан в [NOTICE v0.5.0](docs/releases/v0.5.0/NOTICE.md).

Перед выпуском выполните [полную проверку](docs/release/runbook.md) на чистой `main`. Сохраните SHA до запуска проверок. Для несовместимого изменения до v1 используйте `make release RELEASE_SOURCE="${source_sha:?}"`, для исправления — `make release-patch RELEASE_SOURCE="${source_sha:?}"`.

Скрипт повторит полную проверку в отдельном checkout кандидата. После подтверждения один atomic push публикует source в main и candidate
в теги всех модулей. Пользовательский checkout остаётся неизменным.
См. [release runbook](docs/release/runbook.md) и [verification](docs/verification.md).

## Managed projections

`Projection.Retrieval` сохраняет score presence, native signals и ranking explanation
при `RecallProjected`; обычный `Project` оставляет его nil. Evidence включается в
точный JSON budget. См. [контракт и host ownership](docs/managed-projections.md).

Чтобы сохранить полный результат, используйте пакет `envelope`. `PrepareJSON`
возвращает точные байты и все ревизии, включая пропущенные по бюджету.
`ValidateJSON` перед выдачей сверяет сохранённый список с содержимым копии.
Отзыв любой из этих ревизий сразу закрывает копию, очистка затем удаляет её.
Передавайте в пакет выдачу без изменений: согласованную правку он не обнаружит.

`go run ./examples/managed-projections` демонстрирует два отдельных durable store,
явный host acceptance, checkpoint reopen, отзыв пропущенной записи, pending cleanup и retry. Checkpoints
обслуживаются только через повторную canonical lineage validation. Пример не
предоставляет универсальный production storage backend.

Consumer compatibility выполняется через `make test-integration`, lifecycle и
published baseline — через `make test-e2e`. Peers закреплены в отдельном модуле;
core не получает их импортов. Все три обнаруженных модуля публикуются.

Проверки используют временные artifacts и изолированный module cache.
Published baseline — v0.5.1; `MEMY_REF` выбирает другую точную версию.
