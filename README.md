# PENTA

PENTA — локальная модульная среда для авторизованного аудита инфраструктуры. Проект реализуется по этапам; каждая возможность будет заявлена как готовая только после появления рабочей реализации и проверок.

## Возможности

Работают домашний TUI, версия сборки, списки встроенных профилей и модулей, показ конфигурации, локальная проверка scope, диагностика SQLite, экспорт предоставленного JSON-отчёта и ограниченный Auto-Detect. Автоопределение нормализует цель, собирает DNS A/AAAA/CNAME/NS/MX, проверяет TLS и отправляет только разрешённый HTTP HEAD, создаёт evidence-backed fingerprints и предлагает зарегистрированные профили. Ответы анкеты сохраняются только в проектном `.local/share/penta/answers.json` с правами `0600`.

Полный scanner, управление внешними инструментами, dashboard и остальные запланированные команды пока отказывают с указанием этапа реализации. Профили с состоянием `planned` являются рекомендациями, но не запускаемыми проверками. PENTA не выдаёт фиктивные результаты аудита.

```sh
./scripts/go.sh run ./cmd/penta profiles list
./scripts/go.sh run ./cmd/penta modules list
./scripts/go.sh run ./cmd/penta doctor
./scripts/go.sh run ./cmd/penta config show
./scripts/go.sh run ./cmd/penta detect --target 192.0.2.10 --scope examples/scope.example.yaml --ack-authorized --non-interactive --json
```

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
