---
id: 0003
title: "Ограничить стоимость хранения и параллельных операций"
status: done
priority: high
created: 2026-10-05
---

## Зачем

Стоимость адресного чтения зависела от размера всей области.

## Что сделать

Статус: выполнена и независимо принята: полнота 100% (10/10), подтверждённых открытых ошибок нет. Приоритет: второй. Зависимость: контракт 01. Общие правила: [README](../README.md#tasks).

### Результат

Стоимость адресного чтения и консолидации выбранных revisions определяется запрошенными данными и необходимым lineage, а не всей историей scope. Массовые операции имеют явный ограниченный протокол обхода. Длительность внешнего callback не превращается неявно в глобальную блокировку всех scopes. Revocation, derived writes и return-time checks остаются корректными при конкуренции и reopen.

### Что подтверждено в коде

- `store/sqlite/sqlite.go`: Open задаёт `_txlock=immediate` и `SetMaxOpenConns(1)`; View и Update используют один `run`; `load` читает все rows scope, затем `kv.Clone` копирует всё повторно. Это происходит даже для одного Get.
- `store/memory/memory.go`: один gate на все scopes; любой View/Update клонирует весь map scope и удерживает gate на время callback.
- `store.go`, Bucket.List не имеет cursor/limit. `internal/kv/bucket.go`, List сканирует map и копирует совпавшие values.
- `consolidation.go`: Consolidate вызывает полный Snapshot до выбора `request.Inputs` и проверки InputBytes. Snapshot перебирает `record/`, включая исторические revisions.
- `revocation_selection.go`: выбор source membership включает историю; transitive dependencies вычисляются повторными полными проходами до сходимости. При неблагоприятном порядке длинной цепочки работа квадратична.
- `retention.go`: Sweep читает все revisions и pending purges. Изменение внешней retention policy означает, что простой индекс по старому deadline не заменяет проверку текущей policy.
- `recall.go`: Ranker и Projector вызываются внутри View; `forget.go`, WithDerivedWrite использует View как exclusion boundary для revoke. `managed_race_test.go` прямо проверяет этот порядок.

### Сначала зафиксировать контракт

1. Разделить понятия consistent read, atomic mutation и exclusion для managed external write. Текущий View фактически делает больше обычного read snapshot; механическая замена на WAL read transaction сломает защиту от resurrection.
2. Описать точки проверки authority/source/retention, точку выдачи payload и порядок относительно durable revoke. Payload, уже переданный доверенному host callback, нельзя «забрать назад»; не заявлять обратного.
3. Определить bounded scan: ordering, cursor ownership, scope binding, лимит работы/страницы, cancellation и поведение при изменении snapshot между страницами. Stale cursor должен давать явный результат, а не пропуски, замаскированные под полный обход.
4. Для batched Forget сначала установить durable fence, закрывающий все затронутые reads/writes, затем продолжать очистку. Pending/complete должны отражать реальные границы. Нельзя выдавать partially revoked scope как успешно завершённый purge.
5. Выбрать и документировать минимальную реализацию fencing для поддерживаемых adapters, включая independently opened SQLite handles. Process-local mutex сам по себе не обеспечивает межпроцессную координацию. При явном ограничении capability неподдерживаемую гарантию отклонять до эффекта.

### Реализация

- Заменить SQLite full-scope snapshot на транзакционные адресные Get/Put/Delete и ограниченное prefix iteration с подходящими индексами. Сохранить per-key CAS, ABA tombstones, detached bytes, bucket lifetime, rollback и unknown outcome. Удалить старый load/clone/persist путь после замены.
- В memory изолировать scopes и отделить read snapshot от write exclusion. Избежать копирования всей истории при адресном read; не обещать параллельные SQLite writers — физическое ограничение SQLite остаётся допустимым и должно быть описано.
- Загружать consolidation inputs по exact RevisionRef с проверкой только необходимых records/lineage. Изменение или недоступность несвязанного источника не должно ломать консолидацию выбранных независимых записей.
- Заменить repeated fixed-point scan на обход зависимостей через adjacency/reverse lineage и source membership. Индексы учитывают исторические revisions, обновляются атомарно с canonical state и не становятся отдельным источником истины. Сложность полного транзитивного обхода должна соответствовать посещённым вершинам/рёбрам, а не числу повторных проходов всей истории.
- Перевести Snapshot/Sweep и массовую очистку на новый bounded iteration contract. Определить, какие операции неизбежно читают весь scope, и дать host возможность продолжить их без скрытого scheduler. Сохранить проверку изменившейся retention policy: ускорение по stored deadline не должно пропускать сокращённый текущей policy срок.
- Пересмотреть выполнение Ranker/Projector и других injected callbacks: отделять подготовку от финальной canonical revalidation, где это сохраняет контракт. Для side effects использовать явный fenced protocol. Не выполнять медленный callback под глобальным writer lock только потому, что так устроен старый View.
- Задать latency/cancellation obligations trusted callbacks. Не пытаться принудительно остановить произвольный Go callback через бесконтрольную goroutine; timeout не доказывает отсутствие внешнего эффекта. Не обещать exactly-once внешних систем.

## Критерии готовности

- [x] Общая StoreSuite проходит для memory и SQLite по новому контракту, включая rollback/error/panic/cancel, CAS races, escaped buckets, ABA, закрытие и неизвестный исход commit.
- [x] Get одного record и Consolidate фиксированных inputs не перечисляют/декодируют unrelated history. Это проверяется счётчиками обращений/декодирования, не только временем теста.
- [x] Синхронизированный тест с медленным callback в scope A показывает работу независимого scope B в рамках заявленного контракта. Реальная сериализация коротких SQLite write transactions допускается; ожидание remote callback под общим writer lock — нет.
- [x] Проверены гонки Recall/Project/managed write с Forget, сменой policy, source revision и expiry. После revoke не возвращается вновь выданный запрещённый payload и не появляется stale derived artifact; ранее доставленные host данные отдельно обозначены границей.
- [x] Cross-handle SQLite тесты проверяют fencing и idempotency, а не только один общий Engine instance.
- [x] Interrupted batch после reopen продолжается с тем же operation identity; pending не становится complete до всех обязательных acknowledgements. Поздние jobs и stale cursors не обходят fence.
- [x] Историческая source membership, длинная цепь и разветвлённый lineage удаляются полностью; повтор purge не создаёт новых canonical revisions.
- [x] Старые regression tests перенесены на новый контракт по наблюдаемым гарантиям; не удалены только потому, что перестали совпадать детали блокировок.

### Приёмка производительности

Сохранить baseline до изменений и отчёт после них: memory/SQLite, 1k/10k/100k revisions, фиксированный размер payload и отдельно растущий lineage; Get, Recall с фиксированными candidates, Consolidate двух inputs, source Forget и Sweep. Для concurrency добавить несколько scopes и управляемую задержку callbacks.

Измерять allocations/bytes, число scanned/decoded rows, latency distribution и contention. Указывать железо, toolchain, corpus, warm/cold условия, число повторов. Проверять структурные ограничения стоимости автоматическими тестами; не превращать нестабильный wall-clock threshold в CI gate. Описать пределы SQLite по результатам, не приписывать адаптеру распределённую масштабируемость.

### Не входит

Postgres/Redis backend, distributed scheduler, собственная база данных, фоновые unbounded workers, forensic disk erasure, универсальная garbage collection старых tombstones или ослабление revocation ради benchmark. Старый Store API не сохраняется параллельно с новым.

### Финальная приёмка

- [Полнота: 100%](../../docs/reviews/task02/completeness-final.md).
- [Корректность: открытых подтверждённых ошибок нет](../../docs/reviews/task02/correctness-final.md).
- [Проверки](../../docs/reviews/task02/final-checks.json): общий race, vet, форматирование, оба executable examples.
- [Производительность](../../docs/reviews/task02/performance-report.md): 63 сценария × 3, contention20 × 3, censored observations отдельно.

## Заметки

Архивная постановка. [Результат 05ad396](https://github.com/skosovsky/memy/commit/05ad396).
Актуальные команды приведены в [руководстве](../verification.md).
