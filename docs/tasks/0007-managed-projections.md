---
id: 0007
title: "Сохранять поисковые свидетельства и управляемые копии"
status: done
priority: high
created: 2026-10-07
---

## Зачем

Приложение должно отличать оценку от её отсутствия и отзывать производные копии.

## Что сделать

Источник: https://github.com/skosovsky/memy/issues/1

При постановке задача была готова к реализации. Проверены описание issue, отсутствие комментариев, текущий код и предыдущие задачи. Это продолжение реализованного lifecycle, а не его повторная разработка.

### Результат и архитектурное решение

Потребитель получает canonical projection с честными поисковыми evidence и может безопасно сохранять её в управляемый durable checkpoint. Отзыв блокирует последующее чтение и позднюю запись; завершённая очистка подтверждает удаление всех зарегистрированных копий.

memy отвечает за canonical lifecycle, eligibility, fencing и receipts. Authenticated authority, типы payload/query/output, materialization, checkpoint storage, восстановление, retries и scheduler принадлежат host. Сохранять BYOT и узкие ports. Не добавлять общую модель сообщений, автоматическое обнаружение чужих хранилищ, продуктовый toolkit или обязательные зависимости от потребителей. Обратная совместимость не нужна: неоднозначный контракт заменять целиком, без legacy wrappers.

Интеграционный пример и backend fixtures находятся вне core. Проверки конкретной внешней композиции принадлежат optional consumer suite. Локальный durable пример не доказывает distributed purge. Распределённые гарантии допустимы только для явно выбранного backend с самостоятельным integration test.

### Подтверждённые основания

- `Recall` и `RecallProjected` уже перечитывают canonical данные и проверяют eligibility. `Forget`, `Sink`, `Fence`, `WithDerivedWrite` и durable receipts уже существуют. Не переписывать их без воспроизводимого дефекта.
- В `recall.go` поля `Candidate.Score`, `SearchSignal.Score`, `Ranked.Score` представлены обязательным числом: отсутствие score нельзя отличить от реального нуля. В `reference/search.go` fallback может превратить ranking score в якобы native evidence.
- `ProjectedRecallResult` содержит projections, coverage, progress и omissions, но не переносит search signals/ranking explanation из `Ranked`. Это отдельный пробел контракта выдачи.
- `reference.ProjectionSink` хранит данные в памяти; он не подтверждает сохранность lineage и удаления после перезапуска.
- Текущий CI запускает `make validate`, отдельной consumer-проверки опубликованного артефакта нет.
- Локальные untracked `internal/quality/corpus 2.go` и `internal/quality/quality 2.go` отличаются от основных файлов и дублируют Go declarations. Также отличается `scripts/release 2.sh`. Это локальные артефакты, не доказательство дефекта опубликованных исходников. В этой задаче планирования они не изменялись.

### Работы

1. **Сначала контракт.** Дополнить `docs/design.md` и отдельное руководство `docs/managed-projections.md`: ephemeral/persistent paths, ownership, supported/unsupported cases, score presence, evidence transport, ошибки и recovery. Согласовать публичные типы, JSON-представление и исполняемые contract tests до реализации. Если меняются persisted envelopes, синхронно обновить соответствующие schemas и migration guide; не менять storage format только ради примера.
2. **Честные scores.** Ввести явное optional-представление score для candidate, native signal и ranked result. Absent и present zero различаются в Go и JSON; присутствующее значение обязано быть конечным, неоднозначное состояние отклоняется. Native score не выводить из rank, fusion score или default zero. Reference fusion использует ranks и отдельно маркирует вычисленный итоговый score. Определить детерминированную политику отсутствующего ranking score: reference score ranker располагает такие записи после scored records, с tie-break по exact reference. Обновить validations, cloning, conformance и fixtures без обходов старого API.
3. **Evidence до финальной выдачи.** Перенести backend identity, native rank/optional score, итоговый ranking score и explanation в публичный результат `RecallProjected`, связав с exact scope/record/revision. Representation выбрать один и закрепить контрактом. Обычный `Project` без поиска не фабрикует evidence. Packing учитывает evidence в полном сериализованном body; отбор и callbacks не могут добавить evidence чужой записи, изменить canonical provenance или повысить `Trust`. Сохранить повторную проверку eligibility, включая metadata omissions.
4. **Самостоятельный пример host integration.** Добавить runnable offline example с реальными engine/store, consumer-owned typed Search/Projector и небольшим durable checkpoint sink. Использовать существующий локальный persistent store для canonical state; checkpoint persistence реализовать вне core. Показать полный путь `Remember → Accept → Commit → RecallProjected → materialize → persist → Forget → recall/restore`. Approval поступает от отдельного authenticated host; временная запись сама по себе не становится accepted knowledge.
5. **Durable managed writes.** Ключ артефакта структурно включает tenant/namespace/subject/record/revision; checkpoint с несколькими источниками хранит полный набор exact lineage. Данные, reverse lineage и deletion handles фиксируются согласованно; callback `WithDerivedWrite` синхронен и завершает durable запись до возврата. Fence получить до подготовки projection, lineage проверить при записи. Не вызывать тот же store рекурсивно из callback и не выносить фактическую запись в detached goroutine. Purge идемпотентно удаляет все зависимые копии и подтверждается только после durable удаления. Ошибка callback не гарантирует отсутствия внешнего эффекта: host выполняет reconciliation.
6. **Восстановление checkpoint.** Перед serving проверять актуальные canonical references и revoke state. Для отозванного, устаревшего или недоступного lineage — fail closed с invalidation/recompile, а не выдача сохранённых bytes. После restart возобновлять pending cleanup. Restore старой canonical базы требует актуального revocation ledger от host; unmanaged backups и forensic erasure не включать в purge receipt.
7. **Изоляция интеграционной проверки.** Поставить переносимую consumer suite без зависимости core от конкретного consumer. Выполнять semantic fixtures с текущим checkout и отдельно с опубликованным артефактом при `GOWORK=off`, без абсолютных путей и скрытых local replace во втором режиме. Optional module либо внешний временный consumer workspace не должен ломать существующий single-module release contract. Опубликованный артефакт с новым API проверяется после публикации; старый артефакт не считается проверкой новой реализации. Если внешний backend не выбран/недоступен, явно зафиксировать отсутствие distributed guarantees; не заменять backend integration test in-memory mock и не объявлять внешнюю часть issue выполненной.
8. **Локальная сборка.** Полностью сравнить дубли, сохранить исходные копии вне Go package directory с manifest/checksums, перенести только необходимые уникальные изменения. Зафиксировать решение по каждому файлу, включая копию release script. Не удалять пользовательские изменения без сохранения, не добавлять build tags, исключения CI или production workaround. Исходная рабочая директория после разбора должна компилироваться обычной командой.

