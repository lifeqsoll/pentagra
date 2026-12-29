# PENTAGRA — что осталось по Black-box Full

Состояние на 29 декабря 2026 года. Номера блоков соответствуют [исходному плану](docs/superpowers/plans/2026-12-23-blackbox-full.md). Полная приёмка не пройдена.

## Что не реализовано

| Блок | Недостающая функция |
| --- | --- |
| 3 | Активная интеграция ZAP заблокирована в текущей лаборатории: отсутствуют `java`, `zaproxy` и `zap.sh`. Одной установки runtime недостаточно: текущий request gate не посредничает каждый запрос отдельного процесса ZAP, поэтому интеграция и request enforcement остаются неподтверждёнными. |
| 4 | Отдельное подтверждение POST в TUI и очистка маркера, если для тестовой записи есть явно поддерживаемая безопасная операция. |
| 6 | Полная матрица BOLA/BFLA и ожидаемых разрешений остаётся неполной. Есть ограниченный same-role BOLA-кандидат проход, выбор ID из явно заданных owner seeds и BFLA-сравнение для явно заданных exact GET allow/deny role rules, подтверждённых scoped OpenAPI или safe same-origin crawler evidence. Ownership и корректность ожидаемой политики автоматически не подтверждаются; form-login, параметризованные и не-GET функции, бизнес-логика и TUI mapping flow не покрыты. |
| 8 | Единый пошаговый мастер Black-box Full в терминале. Нет полного сценария выбора профиля, просмотра ограничений и подтверждения действий. |

## Что подтверждено

- **Блок 7.** Отчёты `client`, `technical` и `both` проверены на `ru`, `en` и `all`. Тесты подтверждают таблицы, стабильные ID, защиту чувствительных данных, честное отображение покрытия и чтение отчёта схемы v2. Общая интеграционная приёмка остаётся открытой.
- **Блок 2 — VERIFIED по критериям плана.** In-process discovery инвентаризирует GET-маршруты, формы и OpenAPI/Swagger, сохраняет только метаданные, не вызывает операции API, повторно проверяет same-origin и scope перед каждым переходом и ограничивает страницу/глубину/число операций/тело/заголовки/время/частоту/разрешённые IP. Тесты покрывают отказ до dial при неразрешённом IP и превышении IP-бюджета, запрет внешних redirect, отсутствие POST и стабильные ID. Orchestrator передаёт безопасные GET-кандидаты следующему этапу только из профиля `blackbox-full`.
- **Блок 4 — GET-проверки VERIFIED; CLI POST slice VERIFIED; весь блок PARTIAL.** SQLi использует ограниченные read-only пробы: кандидат не считается подтверждённым без требуемой дифференциальной и parser-error корреляции. XSS использует инертный HTML-маркер и сообщает только отражение, без заявления о выполнении скрипта. Тела ответов не сохраняются. CLI требует сначала завершить read-only discovery, изучить сохранённые POST-маршруты, затем возобновить аудит с `--allow-post` и точными `--allow-post-route`; начальный `scan` отвергает POST-флаги. Scope и per-route подтверждение проверяются отдельно. На подходящую форму создаётся отдельная задача с новым случайным marker ID. До сетевого запроса пишется durable checkpoint; маршрут, ID, результат и возможность остатка записи входят в evidence. Неоднозначная попытка не повторяется автоматически при resume, завершённые discovery/static-задачи не запускаются повторно при добавлении POST-задач. TUI-confirmation и явно поддержанная очистка тестовой записи пока отсутствуют; модуль сообщает, что очистка не выполнялась.

## Что реализовано частично

