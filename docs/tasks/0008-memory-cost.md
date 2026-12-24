---
id: 0008
title: "Ограничить память поиска и освобождать пустые области"
status: done
priority: medium
created: 2026-10-12
---

## Зачем

Пустые области оставались в памяти, а поиск перебирал чужие области.

## Что сделать

Статус: выполнено; независимая приёмка A — 20/20 (100%), B — APPROVE без найденных неисправленных ошибок. Scope: только memy. Приоритет P2.

### Цель задачи

Устранить непропорциональные результату расходы `reference.Index.Search` и постоянное удержание пустых scope после readonly miss в `store/memory`, сохранив действующие публичные контракты, BYOT, scoped fencing, CAS и lifecycle. Не изменять consumers, версии зависимостей, публичные интерфейсы или семантику expiry.

### Исходная точка и доказательства

HEAD `1a5759442bf3374678e58ddac67ce01d06eec2f8`, 2026-10-12. Исходный checkout не изменялся; probes добавлены в `<локальный артефакт>` из `git archive HEAD`.

Evidence: соседний репозиторий `ai-libs/reviews/library-performance-2026-10-12/memy/` (report.md, tests.log, race.log, bench.log, probes/). Все Go-команды выполнены через глобальную блокировку `<локальный артефакт>`, `GOWORK=off`, отдельный cache. Benchmarks — минимум три повторения без одновременных Go-прогонов.

1. `reference/index.go:182–213`: `visibleResult` обходит глобальные maps, собирает все совпадения, сортирует их, затем возвращает срез `[:maximum]`. При 10,000 совпадений и MaxCandidates=10 результат имеет capacity=11,136 и удерживает backing array размером минимум 712,704 bytes плюс строки, включая 9,990 невыданных кандидатов. Probe сохраняет результат, очищает индекс через Purge и проверяет скрытый хвост: это доказательство reachable retention, не утверждение о бессрочной GC leak. Время жизни равно времени жизни результата.
2. `store/memory/memory.go:56–85`: любой `View` неизвестного scope создаёт и сохраняет `scopeState`. После 10,000 readonly miss и GC registry содержит 10,000 пустых scopes, generation=0, без данных и tombstones. Они освобождаются только Close. Это не требуемое хранение CAS tombstones; их удалять нельзя.
3. Поиск scope из 10 кандидатов проходит и по данным других scopes, удерживая глобальный mutex: median 1,147 ns/op без unrelated data → 1,134,591 ns/op с 100,000 unrelated candidates, при неизменных 2,640 B/op / 16 allocs/op. Это CPU scaling finding.
4. Search по 10,000 matches при K=10: median 2,263,807 ns/op / 2,866,257 B/op / 30 allocs/op. Target <=286,625 B/op (90% reduction), аналогичные fixture/toolchain. Addressed Get negative control остаётся 12 allocs/op / 1,576–1,577 B/op при 1/1,000/10,000 ключей.
5. Targeted baseline tests и race `./reference ./store/memory ./internal/kv`: PASS. Benchmarks `-count=3 -benchtime=150ms`: PASS. Go 1.27.1, darwin/arm64, Apple M1 Max, GOMAXPROCS=10.

`BoundedCandidates` ограничивает число выданных кандидатов; текущий код соблюдает этот функциональный контракт. Цель — новые внутренние cost/ownership гарантии, а не исправление якобы нарушенного публичного лимита. Переход O(N log N) → O(N log K) и O(N) → O(K) temporary storage рассматривается для reference adapter, без обещания production search engine.

### План реализации (spec-first)

- Зафиксировать cost/ownership требования и regression fixtures до изменения реализации.
- Возвращать owned bounded candidate storage: retained capacity/bytes должны зависеть от K, а не от числа совпадений. Full-slice expression `[:k:k]` не исправляет удержание allocation; нужен detached bounded storage либо bounded selection.
- Для `reference.Index` использовать bounded top-K selection (например heap) с точным сохранением `candidateOrder`, deterministic tie-break, SearchSignal rank/score и `CandidatesTruncated`. Не убирать все необходимые match-проверки: для произвольного pure BYOT matcher полный обход *выбранного* scope может оставаться необходимым.
- Разделить search access по точным scopes; проверить Stage/Acknowledge/Purge, pending coverage, visibility wait/failure notifications. Изменение схемы индекса не должно создавать orphaned state после Purge.
- Убирать только неиспользуемые никогда не записанные пустые scope-state с безопасным учётом активных callbacks и ожидающих gate. Нельзя просто delete после View: это создаёт два независимых gate для одного scope. Поддержать View/FencedView/Update/Close, cancellation и panic cleanup.
- `reference.Composite.Search` имеет похожее усечение full backing array; расширять исправление туда только после отдельного reproducer с несколькими backend. Не включать непроверенные claims в completed criteria.

## Критерии готовности

