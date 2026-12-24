---
id: 0002
title: "Проверять идентичность и сохранять решения"
status: done
priority: high
created: 2026-10-05
---

## Зачем

Невалидные идентификаторы могли совпасть после сериализации, а основания решений терялись.

## Что сделать

Статус: выполнена и независимо принята (2026-10-05). Приоритет: первый. Общие правила: [README](../README.md#tasks).

### Результат

Для любого разрешённого framework-owned identifier его значение однозначно сохраняется при key encoding и wire round-trip. Каждая каноническая revision содержит доступное авторизованному consumer объяснение исходного reconciliation decision. Повтор, reopen и forget сохраняют свои гарантии.

### Что подтверждено в коде

- `store.go`, `Scope.Validate` проверяет пустоту, размер и NUL, но допускает malformed UTF-8. `Scope.Key` кодирует tuple через `json.Marshal`. Tenant из одного байта `0xff` и Tenant из `0xfe` проходят Validate и получают одинаковый key. На `store/memory` запись в первом scope читается из второго. Это подтверждённый Store isolation bug; обход авторизации Engine этим не доказан.
- `wire.go`, `objectKey` получает digest JSON-строки без предварительного контракта допустимых ID. Проверить весь путь core-owned identifiers, а не только Scope: source IDs/revisions, record/proposal/operation IDs и метаданные, связывающие решения. Не утверждать заранее, что у всех есть одинаковая эксплуатация.
- `reconciliation.go`, `validReconciliation` требует `PolicyVersion` и `Basis`, но `reconcileRelated` для Append/Duplicate возвращается без transition.
- `commit_state.go`, `prepareCommit` сохраняет в `recordDisk.PolicyVersion` версию Authority decision, а не resolver policy. `wire.go`, `operationDisk` хранит digest запроса, не восстановимый reconciliation request.
- `lifecycle.go`, публичный `Record` не выдаёт исходный reconciliation decision. Для Supersede/Conflict основания есть в transitions изменённых related records, но этого недостаточно как единой истории принятия новой revision.
- `revocation_selection.go`, `revokeRecord` удаляет content-bearing поля. Новые audit metadata не должны оставить забытые сведения в tombstone или receipt.

### Работа

1. Определить допустимую область идентификаторов: корректный UTF-8, ограничения пустоты/размера/служебных символов и точная семантика сравнения. Не выполнять неявные Unicode normalization, case folding или trim идентичности. Учитывать, что literal U+FFFD — допустимый Unicode, а malformed bytes — другая ситуация.
2. Обеспечить одинаковую валидацию на публичных входах Engine/Store и при decoding persisted state. Invalid input должен отклоняться до записи; повреждённый wire — как schema error. Если для этого меняется сигнатура Key или внутренний key builder, сделать прямую замену без старого пути.
3. Проверить остальные framework-owned IDs, участвующие в digest, lookup, selectors и receipts, на аналогичную потерю идентичности. Исправить подтверждённые случаи одним согласованным контрактом. Не навязывать правила доменному payload/reference: их представлением управляет consumer codec.
4. Спроектировать и сохранять исходное reconciliation decision для всех режимов: mode, policy version, basis, exact related revisions. Явно отличать Authority policy от reconciliation policy. Сохранять вместе с canonical revision/receipt transaction, а не best-effort логом после commit.
5. Предоставить авторизованное typed чтение решения через Record или отдельный небольшой read API. Выбрать один путь и использовать его в Get/историческом чтении/примере. Не превращать библиотеку в общий event sourcing/audit service.
6. Определить правила initial decision и последующих state transitions: историческое чтение не должно выдавать решение будущего перехода как известное в прошлом. Не дублировать противоречащие друг другу policy fields.
7. Считать свободный текст Basis потенциально чувствительным. Удалять его вместе с соответствующим знанием; durable receipts и tombstones остаются content-free. Не сохранять полный CommitRequest в вечном operation ledger ради аудита.
8. Согласовать wire/schema version, validation, strict required fields, documentation и examples. Удалить заменённые структуры и обходные ветки; старые БД не читать автоматически.

## Критерии готовности

- [x] Conformance обоих Store отвергает malformed UTF-8 во всех компонентах scope; запись не происходит и уже существующие scopes не меняются.
- [x] Property/fuzz проверки разрешённых scopes подтверждают: различные tuples имеют различные структурные keys; round-trip не меняет tuple. Есть кириллица, emoji, кавычки, разделители и literal U+FFFD.
- [x] Engine не принимает proposal с core-owned identity, с которой следующий шаг lifecycle неизбежно падает из-за JSON-нормализации. Регрессия покрывает Remember → Accept → Commit и malformed persisted input.
- [x] Для Append, Duplicate, Supersede и Conflict после SQLite reopen можно прочитать exact сохранённый decision и отличить его policy от Authority policy.
- [x] Replay того же operation/input не создаёт новую revision и не заменяет основание решения; иной input с тем же operation ID конфликтует.
- [x] Historical reads соблюдают recorded-time; чужой scope/неавторизованный consumer не получает audit metadata.
- [x] Forget удаляет Basis и другие content-bearing decision fields из истории и managed projections; receipts/tombstones не сохраняют их. Проверять публичные reads и сохранённые документы в рамках trusted test fixture.
- [x] Обновлены executable schemas, schema tests, acceptance matrix и lifecycle example. Новая несовместимая версия распознаётся явно.

### Не входит

Новый IAM, цифровые подписи фактов, оценка истинности, классификатор prompt injection, межпользовательское делегирование approve/commit, универсальный event bus и поддержка старого wire format.

### Приёмка реализации

Полнота: 100%, 23/23 обязательств, `docs/reviews/task01/completeness.md`.
Корректность: ошибок в проверенном объёме не обнаружено, `docs/reviews/task01/correctness.md`.
Проверки и source snapshot: `docs/reviews/task01/checks.md`, `source.sha256`.

## Заметки

Архивная постановка. [Результат 9f7b50f](https://github.com/skosovsky/memy/commit/9f7b50f).
Актуальные команды приведены в [руководстве](../verification.md).
