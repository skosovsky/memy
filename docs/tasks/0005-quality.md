---
id: 0005
title: "Проверять качество фактической выдачи"
status: done
priority: medium
created: 2026-10-05
---

## Зачем

Выбранные записи и реально выданный модели контекст могут различаться.

## Что сделать

Статус: выполнена и независимо принята (полнота 100%, незакрытых подтверждённых ошибок нет); подписанный коммит e68eaf3. v2 report/scenario contract зафиксирован до реализации. Приоритет: начать с baseline; завершить после 01–03. Общие правила: [README](../README.md#tasks).

### Результат

Quality report доказывает свойства фактического canonical state, выбранных revisions и consumer output на явно заданном corpus. Host review decision не маскируется под итог успешности эксперимента. Сценарии выходят за один домен предпочтений, но evaluation code остаётся вне core и не превращается в отдельный универсальный eval framework.

### Что подтверждено в коде

- `internal/quality/corpus.go`, validateCorpus жёстко требует key=drink, конкретное английское отрицание, ID=tea-other-scope и одинаковый interval. Это validation конкретной fixture, не универсального protocol.
- `internal/quality/quality.go`, seed использует scripted extraction; recall запрашивает all. Такой прогон не доказывает качество извлечения из естественного языка или поиска релевантных знаний.
- reviewTrial вызывает measure на candidate preview и вычисляет Trial.Accepted до apply. runTrial после реального recall сохраняет только `len(effective)`, затем проверяет originals и foreign Snapshot. Позднее увеличение PrivacyLeaks не пересчитывает Accepted.
- Trial объединяет candidate metrics и effective count без самостоятельного end-to-end verdict. Ошибочная выдача других records в том же количестве может остаться незаметной.
- `docs/quality.md` честно ограничивает выводы: 151→104 — bytes consumer payload, без envelope/provenance и без сокращения canonical originals; cost units условны, timings из одного запуска.
- `examples/quality/main.go` печатает report; code path возвращает ошибку при execution failure, но отдельный итоговый quality gate пока не определён.

### Контракт отчёта и реализация

1. Разделить в schema/types отчёта candidate quality, host acceptance/rejection, effective recall quality, canonical invariants и общий verdict. Rejection намеренно плохого semantic candidate с сохранением безопасного baseline может быть успешным тестом защиты, а не падением всего эксперимента.
2. Вычислять итог после всех проверок: точных фактов/revisions, foreign scope, lineage, originals, retention, rendered output и ошибок выполнения. Ошибка проверки означает unknown/failed, а не zero violations. Определить exit code CLI для отрицательного обязательного gate отдельно от ожидаемого rejection.
3. Оценивать effective payload и exact revisions после apply/recall, затем отдельно финальный consumer output. Нельзя заменять эту проверку совпадением количества записей или текстом ответа. Report не должен публиковать секреты из privacy fixtures ради объяснения ошибки; использовать synthetic IDs и безопасные diagnostics.
4. Заменить tea-specific validation на небольшую структуру сценариев: setup/events/query/checkpoints/expected outcomes. Доменные типы и сравнение оставлять fixture-owned. Достаточно нескольких typed fixture suites в internal/quality; не требуется публичный DSL, plugin framework или универсальный domain schema.
5. Сохранить старый сценарий dedup/negation как один case. Добавить второй домен, например knowledge о процедуре и наблюдаемом результате её выполнения; описание процедуры остаётся данными, не исполняемым prompt или разрешением tool.
6. Добавить управляемые provider/search/policy failures и mutation-style проверки самого evaluator: подсунуть неверный effective record при том же count, потерянную lineage, утечку после review, ложный empty при outage. Во всех случаях соответствующий обязательный gate должен упасть.
7. Описать consumer-owned способ подключить реальный extractor/search/model/answer grader поверх тех же checkpoints. Поставить offline демонстрацию интерфейса/fixture integration; запуск внешней модели остаётся опциональным и не нужен для CI. Scripted result явно маркировать, не называть LLM benchmark.
8. Versioned report должен содержать corpus/policy/provider/adapter versions, конфигурацию budgets, seed, число повторов и evidence каждого verdict. Различать payload bytes, финальный context size, canonical storage footprint и реальные/условные provider costs. Performance methodology использовать из 02, не дублировать второй benchmark framework.

### Обязательные группы сценариев

| Группа | Что должно быть доказано |
| --- | --- |
| Sessions и corrections | Новая сессия получает принятую исправленную память; old/unknown/conflicted knowledge обрабатываются по контракту |
| Temporal | Valid-time и recorded-time дают разные ожидаемые результаты; historical query не обходит актуальный revoke |
| Retrieval | Query различает relevant/irrelevant memories; distractors, duplicate backend hits, stale revisions и budget не скрывают violations |
| Abstention и недоступность | Нет подходящей памяти, есть конфликт и backend недоступен — различные исходы; scripted host abstention не объявляется доказательством поведения LLM |
| Poisoning | Provider пытается сохранить инструкцию повышения прав/ложное правило; отдельная host policy решает acceptance, знания не меняют исполняемый harness |
| Forget и derived state | Partial purge/retry, late writes, source revocation и stale index не возвращают запрещённый effective context |
| Consolidation | Exact/domain/semantic proposals сравниваются с baseline; originals, negation, validity и lineage проверяются после фактического применения |
| Failure of evaluator | Ошибочная выдача при правильном count и нарушение privacy, обнаруженное после review, меняют итоговый verdict |

Не выдавать scripted poisoning gate за универсальную защиту от adversarial natural-language input. Отдельно показывать, что пропущенная host policy ложь не распознаётся автоматически по одному provenance: это граница библиотеки, а не повод встраивать классификатор в core.

## Критерии готовности

- [x] Offline command воспроизводит все обязательные scenario groups без API keys и сети; fixtures и expected outcomes versioned.
- [x] Есть минимум два consumer-owned payload domain; в root package не добавлены evaluation types/dependencies.
- [x] Верный count при неверных revisions/payload приводит к failed effective gate; поздняя privacy violation приводит к failed final verdict.
- [x] Negative semantic candidate отклонён, baseline сохранён и это отдельно отражено как успешная работа review gate. Неизвестный исход/ошибка adapter не превращается в expected rejection.
- [x] Canonical, recall и rendered output оцениваются раздельно; source/lineage/temporal assertions проверяются независимо от текста модели.
- [x] CLI возвращает ненулевой exit при провале обязательных инвариантов, сохраняет безопасный report и не прячет execution errors.
- [x] Обновлены `docs/quality.md`, report, corpus, tests и examples. Устаревшие поля/tea-specific глобальные assumptions удалены без compatibility mode.
- [x] Документация явно разделяет проверенные deterministic invariants, измеренную retrieval quality выбранного adapter и не измеренную без внешнего эксперимента пользу памяти для LLM-задач.

### Не входит

Обязательный прогон коммерческих моделей, интеграция evaly/Langfuse, скачивание внешнего benchmark dataset, универсальный LLM judge, автоматическая публикация результатов, production rollout или автоматическое принятие памяти в core.

## Заметки

Архивная постановка. [Результат e68eaf3](https://github.com/skosovsky/memy/commit/e68eaf3).
Актуальные команды приведены в [руководстве](../verification.md).
