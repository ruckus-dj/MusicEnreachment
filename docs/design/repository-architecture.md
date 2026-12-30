# Архитектура репозитория

## Возобновление расчёта Artist

Если после оценки временно недоступны входы, текущий запуск может сохранить
[незавершённое решение](data-model.md#незавершённое-решение-artist).
При продолжении репозиторий заново проверяет полномочия и читает входы
под блокировкой. Сервис восстанавливает проекцию по актуальным данным
без обращения к провайдеру и без вызова функции оценки. Для записи должны
совпасть ключ и решение. Неопределённость возвращает работу диспетчеру,
доказанная смена ключа отбрасывает прежнее решение. Действуют прежние
срок и лимит вытеснений. Незавершённое решение не даёт прав на публикацию файла.

## Доставка запросов MusicBrainz

[Провайдер](../../backend/internal/integrations/musicbrainz/delivery.go)
выбирает допустимость и срок повтора. Через внедрённый `DeliveryExecutor`
он читает результат страницы, резервирует отправку и фиксирует исход.
[Адаптер River](../../backend/internal/jobs/musicbrainz_delivery.go)
подключает исполнителя по очереди и виду задания. Для подключённых путей
решение об отсрочке и постановка следующего задания сохраняются в одной
транзакции. Ожидание ограничителя до отправки не расходует попытку.
Успешные страницы доступны при продолжении обхода.

В очереди запросов MusicBrainz для `published_search_v1` проверяются
код каталога, владелец и попытка. Неизвестный вид задания отклоняется.
Пауза сервера проверяется перед отправкой, в том числе при переходе
с browse на прямой запрос. Наличие очереди
само по себе не доказывает использование журнала каждым потребителем.
См. [состояние проверки маршрутов](../reports/20-acceptance.md).

## Ожидание Local и перепроверка Apply

На `abebb7f7` ожидающий Local экземпляр
`matching_apply_v1` остаётся в состоянии `running` на стадии `waiting_local`.
У него нет активной доставки River, захвата исполнения и квитанции Apply.
Поэтому завершение прежнего задания само по себе не завершает операцию.
После фиксации Local обработка группы может продолжиться. При запуске и
при изменении входящих восстановление также выявляет смену владельца,
поколения или приоритета. Перед применением полномочия проверяются заново.

Отдельный путь начинается с квитанции об устаревшем Apply. Она закрывает
прежнюю операцию. Запрос указывает единственное задание перепроверки,
без передачи графа зависимостей или права публикации.

## Зафиксированное

- Все компоненты проекта находятся в одном GitHub monorepo.
- Runtime развёртывается прежде всего на NAS или другом локальном сервере и
  работает с его файловой системой. Desktop-first относится к web-интерфейсу в
  браузере, а не к месту выполнения приложения или формату desktop executable.
- В репозиторий войдут единое Go-приложение, TypeScript frontend на Vite,
  документация, Docker Compose и конфигурация единого набора локальных и
  CI-проверок.
- Go-приложение отдаёт Vite static assets, HTTP API и River workers работают в
  одном процессе. Необязательный reverse proxy конкретного deployment отвечает
  за TLS, authentication и внешнюю сетевую границу; backend не реализует
  пользователей, tokens, permissions и обработку proxy identity headers.
- Главный синхронный контракт между frontend и backend — REST API. Huma
  генерирует OpenAPI из Go-кода, и этот OpenAPI является источником истины.
  TypeScript-типы frontend генерируются из этой спецификации.
  Асинхронные механизмы добавляются только когда это требуется продуктовой
  задачей.
- Runtime-настройки хранятся в PostgreSQL и изменяются через UI/Setup Manager.
  Env-ввод ограничен bootstrap-параметрами `DATABASE_URL`,
  `HTTP_BIND_ADDRESS` и `HTTP_PORT`; provider credentials, log level и domain
  settings через env не задаются.
- Базовый Compose запускает PostgreSQL, но поддерживается подключение к внешней
  БД.
- Bun и River разделяют основной `database/sql` pool. Транзакционный enqueue
  выполняется передачей `bun.Tx.Tx` в `River.InsertTx`; выделенный `pgxpool` с
  одним соединением используется только для River `LISTEN/NOTIFY`.

## Утверждённая структура

```text
.
├── backend/
│   ├── cmd/
│   │   └── server/                 # Composition root единого Go-процесса
│   ├── internal/
│   │   ├── app/                    # Startup, lifecycle и wiring компонентов
│   │   ├── api/                    # Huma operations, HTTP middleware и API DTO
│   │   ├── service/                # Application services и оркестрация операций
│   │   ├── domain/                 # Источники, варианты, группы и контракты провайдеров
│   │   ├── catalog/                # Подготовка кандидатов Local и MusicBrainz
│   │   ├── mediacache/             # Кеш поиска текстов и изображений
│   │   ├── providers/              # Модели и репозитории Local и MusicBrainz
│   │   ├── matching/               # Чистые функции сопоставления на контрактах domain
│   │   ├── persistence/            # Bun models, repositories и транзакции PostgreSQL
│   │   ├── jobs/                   # River job arguments, workers и scheduling
│   │   ├── integrations/           # MusicBrainz, LRCLIB, external tools и будущие providers
│   │   ├── settings/               # Настройки из БД и Setup Manager
│   │   ├── publication/            # Управляемая файловая публикация и staging
│   │   ├── static/                 # Встроенная Vite-сборка, отдаваемая Go-приложением
│   │   └── migrations/             # migrations.go и embedded versioned SQL для bun/migrate
│   ├── go.mod
│   └── go.sum
├── frontend/
│   ├── src/
│   │   ├── api/
│   │   │   ├── generated/          # Сгенерированные из OpenAPI TypeScript-типы
│   │   │   └── client/             # Конфигурация и application-обёртки над Orval SDK
│   │   ├── app/                    # Точка входа приложения и навигация
│   │   ├── providers/              # Подключение UI к API приложения
│   │   └── ui/                     # Переносимые компоненты и экраны
│   ├── package.json
│   ├── package-lock.json            # Зафиксированные npm-зависимости
│   └── vite.config.ts
├── deploy/
│   ├── compose/                    # Docker Compose для базового развёртывания
│   └── docker/                     # Dockerfile и связанные build-артефакты
├── docs/
│   └── design/                     # Настоящие дизайн-документы
├── tools/                          # Кроссплатформенные Node-утилиты для build pipeline
├── .github/
│   └── workflows/                  # Проверки GitHub CI
├── Taskfile.yml                    # Единые команды build, generate, lint, test и format
├── .node-version                   # Node.js 24 LTS для frontend-инструментов
└── README.md
```

## Границы ответственности

- `cmd/server` не содержит предметной логики: он только собирает зависимости,
  создаёт signal-aware parent context, запускает миграции, River workers и HTTP
  server именно в этом порядке.
- `api` преобразует HTTP-запросы и ответы; Huma DTO не должны использоваться в
  persistence и integrations. Этот слой также содержит общие HTTP middleware,
  request ID, panic recovery и live/ready handlers.
- `service` координирует use cases через интерфейсы технических слоёв и не
  зависит от конкретных HTTP-деталей.
- `domain` разделяет путь и версию файла (`SourceFile`), вариант аудио
  (`MediaVariant` с ключом SHA-256) и входящую группу (`IncomingGroup`).
  Здесь же определены контракты записей, изданий, текстов и изображений.
- `catalog/local` и `catalog/musicbrainz` готовят кандидатов для общего
  расчёта. `matching` работает с уже загруженными данными. Пакеты `domain`
  и `matching` независимы от БД, API и очередей.
- `mediacache` хранит результаты поиска по категории, провайдеру и ключу
  запроса. Загрузка оригинала изображения выполняется отдельно.
- `persistence` содержит общую инфраструктуру Bun и PostgreSQL. Для чтения
  записей каталога `app` подключает репозитории `providers/local` и
  `providers/musicbrainz`. Они отвечают за свои модели и загрузку связей.
  Общий код БД не импортирует реализации из `providers`. Граф зависимостей
  проверяет [check-catalog-imports.mjs](../../tools/check-catalog-imports.mjs)
  в составе `task lint`.
- `ToolInstallationRepository` владеет CRUD и активацией записей managed tools;
  `app` передаёт его напрямую сервису управления инструментами.
- `jobs` содержит инфраструктуру асинхронного выполнения River; фактическую
  прикладную работу workers запускают через `service`. River получает общий с
  Bun `*sql.DB` через `riverdatabasesql` и отдельный listener pool через
  `NewWithPgxListener`.
- `integrations` инкапсулирует внешние HTTP API, allowlisted release catalog и
  lifecycle managed `ffmpeg`/`ffprobe`/`fpcalc`;
  provider-специфичные структуры не выходят за его границы.
- `settings` владеет настройками, сохраняемыми в PostgreSQL, metadata
  чувствительности/маскирования secrets, динамическим log level и первичной
  настройкой через Setup Manager. `service`/`api` оркестрируют каталог и managed
  tool installation lifecycle; `integrations/tools` не является UI или хранилищем
  конфигурации.
- `publication` владеет файловой системой управляемой публикации; исходные
  директории читаются через `service` и `integrations` и не изменяются без
  отдельной разрешённой настройки.
- `static` получает результат production-сборки `frontend/` и встраивает его в
  Go-бинарник. Это обеспечивает единый app-артефакт без обязательного Nginx;
  hashed assets и HTML получают разные cache policies.

### Owner-returned fence original-source cleanup

Синхронный source remover вызывается последовательно owning service runner.
Только этот runner после возврата remover записывает exact-delivery failure через
`FailPublicationSourceCleanupDelivery`, переводя claim в `recovery_required`, и
после этого не начинает следующий item. Retained recovery state в этом протоколе
обозначает owner-returned и permanently fenced delivery, а не произвольное
объявление watchdog. Загруженные из БД старые claim credentials не используются
для повторного запуска удаления.

Один PostgreSQL gate не доказывает выход из native callback: при потере соединения
транзакционные locks могут освободиться раньше его возврата. River `completed`
также не является самостоятельным attempt-scoped quiescence proof: completion в
используемом River проверяет состояние job, но не номер попытки. Гарантия cleanup
опирается на последовательность owning runner и единственный путь записи recovery
failure; независимый writer потребует отдельного протокола. Crash до такой записи
этим bounded recovery-путём не разрешается.

Это технический fence, не новое продуктовое условие проверки файла. Критерий
size/mtime и разрешение отсутствующего файла только при явном пользовательском
повторе определены в `decisions.md`. Dormant adapter не означает регистрацию
worker, включение автоматического cleanup или завершение recovery execution.

## Сборка и генерация API-типов

Go собирает backend штатными командами Go. Node.js 24 LTS и npm используются
только для frontend-зависимостей и Vite/Orval/Biome/Vitest. Task является
единым кроссплатформенным интерфейсом monorepo: `task build`, `task test`,
`task lint`, `task format`, `task generate` и `task verify`. Build-артефакты
находятся в игнорируемом `build/`; staging Vite assets рядом с Go embed также
не коммитится.

Huma-код генерирует OpenAPI-спецификацию. Задача `task generate`
экспортирует её и запускает Orval, генерирующий TypeScript-клиент, React Query
hooks и mock-сценарии в `frontend/src/api/generated/`. Эта команда входит в
локальные и CI-проверки, чтобы frontend не использовал устаревший контракт.

## Миграции

`backend/internal/migrations/migrations.go` объявляет `embed.FS` через
`//go:embed *.sql` и вызывает `Migrations.Discover(files)`. Начальная SQL-пара
`*_baseline.tx.up.sql` / `*_baseline.tx.down.sql` создаёт актуальную схему
сразу, без переноса данных из дорелизных схем.

При запуске сервер вызывает `migrations.Apply`: проверяет историю Bun и
применяет только новые миграции. Нераспознанная история блокирует запуск;
для перехода с дорелизной схемы нужна пустая БД. Миграции River применяются
отдельно. SQL встроен в Go-бинарник, поэтому в Docker-образе отдельные
SQL-файлы не нужны.
