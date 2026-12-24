# Потребитель memy

Из корня репозитория запустите `make test MODULES=integration/consumer`,
`make test-integration MODULES=integration/consumer` и `make test-e2e MODULES=integration/consumer`.
Для проверки API используйте только собственные типы приложения.
Пакеты ragy и contexty должны подключаться независимо. Сохраняйте различие
между отсутствующей оценкой и нулём, проверяйте отзыв пропущенной ревизии.

`replace ../..` выбирает локальный корень. Для проверки опубликованной версии
используйте профиль архивов из [verification](../../docs/verification.md).
Не правьте файлы в кеше Go.
