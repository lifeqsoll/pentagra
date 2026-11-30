# PENTA

PENTA — локальная модульная среда для авторизованного аудита инфраструктуры. Проект реализуется по этапам; каждая возможность будет заявлена как готовая только после появления рабочей реализации и проверок.

## Возможности

Работают домашний TUI, версия сборки, реестр из двенадцати профилей, модулей и инструментов, локальная проверка scope, диагностика SQLite, Auto-Detect и начальный CLI `scan` для одной цели. Веб- и API-профили текущего CLI собирают DNS/TLS-метаданные и ограниченные HTTP HEAD-заголовки. PostgreSQL-профиль отправляет один SSLRequest и читает один байт ответа. Linux-профили работают только в явном локальном режиме и собирают allowlisted сведения об ОС, интерфейсах и слушающих портах; VPN/proxy-порты отмечаются как слабые индикаторы. Все действия требуют явного scope и `--ack-authorized`; `scan --output` пишет JSON-файл с правами `0600` только внутри workspace и не перезаписывает существующий файл.

Tool Manager показывает встроенный каталог и версии найденных программ; закреплённые Go-инструменты устанавливаются только по явной команде с `--yes`. Все Go-кэши, временные файлы, staging и управляемые бинарники остаются внутри workspace. Большинство системных инструментов доступны только для обнаружения; PENTA не вызывает системные менеджеры пакетов. Auto-Detect нормализует цель, собирает DNS A/AAAA/CNAME/NS/MX, проверяет TLS и отправляет только разрешённый HTTP HEAD, создаёт evidence-backed fingerprints и предлагает зарегистрированные профили. Ответы анкеты сохраняются только в проектном `.local/share/penta/answers.json` с правами `0600`.
Фаза 6 добавила библиотечные адаптеры для Nmap, dnsx/subfinder, httpx, TLS и Nuclei: они используют Tool Manager, структурированный вывод, scope, нормализованные evidence и graph relations. Nuclei ограничен локальным набором `templates/nuclei-safe` из HEAD-проверок; автообновление шаблонов, callback и сохранение тел отключены. Эти адаптеры ещё не подключены к пользовательской команде `scan`: CLI и SQLite resume остаются задачами 8–9 плана фазы 6. Утилита не устанавливает недостающие программы во время аудита.

CLI `scan` пока выполняет только один профиль и одну цель; он ещё не вызывает новый планировщик адаптеров. `resume`, dashboard и остальные запланированные команды пока отказывают с указанием этапа реализации. PENTA не выдаёт фиктивные результаты аудита.

```sh
./scripts/go.sh run ./cmd/penta profiles list
./scripts/go.sh run ./cmd/penta modules list
./scripts/go.sh run ./cmd/penta tools list
./scripts/go.sh run ./cmd/penta tools status
./scripts/go.sh run ./cmd/penta doctor
./scripts/go.sh run ./cmd/penta config show
./scripts/go.sh run ./cmd/penta detect --target 192.0.2.10 --scope examples/scope.example.yaml --ack-authorized --non-interactive --json
./scripts/go.sh run ./cmd/penta scan --profile PROFILE --target AUTHORIZED_TARGET --scope SCOPE.yaml --ack-authorized --json
```

Установка набора `core` требует явного подтверждения: `./scripts/go.sh run ./cmd/penta setup --preset core --yes`. Локальный JSON-отчёт можно сохранить через `scan --output PATH`; путь должен находиться внутри workspace. Проверка версий использует фиксированные аргументы, короткий таймаут и ограниченный вывод. Установка идёт только из закреплённых Go-модулей с checksum database; PENTA не устанавливает системные пакеты и не запускает инструменты во время аудита.

Для Auto-Detect передавайте только цели, на аудит которых есть разрешение. Активные действия выполняются лишь если YAML scope разрешает их категорию, метод и порт; `--ack-authorized` — отдельное явное подтверждение. По умолчанию CLI задаёт короткую анкету; `--non-interactive` оставляет незаданные ответы как `unknown`. Проверки реализации используют только тестовые резолверы и loopback-серверы.

См. [справочник CLI](docs/CLI_REFERENCE.md), [архитектуру](docs/ARCHITECTURE.md) и [модель безопасности](docs/SECURITY_MODEL.md).

## Разработка

Требуется Go 1.27 или новее. Все Go-модули и build cache хранятся в `.cache/` внутри этого проекта.

```sh
./scripts/go.sh test ./... -count=1
./scripts/go.sh build -o bin/penta ./cmd/penta
./scripts/go.sh run ./cmd/penta --help
```

PENTA предназначен только для аудитов с явным разрешением владельца инфраструктуры. DNS-алиасы и HTTP-перенаправления не обходятся, CIDR не раскрываются в адреса, а HTTP-тело не читается.
