# feed/bearer

Опциональный внутренний пакет: проверка устаревшего (legacy) bearer-идентификатора управляемой подписки при каждом запросе. Только стандартная библиотека.

## Что делает

- `Derive(key, segment)` — HMAC-SHA256 от `"fleet/feed/subid/v1" || 0x00 || segment`. Ключ — ровно 32 байта, не все нули (иначе `feed.ErrUntrustedSnapshot`). Сегмент точный, без trim/нормализации; пустой, `.`, `..`, `/`, `\`, C0/DEL, `@robot`/`@monitoring` (без учёта регистра) → `feed.ErrUnauthenticated`. Только для защищённой регистрации, не API учётных данных.
- `New(key, probe, lookup)` — копирует ключ; непустой `probe` (технический monitoring subId) хранится только как digest; непредставимый probe или nil lookup → `nil` и `feed.ErrUntrustedSnapshot`.
- `(*Authenticator).Authenticate(*http.Request)` реализует `delivery.Authenticator`. Порядок: контекст → `r.PathValue("subid")` → исключение probe → `Lookup` → повторная проверка контекста → результат.

## Результаты

- Успех: ровно `FEED_BEARER` с `CredentialCurrent=true`, account/subscription/revision из записи.
- `feed.ErrUnauthenticated`: неверный сегмент, probe, чистый промах (`Record{}`, false, nil), корректная запись с `Current=false`.
- `feed.ErrUntrustedSnapshot`: nil/нулевой аутентификатор, nil запрос, отменённый контекст (до/после lookup), любая ошибка lookup (ошибки никогда не пробрасываются, даже обёрнутые), данные при «не найдено», запись с неверным эхо digest, не каноническими или совпадающими UUID (v1..8, RFC variant) либо не каноническим десятичным `BearerRevision` — даже при `Current=false`.
- При любом отказе caller нулевой.

## Границы

- Не регистрирует и не меняет маршруты; доверенный роутер (например `GET /sub/{subid}` в ServeMux) сам отдаёт точный декодированный сегмент. Нет повторного разбора URL, fallback на query/header/cookie, смены регистра, усечения.
- Не меняет managedPath authority; не выдаёт прав на маршрут/grant; секрет не возвращается.
- `Lookup` — доверенный независимый источник: срок, отзыв и поколение проверяются на каждом запросе. Нет кэша, записи, изменения запроса, постоянного хранилища, активации сервиса.
- `Digest`, `Record`, `Authenticator` скрыты через `fmt.Formatter` (значение `[REDACTED]`); логирования нет. Это не защита от рефлексии/дампа памяти.
- Ротация ключа и bearer раздельны; перекрытие двух ключей и production-готовность не заявляются. Хранение ключа — ответственность вызывающего.
- Legacy standalone не затронут.