- **Блоки 4 и 5.** В `engineering/production-readiness` опубликован ограниченный adaptive web pipeline из `00b987d`: GET-проверки работают после обнаружения веб-сервиса. Выбор модулей для не-веб-сервисов остаётся ограниченным; полный набор аудита не реализован.
- **Блок 5.** CLI теперь имеет общий бюджет `blackbox-full` 90–180 минут, сохраняет очередь после истечения и предлагает явный `resume`. Оценка сообщает число eligible задач и сумму их заданных таймаутов; объём внутренних запросов адаптеров и будущие adaptive-задачи неизвестны, поэтому это не прогноз длительности. Остаются TUI-предложение продолжить, локализованный поток прогресса и полный выбор профильных модулей по сервисным сигналам.
- **Блоки 1 и 5.** В JSON `--dry-run` разрешения из scope-файла показаны отдельно от выбранных целей. Точные домены и маски поддоменов разнесены. Видны срок действия, исключения, лимиты, бюджет запуска и отказы по задачам. Предпросмотр показывает исходный план до сбора данных.
- **Блоки 5 и 7.** JSON и Markdown учитывают задачи без сохранённого результата при подсчёте покрытия. Задачи, которым разрешено выполняться, отмечаются как ожидающие. Отказы, известные на этапе планирования, отображаются с причиной. После истечения бюджета в отчёте сохраняется уведомление о причине остановки.
- **Блоки 5 и 7.** При остановке по времени сохранённый отчёт содержит причину, число задач в очереди и сумму заданных тайм-аутов. Эти данные доступны при повторном экспорте в JSON и Markdown. Отчёт различает истечение бюджета запуска и дедлайн вызывающего сеанса. Фактическая длительность продолжения неизвестна.
- **Блок 8.** В архиве можно возобновить выбранный незавершённый scan ID после указания актуального scope и отдельного `YES`. Нельзя начать независимую проверку или добавить связанный проход. POST при возобновлении из TUI остаётся выключен.
- **Блок 6.** CLI принимает приватный `--auth-profile` в `blackbox-full`; после route discovery создаёт bounded same-origin GET-наблюдения для bearer/cookie actors, затем ограниченные BOLA/BFLA comparison tasks по доступным доказательствам. Все запросы используют actor attribution, shared request gate, pinned разрешённый IP и повторную scope-проверку; cross-origin redirects не проходят. Ответы и credential values не сохраняются. Resume сверяет fingerprint профиля с role/function rules и заново authorizes pending work. Block 6 остаётся PARTIAL.
- **Блок 6.** BOLA использует safe OpenAPI GET collection/detail пары и может брать до трёх тестовых ID из `optional_seeds`, если они найдены в коллекции указанного actor. Низкий unverified candidate требует отсутствия ID в коллекции peer и совпадения canonical detail JSON; seed само по себе не доказывает ownership. BFLA использует только явно заданные `function_access` exact GET правила из scoped OpenAPI или safe crawler route inventory; успешные наблюдения и 401/403/404 для denied-role actor повторно проверяются. Candidate возникает только при совпадении bounded canonical JSON; ожидаемый отказ фиксируется без finding. Оба этапа ограничены текущим scope и shared request gate, не сохраняют тела/секреты и восстанавливаются из evidence на resume. Нужна ручная проверка политики; parameterized/non-GET routes, form login и бизнес-логика остаются непроверенными.
- **Блоки 5 и 8.** Нет единого локализованного потока событий для CLI и терминального интерфейса. Переключатель языка в архиве меняет архив и предпросмотр, а не весь интерфейс приложения.
- **Блок 8.** Возобновление использует общий CLI-путь повторной авторизации и ограничено 90 минутами на запуск из TUI. В TUI пока нет выбора бюджета, показа оставшейся очереди и предложения продолжить после истечения времени. Отдельное разрешение POST из этого потока не доступно.
- **Блоки 7 и 8.** `report --scan-id SCAN_ID --list-attempts` показывает попытки и доступность отчётов. `--attempt N` экспортирует выбранный снимок. При начале новой попытки SQLite сохраняет предыдущий отчёт с записанным номером. Перезаписанные до обновления отчёты восстановить из архива нельзя. В режиме `all` произвольные описания и рекомендации остаются на исходном языке.
- **Блок 7.** Стандартный и локализованный Markdown показывают ответственный модуль, эксперимент и рекомендацию для зарегистрированных чувствительных данных. `subject_id` у помеченного свидетельства удаляется до расчёта уверенности. Чтение и экспорт не очищают старые файлы, резервные копии и уже сохранённые значения в SQLite. Для произвольного текста без признаков чувствительности полное удаление секретов не гарантируется.
- **Блок 7.** Технический Markdown связывает таблицы модулей и проверок через ID выполнения, отдельно показывает версии модуля и инструмента и выводит идентификаторы источника и правила, когда они записаны в свидетельстве.

## Что ещё не проверено

- **Блок 9.** Нет сквозной приёмки всех функций из плана на локальном стенде. Прохождение существующих тестов подтверждает только реализованные сценарии.
- **Блоки 7 и 8.** Узкие экраны и навигация проверены тестами модели терминала. Ручная проверка в разных терминалах и замеры на крупных архивах не проводились.
- **Выпуск.** Отчётная ветка объединена с `engineering/production-readiness`, но не с `main`. Полный релиз Black-box Full не подготовлен.

## Последняя проверка