## Критерии готовности

Каждый пункт имеет отдельную строку в матрице «требование → код/контракт → тест → результат». Тесты используют AAA; гонки синхронизируются barriers/channels, не sleeps.

- [x] **AC1. Границы:** core использует consumer types и узкие ports; contract/docs/examples согласованы, обязательных consumer imports и скрытого host policy нет.
- [x] **AC2. Canonical authority:** реальный lifecycle выдаёт canonical payload; stale candidate/revision/source, подмена index content, изменение authority и cancellation не позволяют получить недопустимый результат. Proposal без host acceptance не commit-ится.
- [x] **AC3. Изоляция:** два tenant с одинаковыми record IDs и handles изолированы; отдельно проверены namespace/subject и составные ключи с неоднозначными разделителями.
- [x] **AC4. Evidence:** absent score, настоящий ноль, отрицательное конечное значение и malformed numbers различаются; ranks и native evidence проходят до projected result без фабрикации и повышения trust. Fusion не выдаёт свой score за native; порядок отсутствующих scores и ties детерминирован.
- [x] **AC5. Ownership/budget:** мутации callback не подменяют canonical/evidence; selection сохраняет точную связь references. Unicode fixture различает bytes/runes, условные units не объявляются tokens. Exact byte budget учитывает весь финальный body, включая evidence и metadata.
- [x] **AC6. Race:** Forget между projection и persist блокирует позднюю managed запись; запись, завершённая до revoke, затем удаляется. Late index/projection и повторные операции не воскрешают revoked knowledge.
- [x] **AC7. Durable purge:** после close/reopen удалены все managed copies, включая checkpoints с несколькими lineage refs. Failure/cancel/повторный batch не создают ложный complete; pending восстанавливается и завершается после успешного retry без новых canonical revisions.
- [x] **AC8. Restore:** старый checkpoint после revoke не обслуживается; отсутствующий/непроверяемый lineage отклоняется. Политика recompile/invalidation и граница ответственности за backup restore показаны исполняемым примером.
- [x] **AC9. Проверки:** `make validate` проходит, включая race tests и примеры; обе consumer lanes выполняют semantic fixtures. Отдельно записаны результаты и область backend integration test либо явно согласованная внешняя граница без утверждения distributed guarantees.
- [x] **AC10. Workstation:** дубли сохранены и разобраны с diff/manifest; обычная сборка текущего дерева проходит без исключения файлов. Посторонние изменения сохранены.
- [x] **AC11. Независимая приёмка:** два субагента проверили один финальный snapshot. Первый оценивает полноту реализации AC1–AC10 в процентах с доказательством по каждому пункту; второй ищет ошибки, race, data loss, утечки и ложные гарантии. Полнота 100%, открытых подтверждённых дефектов нет. Это результат ограниченной проверки, не обещание математического отсутствия ошибок.
- [x] **AC12. Closeout:** опубликован проверенный результат, автор issue получил явную инструкцию миграции; issue закрыта после проверки всей принятой области. Непроверенные внешние требования не скрыты за отметкой complete.

### Release и closeout

Планируемые изменения score/evidence существенные: использовать `make release-break`. `make release-patch` допустим только для несущественного итогового изменения без нового/изменённого публичного контракта; выбор обосновать по фактическому diff. Не указывать конкретные номера релизов в этом ТЗ. Перед публикацией выполнить штатные release checks и независимую приёмку. После публикации выполнить consumer lane для опубликованного артефакта.

В комментарии к issue явно обратиться к автору и перечислить, что изменить в его коде: как создавать absent/present scores и читать evidence; как передавать authenticated scope; где регистрировать sink; как получать fence и вызывать `WithDerivedWrite` с полным lineage; как хранить deletion handles, обрабатывать pending/retry и инвалидировать старые checkpoints. Дать короткий пример до/после по фактически реализованному API, ссылки на migration guide, release и проверки. Даже при отсутствии изменений сигнатур явно описать необходимые изменения host integration. Затем закрыть issue. Сейчас задача только подготовлена: публикация и закрытие не выполнялись.

Внешние consumer/backend проверки не молча исключать из исходной issue: до closeout либо получить доказательства их выполнения, либо явно согласовать с автором перенос оставшейся внешней работы и зафиксировать границу в issue. Пока этого нет, итог не считается полным и issue остаётся открытой.

## Заметки

[Закрытие issue](../reviews/issue-1/closeout.md). Архивная постановка. [Результат fff101e](https://github.com/skosovsky/memy/commit/fff101e).
Актуальные команды приведены в [руководстве](../verification.md).
