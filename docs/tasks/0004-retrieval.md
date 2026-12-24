---
id: 0004
title: "Соблюдать бюджет при объединении результатов поиска"
status: done
priority: medium
created: 2026-10-05
---

## Зачем

Приложению нужно объединять выдачи движков в одном бюджете.

## Что сделать

Статус: выполнена и независимо принята: полнота 100%, открытых подтверждённых ошибок нет; подписанный коммит 7280d68 (`feat: compose bounded retrieval`). Приоритет: третий. Зависимость: callback/revalidation contract из 02. Общие правила: [README](../README.md#tasks).

### Результат

Consumer может объединить несколько поисковых источников без потери сигналов из-за порядка adapters, ограничить объём canonical processing и собрать выдачу под собственный бюджет. Core остаётся универсальным: он отвечает за eligibility и честный контракт результата, а не выбирает embeddings, tokenizer или доменную релевантность.

### Что подтверждено в коде

- `reference/search.go`, Composite последовательно вызывает backends и append-ит Candidates; score fusion отсутствует.
- `recall_state.go`, recallCandidates оставляет первый Candidate для exact RevisionRef. Сигнал второго backend теряется до Ranker.
- `recall.go`, Candidate содержит ID/revision/Score без backend-specific evidence; Ranker получает только records и score. Query принадлежит типу Q в Search, поэтому нельзя вводить обязательный query string ради конкретного reranker.
- `SearchOptions` содержит только Minimum; `RecallOptions` — Read/Search/Limit. До применения Limit проходят validation, lineage/source/retention checks, cloning и ranking всех candidates; жёсткий максимум 10 000 проверяется уже после возврата SearchResult.
- `Projection[O,R]` сохраняет provenance, scope, expiry и Trust=data. Budget packing должен учитывать фактически выдаваемое представление, а не выдавать payload bytes за tokens всей projection.
- `mixed_search_test.go`, `visibility_wait_test.go` и `conformance/search.go` уже проверяют coverage/visibility; сохранить эти гарантии при новой композиции.

### Работа

1. До изменения API описать отдельно: search backend coverage, candidate truncation, canonical filtering, ranking selection и output-budget omission. `Complete` не должен одновременно означать «backend доступен», «нашли всё релевантное» и «выдали всё». Уточнить или заменить неоднозначные поля прямым breaking change.
2. Выбрать минимальный typed composition contract. Fusion выполнять до удаления повторных revision; backend identity и ranks/scores сохранять до точки, где выбранная политика их использует. Не переносить произвольные vendor payload в core и не требовать `map[string]any`.
3. Дать runnable adapter для rank fusion, например RRF, с явной конфигурацией, stable tie-break и обработкой дубликатов внутри одного backend. Разместить алгоритм вне lifecycle core; score не означает истинность или permission. Вес backend, если поддерживается, связывать с identity, а не порядком slice.
4. Ввести отдельный ограничитель количества candidates до дорогой canonical обработки и способ передать search adapter ограничение его выдачи. Определить overflow, truncation и unsupported behavior. Core не может контролировать внутренние расходы произвольного external backend; не обещать hard billing limit.
5. Реализовать опциональную consumer-owned политику отбора по бюджету: модель стоимости и единицы задаёт host, пример работает offline с bytes/условными units. Tokenizer и подсчёт model-specific tokens находятся за этим контрактом. Выбрать один согласованный способ композиции Ranker/selection/Projector без набора конкурирующих API.
6. Различать точный размер финально сериализованной выдачи и предварительную оценку. В примере показывать overhead provenance/envelope; если бюджет заявлен как строгий, проверять конечное представление и явно обрабатывать record, который сам по себе больше лимита.
7. Не терять provenance/uncertainty/conflict/expiry ради экономии. Selection может выбрать разрешённые revisions, но не подменять canonical payload, не повышать trust и не использовать unauthorized records для scoring/projection.
8. Обновить conformance и examples: два независимых детерминированных backend с разным ранжированием, fusion, stale candidate, partial failure, budget selection, final canonical checks. Показать точки подключения реальных sparse/dense adapters без реализации своего search engine или обязательной сетевой зависимости.

## Критерии готовности

- [x] Перестановка backend при одинаковой identity/configuration не меняет результат fusion; второй сигнал одного revision учитывается. Дубликаты одного backend не дают дополнительный вес; ties детерминированы.
- [x] Разные масштабы scores не складываются без явно выбранной нормализации; reference RRF работает от рангов. Invalid numbers и malformed refs отклоняются.
- [x] Partial backend failure и minimum visibility сохраняют отдельные guarantees. Все backend недоступны — unavailable, а не успешная пустая память. Ограниченная выборка не объявляет полноту релевантных знаний.
- [x] Candidate budget ограничивает число дорогих core checks; oversized adapter result обрабатывается согласно контракту до декодирования всей выдачи. Search deadline/cancel передаются дальше и не откатывают уже совершённый canonical commit.
- [x] Budget selection проверена на больших records, нулевой/недопустимой стоимости, переполнении, ties и отмене; финальная выдача укладывается в заявленный вид лимита или возвращает явный предусмотренный результат.
- [x] Проверен BYOT минимум на двух различных типах payload и query, включая нетекстовый query. В core нет обязательных полей чат-сообщения, embedding или vendor model.
- [x] Результат injected ranker/selector не может добавить чужой revision или заменить payload. Concurrent revoke/source change/expiry проверяются по контракту 02 перед выдачей.
- [x] Runnable offline example демонстрирует fusion и budget, включая сохранённые metadata и объяснение пропусков. Документация не выдаёт его за измерение качества production retrieval.

### Не входит

Собственная vector DB, embedding model, BM25 index implementation, query rewriting agent, automatic memory reflection, vendor SDK в core, общий prompt builder, cross-scope federation и обязательная интеграция с соседними ai-libs. Покупка/подключение сетевого сервиса не является критерием завершения задачи.

### Доказательства приёмки

- `docs/reviews/task03/completeness.md`: 100% (9/9 групп доказательств).
- `docs/reviews/task03/correctness.md`: ошибок в проверенном объёме не обнаружено; пять подтверждённых замечаний закрыты.
- `docs/reviews/task03/final-race.txt`: полный race PASS, root 682.555s; vet, форматирование и три offline examples PASS в `final-checks.json`.

## Заметки

Архивная постановка. [Результат 7280d68](https://github.com/skosovsky/memy/commit/7280d68).
Актуальные команды приведены в [руководстве](../verification.md).