1. Fixture N=10,000, K=10: возвращаемый result storage O(K), cap <= 2*K, отсутствует удержание omitted candidate strings через скрытый хвост. После Purge при живом результате удерживаются только выданные metadata и O(K) bookkeeping. Проверить структурно и отдельным retained-heap экспериментом с GC; не выдавать B/op за live heap.
2. На том же fixture median B/op Search снизить минимум на 90% относительно зафиксированного baseline; allocations и ns/op не ухудшить. Три или больше запусков до/после одним toolchain/fixtures, без race и параллельных нагрузок. Малый N=10 не ухудшать более чем на 20% по median ns/op; при шуме увеличить длительность и повторить.
3. Scoped traversal: 10 selected + 100,000 unrelated visible candidates не требует посещения unrelated candidates; подтвердить deterministic work counter/test, не только wall time. Дополнительно paired benchmark, median ns/op <= 2x того же candidate без unrelated data. Не подменять arbitrary matcher индексом, меняющим результаты.
4. После 10,000 последовательных readonly miss на уникальных scopes и завершения callbacks registry не растёт с числом запросов; никогда не записанные inactive scopes отсутствуют. Test с конкурентными View/FencedView/Update, waiting cancellation и Close обязан сохранить единственный gate и отсутствие потери committed state. Tombstone CAS version и generation/cursor гарантии не изменены.
5. Negative control: addressed Get существующего 1-KiB значения при 1/1,000/10,000 unrelated keys остаётся O(1) по allocations/bytes, detached bytes/isolation сохранены.
6. AAA regression tests: сортировка/равные score/ревизии, K=1/K=N/K>N, zero matches, pending/visible metadata, Purge до delayed Acknowledge, exact-scope isolation, cancellation/deadline, fresh empty scope concurrency. Существующие conformance, retention/sweep/purge и tests pass; `go test -race ./...` для root module и предусмотренные repository checks на финальном candidate.
7. Нет изменений public schema/API/dependencies/consumer. Новые cost гарантии описаны в docs. Недоказанные benchmark assumptions явно перечислены.

### Независимая финальная приёмка двумя субагентами

Оба reviewer проверяют один и тот же финальный commit/tree после всех исправлений.

- Reviewer A — полнота: каждое требование goal/плана/gates связано с кодом и evidence. Результат в процентах, целевой 100%; невыполненный критерий не исчезает из знаменателя. Частичное решение не принимается.
- Reviewer B — отсутствие ошибок: независимо проверяет locking/fencing, waiting goroutines, lifecycle, alias isolation, deterministic ranking, purge/visibility, cancellation и cost evidence. Приёмка только при отсутствии найденных неисправленных ошибок; reviewer описывает проверенный scope и ограничения, не обещает математическую безошибочность.

После любого исправления замечаний перепроверить затронутые gates и получить оба вердикта на том же обновлённом candidate.

### Границы исследования

Не найдено production background worker/ticker в изученных memory/index путях; TTL/Sweep вызывается host, поэтому worker leak не заявляется. CAS tombstones — контрактное сохранение версии. `JSONPacking` full-body quadratic path уже описан в task2 D36 и измерен предыдущим audit; новый task не дублирует его и не предлагает менять exact JSON/BYOT semantics. Полный поиск production consumers и внешние интеграции вне scope.


### Локальный пакет доказательств и правила завершения

Локальный пакет исходного аудита на момент постановки находился в каталоге `.cursor/tasks/evidence/performance-memory-2026-10-12/` от корня этой библиотеки. Он содержит probes, raw logs и описание исследования; упоминания `ai-libs` и `/tmp` выше обозначают исходное место аудита, а не обязательные зависимости будущих проверок. Репозиторий библиотеки является единственным scope реализации.

Для воспроизведения создать изолированный checkout указанного baseline SHA, перенести probe-файлы в пакеты, указанные в report/README, и выполнить сохранённые команды с `GOWORK=off` и writable `GOCACHE`. Сохранённый `audit-run.py` сериализует Go-процессы, если воспроизводятся несколько аудитов: вызвать `python3 <путь-к-evidence>/audit-run.py go test ...` из нужного пакета/модуля. Установки cache/lock сами по себе не влияют на контракты библиотеки. Benchmark запускать отдельно от компиляции/race/другой тяжёлой нагрузки. Если baseline требует свою Go toolchain, сохранить её для candidate comparison.

Исходные characterization tests намеренно фиксируют старую неэффективность/retention. Их PASS подтверждает finding, а не завершение задачи; после исправления создать regression assertions на целевой контракт, не сохранять ожидание старого дефекта. Перенести постоянные regression tests/benchmarks в обычные test packages библиотеки. Не переносить затраты measured invocation в fixture setup ради gate.

Для окончательной приёмки заранее зафиксировать атомарный список обязательных требований. Reviewer A считает `100 × PASS / total`; FAIL, NOT RUN и частичные результаты не засчитываются. Reviewer B независимо ищет correctness/concurrency/compatibility ошибки и контрпримеры. DONE требует 100%/APPROVE A, APPROVE B без найденных неисправленных ошибок, все обязательные gates/checks PASS на одном final commit/tree. Новые изменения после verdict требуют повторной проверки затронутых требований обоими. Не менять знаменатель/пороги задним числом ради приёмки. Указать ограничения проверки: отсутствие найденных ошибок не является абсолютной гарантией.

Эта постановка не разрешает публикацию релиза, обновление consumer pins, изменения соседних библиотек или ослабление защит ради производительности. Исходный результат постановки — исследование и задача. Реализация и приёмка завершены в рамках этой библиотеки; публикация релиза и consumer pins не выполнялись.

## Заметки

Архивная постановка. [Результат cdb51ff](https://github.com/skosovsky/memy/commit/cdb51ff).
Актуальные команды приведены в [руководстве](../verification.md).