- TUI resume unit-тесты подтверждают требование scope, отдельное `YES`, привязку к выбранному scan ID, отказ от завершённого аудита, отмену и игнорирование позднего ответа. App preflight-тест подтверждает отказ при отсутствующем текущем scope до открытия базы.
- На 29 декабря 2026 года полный офлайн `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, `go vet ./...` и `go build ./...` прошли. Целевой `go test -race` для `internal/app`, `internal/authprofile`, `internal/scanner/adapters/webdiscovery` и `internal/report` тоже прошёл. Пример auth-profile проверен через CLI с синтетическими env значениями.
- Никакие внешние цели или службы не запрашивались.

## Границы веток

- `engineering/production-readiness` — опубликована после слияния отчётной ветки. Последний merge-коммит — `1a5e163`.
- `engineering/saved-audit-reports` — источник отчётного merge, опубликован на `88858be`.
- Изменение веток не означает полной приёмки или готовности релиза. Главные незакрытые блоки перечислены выше.

## Проверка целостности сохранённых отчётов — 27 декабря 2026

- В SQLite чтение отчёта теперь сверяет его непустой `report.id` с `scan_id` строки для обычного просмотра, экспорта и сравнения. Сохранение также отклоняет отчёт с ID другого аудита до замены прежнего снимка.
- Проверка касается только целостности связи отчёт—аудит и не закрывает Black-box Full блоки или общую приёмку.
- `TestScanReportCannotBeReadOrWrittenUnderAnotherScanID` покрывает отказ несовпадающей записи, сохранение прежнего снимка, обычное чтение, freshness/export и сравнение.
- На текущей ветке `engineering/blackbox-reporting` прошли `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, `go vet ./...`, `go build ./...`, `gofmt -d` для изменённых Go-файлов и `git diff --check`.

## Сверка блоков 0–1 — 28 декабря 2026

| Блок | Статус | Подтверждение и открытый критерий |
| --- | --- | --- |
| 0 — базовые контракты | VERIFIED для документного результата | План, `CAPABILITIES.md`, `CLI_REFERENCE.md` и `SECURITY_MODEL.md` фиксируют scope, разрешения, состояния, ограничения, отчётный контракт и оставшиеся возможности. Это не приёмка runtime-поведения. |
| 1 — scope и auth-profile | PARTIAL | `internal/scope` проверяет deny-by-default для POST/subdomain, различает явные wildcard и root grants; `internal/authprofile` валидирует bearer/cookie/form env-ссылки и не читает значения секретов как данные профиля. Scope/auth-profile/CLI fixture-тесты прошли. Отдельные аутентифицированные проверки и runtime consent-flow ещё отсутствуют вместе с Block 6/Block 8. |

Проверки этого инкремента: `GOTOOLCHAIN=local GOPROXY=off go test ./internal/scope ./internal/authprofile -count=1` и `GOTOOLCHAIN=local GOPROXY=off go test ./internal/app -run '^TestAuthProfile' -count=1` — PASS. Изменений кода не было; тесты использовали только synthetic profile и environment values.

## Реализация блока 5 и защита экспортов — 28 декабря 2026

- `blackbox-full` получил ограничение времени на каждый CLI-запуск: 90 минут по умолчанию, до 180 минут через `--run-budget`. Истечение сохраняет checkpoints, ставит `paused` только при наличии реально возобновляемой очереди и выводит команду resume. Scope-denied задачи исключены из счётчика очереди; resume заново проверяет текущий scope и требует новое POST-согласие.
- Оценка продолжения считает только ожидающие задачи и суммирует их настроенные per-task таймауты. Она помечает неизвестный объём запросов адаптеров и будущую адаптивную работу как неизвестные; оценка не выдаётся за прогноз wall-clock времени.
- Канонизация импортированного evidence очищает route/URL данные из metadata и текстовых полей, включая вложенные строки и protocol-relative URLs. Маршрутоподобные imported evidence IDs заменяются стабильным хеш-идентификатором, все ссылки на evidence синхронно обновляются.
- Добавлены fixture-тесты на дедлайн/возобновление, pending-task оценку, динамические ограничения estimator, imported route leaks, вложенные metadata и сохранение ссылок без мутации входного отчёта.
- Состояние Block 5 остаётся PARTIAL: нет полного сервисного планировщика для не-веб протоколов, TUI продолжения и локализованного события прогресса. Block 7 расширен безопасной обработкой imported evidence; весь Block 7 и Block 9 ещё не приняты полностью.

