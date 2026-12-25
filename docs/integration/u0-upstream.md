# U0 · Что из 3x-ui применимо к CT

**24.12.2026 UTC · [#176][1] → [#294, scheduler v2][2] → [#295, решение E00][3].**
Для R1 сохраняем локальную панель и добавляем управление независимыми цепочками.
Из upstream стоит взять принципы проверки поколений и ведения журнала операций. **Дерево панелей не задаёт путь трафика, а перенос inbound не переносит edge.**
Для фиксации CT нужны C0 и принятый U0, а не завершение #176 или Q0.

Срезы для повторной проверки:

- MHSanaei/3x-ui: исходники `main` на момент чтения — [405909955f7b008a1de9274747524e2f8afb3089][7]. Последний опубликованный релиз — [v3.13.0, 22.12.2026][8] ([522ad1e4b1da642e3acb3c22af0e920b585ca5ce][9]), не сентябрьский v3.8.5. Ниже сравнивается **main**, не содержимое релизного бинарника.
- SBKubric/sane-3x-ui: [B0 из #310][6] — [7cbc1e218e122657ff5a0238a0193e5a2e701b7b][10], не голова интеграционной ветки и не открытые PR.

## Что совпадает и где проходит граница

| Область | Upstream | B0 и следствие для R1 |
| --- | --- | --- |
| Узел и путь | [Node][11] — другая панель с GUID и API (токен или mTLS). Master опрашивает её; транзитивные панели видны только для чтения. [Shared routing][32] доставляет выбранным панелям правила Xray и сверяет хеш. | [Одна цепочка на панель][18]. Клиент идёт через edge и inner к real; звено опрашивает next hop и получает [усечённый документ][20]. Ни связь управления, ни совпадение правил не доказывают независимость маршрутов A и B. |
| Выдача | [Managed host][11] добавляет адрес и параметры ссылки для inbound. | В B0 active edge задаёт host override; для `followChain` меняются и [Reality target/SNI][26]. Сохранить `only443` и обновление подписки. Standby за тем же bridge — не отдельная страна или независимая цепочка. |
| Перемещение и подтверждение | [Драйвер][31] переносит inbound с `KeepDisabled`; [журнал][12] резервирует inbound, хранит эпоху и подтверждения этапов. [Проверка полномочий снимка][13] отделяет наблюдение трафика от права принять конфигурацию. | Заимствовать принцип: проверять актуальность привязки и сохранять результат шага для повтора. В B0 [локальный hop][19] уже имеет роль; `pending` не равен нейтральному VPS. Удаление записи, `draining` или heartbeat не доказывают остановку edge. |
| Данные | [SQLite → PostgreSQL][14] переносит явный список моделей панели, включая Node, ClientGroup и InboundMoveJob. | В [SQLite B0][23] есть ChainHop, SubUser, TunnelClientSub, MonTarget. В списке переноса этих моделей нет. Не запускать его как миграцию форка. Отдельная PostgreSQL управляющего сервиса (CP) не заменяет локальные БД. |
| Сопровождение | [Исправления безопасности — только для последнего релиза][15]. [Dependabot][33]: Actions, Go и npm. [Модуль v3][16]: Go 1.27.5. | [Модуль v2][27]: Go 1.26.2; [расписание Dependabot][34] только для Actions. Сверять применимость исправлений по компонентам и тестировать отдельно через [W14 / S00–S05][5]. Это декларации исходников, не версии запущенных служб и не вердикт о безопасности. |
| Установка | [Установщик][35] сверяет SHA-256 архива с опубликованной суммой, с оговорками для старых релизов и явно разрешённой установки без проверки. | В B0 на пути загрузки панели [install.sh][36] и [update.sh][37] проверяют читаемость и состав архива, не его происхождение. Кандидат для S01: сверка с доверенным манифестом до распаковки, без автоматического исключения для старых версий. |
| Интерфейс | [React и Vite][17]. | [Go-шаблон с Ant Design Vue][28] подключает [Vue 2.7.16][29]. По [#295](https://github.com/SBKubric/sane-3x-ui/issues/295) новый fleet UI — отдельный модуль на поддерживаемом Vue 3; S04 ведёт старые ресурсы, без замены локального UI на React. |

## Передача E00: что проверить в CT

1. **Граф и порядок.** По [W12][4] новая цепочка: один real, минимум один bridge, один активный edge, возможны запасные. Не допускать циклов, чужого next hop или двух действующих назначений узла. Для `edge → b1 → b2 → real` в CT порядок `b1, b2`, а [локальные позиции][21] — `b2 = 0`, `b1 = 1`: E03 разворачивает список на границе. Старые варианты без inner или edge сохраняются.
2. **Один владелец каждого состояния.** По [W12][4] CP задаёт желаемое назначение и ведёт операцию; панель real ведёт фактический реестр, агент применяет свою часть, оркестратор исполняет только назначенные шаги. [mon-server][25] остаётся источником локального здоровья. [Регистрация][3] по одноразовому приглашению и привязка сертификата mTLS отделены от локального join. Даже после одобрения до назначения нет роли, топологии или слушателей.
3. **Получено ≠ применено.** [ETag B0][20] содержит только ревизию; [Poller][22] меняет документ в памяти **до** применения front/relay. Проверить две цепочки с одинаковыми локальными ID и ревизией: привязать кэш и ACK к цепочке, поколению назначения и ревизии документа, отвергать старую инкарнацию. `304` и ошибка применения не продвигают фактическую ревизию. [До публикации][3] нужны подтверждение применения и независимая проверка пути.
4. **Перенос edge A → B.** По [W12][4] проверить обе ревизии; для активного edge сначала подтвердить замену в A. Резерв в B не запускает трафик. До запуска переносимого edge в B нужны доказанная остановка его прежней роли, отзыв доступа и блокировка её повторного запуска. Нет доказательства — карантин. После проверки в B закрепить edge как standby; активация отдельно. [Повтор][3] продолжает ту же операцию; откат после отзыва — новое поколение и новый секрет.

## Что остаётся открытым

- E00 фиксирует схемы и примеры ошибок, включая повтор после сбоя, устаревший ACK и отказ после блокировки старой роли. E03 учитывает #257; E04 и E09top вместе с E03 должны показать реальную остановку, восстановление и отсутствие двойной роли на [W08B][2]. [Независимость путей][30] проверяется на W08A, выход и клиент — на W08final.
- Сохранить `/chain/v1`, `/mon/v1` и по [ADR 0002][24] прежние URL и заголовки подписок. [Управляемый режим](https://github.com/SBKubric/sane-3x-ui/issues/295) выключен по умолчанию, включается после согласования версии и возможностей. E12 ещё предстоит проверить [импорт только для чтения][4], явную передачу права записи и возврат без потери ключей и привязок. Совместимость с бинарником v3 этим не установлена.
- Это выборочная сверка исходников и метаданных: без запуска upstream, сканирования, стенда и production. Не заменяет Q0, проверку регрессий #177 или приёмку безопасности. Большой переход — только отдельно [после E15core][2], с ADR и согласованием; [#176][1] остаётся открытым.

[1]: https://github.com/SBKubric/sane-3x-ui/issues/176
[2]: https://github.com/SBKubric/sane-3x-ui/issues/294
[3]: https://github.com/SBKubric/sane-3x-ui/issues/295#issuecomment-8013354863
[4]: https://github.com/SBKubric/sane-3x-ui/issues/291
[5]: https://github.com/SBKubric/sane-3x-ui/issues/293
[6]: https://github.com/SBKubric/sane-3x-ui/issues/310#issuecomment-8042261898
[7]: https://github.com/MHSanaei/3x-ui/commit/405909955f7b008a1de9274747524e2f8afb3089
[8]: https://github.com/MHSanaei/3x-ui/releases/tag/v3.13.0
[9]: https://github.com/MHSanaei/3x-ui/commit/522ad1e4b1da642e3acb3c22af0e920b585ca5ce
[10]: https://github.com/SBKubric/sane-3x-ui/commit/7cbc1e218e122657ff5a0238a0193e5a2e701b7b
[11]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/docs/content/docs/en/operations/multi-node.mdx#L7-L157
[12]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/internal/database/model/inbound_move.go#L3-L78
[13]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/internal/web/service/node_sync_authority.go#L84-L113
[14]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/internal/database/migrate_data.go#L24-L86
[15]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/SECURITY.md#L22-L25
[16]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/go.mod#L1-L44
[17]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/frontend/package.json#L52-L87
[18]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/CONTEXT.md#L131-L178
[19]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/database/model/chain.go#L17-L81
[20]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/web/service/chain_document.go#L17-L35
[21]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/web/service/chain_service.go#L800-L859
[22]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/proxy/chain.go#L323-L379
[23]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/database/db.go#L27-L74
[24]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/docs/adr/0002-additive-upstream-compatibility.md#L5-L13
[25]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/docs/adr/0004-mon-server-single-source-panel-passive.md#L5-L7
[26]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/docs/adr/0005-only-443-on-every-hop.md#L5-L13
[27]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/go.mod#L1-L32
[28]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/web/html/common/page.html#L88-L90
[29]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/web/assets/vue/vue.min.js#L1-L5
[30]: https://github.com/SBKubric/sane-3x-ui/issues/289
[31]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/internal/web/service/inbound_move_driver.go#L168-L211
[32]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/internal/web/service/node_shared_routing.go#L27-L72
[33]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/.github/dependabot.yml#L8-L19
[34]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/.github/dependabot.yml#L7-L11
[35]: https://github.com/MHSanaei/3x-ui/blob/405909955f7b008a1de9274747524e2f8afb3089/install.sh#L2304-L2341
[36]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/install.sh#L2776-L2817
[37]: https://github.com/SBKubric/sane-3x-ui/blob/7cbc1e218e122657ff5a0238a0193e5a2e701b7b/update.sh#L1741-L1777