Проверка этого инкремента на ветке `engineering/blackbox-reporting`, commit `2c4cd44`: `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, `GOTOOLCHAIN=local GOPROXY=off go vet ./...`, `GOTOOLCHAIN=local GOPROXY=off go build ./...`, `gofmt -d` и `git diff --check` — PASS. Commit запушен в `origin/engineering/blackbox-reporting`. Все проверки проводились локально; внешние цели не запрашивались.

## Основа runtime-профиля учётных записей — 28 декабря 2026

- В `internal/authprofile` добавлен внутренний helper для bearer/cookie env-ссылок только на same-origin GET/HEAD. Он сбрасывает старые actor credentials, проверяет origin и `Request.Host`, ограничивает размер/формат значения и возвращает generic ошибки без секрета. `form-env` здесь не выполняется.
- `NoRedirectClient` останавливает автоматические redirect-переходы, чтобы Go `http.Client` не переслал Authorization/Cookie на поддомен. Любой будущий переход требует ручной повторной проверки origin и актуального scope.
- Это не подключено к scan CLI или адаптеру и не проводит BOLA/BFLA. Block 6 остаётся PARTIAL. Архитектурный review выявил риск forwarding через стандартные redirect; он закрыт клиентом без redirect и локальным RoundTripper-тестом.
- Проверки: `GOTOOLCHAIN=local GOPROXY=off go test ./internal/authprofile -count=1`, `GOTOOLCHAIN=local GOPROXY=off go test ./internal/app -run 'TestAuthProfile' -count=1`, `GOTOOLCHAIN=local GOPROXY=off go vet ./internal/authprofile` — PASS. Все данные синтетические; внешние запросы не выполнялись.

## Подключение authenticated route observation — 28 декабря 2026

- CLI `scan` и `resume` принимают `--auth-profile`; файл должен пройти owner-only загрузку и проверку env-ссылок. В сохранённом плане остаются profile ID, safe actor descriptors и digest нормализованного origin/actor configuration/credential references, но не env names, secret values или локальный путь. Resume требует совпадения digest и actor contract и повторно authorizes каждую динамическую actor-задачу по текущему scope.
- После completed/partial same-origin route inventory адаптивный scheduler создаёт bounded GET route observation по каждому поддерживаемому bearer/cookie actor. `authenticated-web-observation` использует существующий in-process crawler, закрепляет разрешённый IP, повторно проверяет hostname/IP/method/port/scope и shared request gate перед каждым запросом, вручную следует same-origin redirects после reauthorization; cross-origin/out-of-scope redirect не следует. Формы не отправляются, тела ответов не сохраняются.
- `form-env` остаётся валидным форматом credentials для будущего login runtime, но текущая проверка его не исполняет: actor исключается из очереди с coverage warning. Это исключает ложное представление о пройденной проверке.
- На этом checkpoint fixture-тесты покрывали actor attribution, bearer application на каждом GET, request-gate calls, отсутствие credential/body в результате, cross-origin redirect refusal, strict authenticated permission, `form-env` skip, безопасную сериализацию плана и reauthorization после resume. Отдельный same-role BOLA-кандидат проход добавлен в следующем блоке ниже; BFLA и ownership inference остаются не реализованы.
- Публичная документация обновлена в README, CLI_REFERENCE, CAPABILITIES и SECURITY_MODEL. Внешние цели не запрашивались.

## Authenticated object-access comparison — 28 декабря 2026

- Добавлен адаптивный `authenticated-object-access` stage после route discovery и authenticated route observation. Он создаётся только для scoped OpenAPI GET пар collection/detail и same-role bearer/cookie actors; route pairs не переносятся между target origins.
- Задача выбирает до 3 поддерживаемых ID из коллекции и сравнивает до 8 peers. Для каждого запроса используются pinned authorized address, актуальная проверка scope и shared request gate. Peer detail GET отправляется только если peer collection не содержит тот же ID.
- Finding остаётся low-severity, unverified CWE-639 кандидатом и требует одинаковый ID плюс совпадающий канонический JSON-ответ. HTTP-статус сам по себе не создаёт finding. Общие ресурсы и ownership policy автоматически не классифицируются. 401/403/404 записываются как observed denial outcome.
- Raw IDs, credential values и тела ответов не сохраняются; adaptive task хранит только route templates. Resume восстанавливает точный task shape из discovery evidence и повторно authorizes его текущим scope. Отчёт локализует сгенерированный candidate text для en/ru/all.
- Synthetic fixtures покрывают кандидата/отказ, peer collection membership, 403, неутечку данных, unsafe dot ID и path, duplicate JSON keys, sensitive camel-case identifiers, multi-target binding, stage orchestration и resume/tamper detection. Внешние цели не запрашивались.
- Block 6 остаётся PARTIAL: BFLA, expected role/function contract, ownership seed mapping и автоматическое подтверждение ownership не реализованы.
