# WP-1 отчёт — API Gateway + реестр Postgres

Ветка `wp-1`. Коммиты: `9cf13c3` (go.sum/pgx), `dd641ca` (реестр+api),
`1b76abe` (тесты api), `30929fe` (init-скрипт в compose).

## Что сделано

1. **`internal/registry/postgres.go` — PostgresRegistry** (реализует
   замороженный интерфейс `registry.Registry` + read-хелперы сверх интерфейса:
   `ListTasks`, `GetRun`, `DeleteTask`, `EnqueuePending`, `RunIDForTaskID`,
   `TaskIDFromRunID`). Все записи — upsert по PK схемы (`R4`):
   `tasks.id`, `stage_runs (run_id, stage, attempt, started_at)`,
   `run_outcomes.run_id`, `decisions.run_id`, `pending_approvals.run_id`.
   `PutDecision`/`PutRunOutcome` атомарно убирают run из pending;
   `PutRunOutcome` зеркалит терминальный статус в `tasks.status`.
2. **Embedded-миграции** `internal/registry/migrations/0001_init.sql`
   (копия v0-базлайна `schema.sql`, он не тронут), таблица
   `schema_migrations`, идемпотентный `Migrate()` при коннекте.
3. **`cmd/api`** — `POST /api/tasks {brief,kind[,labels]}`: валидация,
   `PutTask`, `ExecuteWorkflow(orchestrator.ForgePipeline)` c ID
   `forge-run-<task-id>` (`registry.RunIDForTaskID`),
   `WorkflowIDReusePolicy: REJECT_DUPLICATE`, `domain.WorkflowInput`
   (рамки циклов 2/2 из `orchestrator.Default*`); любая ошибка старта →
   компенсирующий `DeleteTask` + 502. `GET /api/tasks`,
   `GET /api/runs/{run_id}` (Describe + реестр, Temporal — истина,
   расхождение показывается), `GET /healthz`. БД без `DATABASE_URL` —
   in-memory fallback c явным warning.
4. **`docker/postgres-init.sql` + одна правка в `docker-compose.yml`** —
   init-mounted `CREATE DATABASE forge` (идемпотентен, только свежий volume).
5. **go.mod/go.sum**: добавлен `github.com/jackc/pgx/v5 v5.13.0`
   (+pgpassfile/pgservicefile/puddle). Замечание архитектору: pgx был
   заявлен разрешённым, но строк в go.mod/go.sum не было; добавил
   минимальным `go get` (без tidy), отдельным коммитом `9cf13c3`.
   `go.temporal.io/api` использован уже присутствующей косвенной зависимостью.

## Проверено командами (git-bash, Go 1.27.5)

- `go build ./... && go vet ./...` — чисто; `gofmt -l ./cmd ./internal` — пусто
  (рабочее дерево приведено к LF: `core.autocrlf=false`, иначе gofmt флагает
  весь скелет из-за CRLF-чекаута — трогать содержимое чужих файлов не потребовалось).
- `go test ./...` — зелёно (api, domain, llm, registry).
- `go test ./internal/registry/ -v` без БД: unit PASS, integration **SKIP**.
- Интеграция на живой БД (инфра `forge` от integrator'а, порт 5433):

  ```
  DATABASE_URL=postgres://temporal:***@127.0.0.1:5433/forge?sslmode=disable \
    go test ./internal/registry/ -run Integration -v
  --- PASS: TestIntegrationPostgresRoundTrip (0.43s)
  --- PASS: TestIntegrationPostgresMigrationReapply (0.03s)
  PASS
  ```

  (в acceptance-строке PLAN пароль redacted как `***`; фактический dev-пароль
  — `temporal`, сверено с compose-дефолтами `FORGE_PGW`.)
- Смоук на живом контуре (`go run ./cmd/api` + curl):

  ```
  $ curl -s http://localhost:8090/healthz
  {"service":"forge-api","status":"ok"}

  $ curl -s -X POST localhost:8090/api/tasks -H 'Content-Type: application/json' \
      -d '{"brief":"landing for cafe Par","kind":"landing"}'
  {"run_id":"forge-run-4fe0f690864c","status":"received",
   "task_id":"4fe0f690864c","workflow_run_id":"01a2aa01-19ae-7dec-ae3b-539ab435c2dc"}

  $ curl -s localhost:8090/api/tasks
  {"count":1,"tasks":[{"task":{"id":"4fe0f690864c",
    "brief":"landing for cafe Par","kind":"landing",
    "created_at":"2026-12-25T00:42:08.471503+03:00"},
    "status":"received","run_id":"forge-run-4fe0f690864c"}]}

  $ curl -s localhost:8090/api/runs/forge-run-4fe0f690864c
  {"run_id":"forge-run-4fe0f690864c","temporal":{"status":"Running",
    "workflow_type":"ForgePipeline","start_time":"2026-12-24T21:42:08Z",
    "history_length":2}}

  $ curl -s localhost:8090/api/runs/forge-run-does-not-exist   # → 404
  {"error":"unknown run (not in Temporal, not in registry)","run_id":"forge-run-does-not-exist"}
  ```

  Run виден в Temporal UI (localhost:8080, HTTP 200) как `forge-run-4fe0f690864c`,
  тип `ForgePipeline`, статус Running; в Postgres `forge` — таблицы
  `tasks/run_outcomes/stage_runs/decisions/pending_approvals/schema_migrations`,
  строка задачи с статусом.

## Что НЕ пройдёт приёмку как написано (блокеры вне WP-1)

1. **«workflow на стадии Score» не достигается**: `go run ./cmd/worker`
   **паникует при регистрации активностей** — баг скелета (замороженные файлы):

   ```
   panic: method RunWorkspace of : expected function second return value
     to return error but found string
   ... RegisterActivity ... main.go:43
   ```

   `activities.Forge.RunWorkspace(string) string` — экспортированный метод,
   `w.RegisterActivity(struct)` регистрирует ВСЕ экспортированные методы и
   требует `error` вторым значением. чинится архитектором/WP-5: сделать
   `runWorkspace` неэкспортируемым (или регистрировать точечно). До фикса
   workflow остаётся на «pending workflow task» (history_length=2), стадии не
   стартуют. WP-9 e2e этим же будет блокирован.
2. **Temporal в закоммиченном `docker-compose.yml` не поднимался**:
   `auto-setup:1.29.7` требует `POSTGRES_SEEDS` (сервис temporal задаёт
   только `DB_HOST/DB_USER/DB_PWD`) → контейнер exit(1)
   (`POSTGRES_SEEDS env must be set if DB is postgres12`). Предлагаемый
   патч архитектору — в environment temporal добавить:
   `POSTGRES_SEEDS=postgres`, `POSTGRES_USER=${FORGE_PG_USER:-temporal}`,
   `POSTGRES_PWD=${FORGE_PGW:-temporal}`. До freeze инфры поднимал своим
   overlay'ом вне репозитория; сейчас стек ведёт integrator — проверить,
   что его вариант это учитывает (у меня временный override в scratch, в репо
   не попадал).
3. **`docker/postgres-init.sql` срабатывает только на свежем volume**; на
   существующем `forge_pgdata` БД создана вручную:
   `docker compose -p forge exec postgres psql -U temporal -c 'CREATE DATABASE forge'`.

## Ограничения / решения

- Методы сверх `Registry` (`ListTasks`, `GetRun`, `DeleteTask`,
  `EnqueuePending`) живут на конкретном типе — интерфейс заморожен; у
  api-фолбэка Mem те же read-методы через обёртку `memStore` (`registry.go`
  не тронут). `EnqueuePending` на Postgres упрощает жизнь WP-7.
- `task_id` в `run_outcomes` выводится из `run_id` срезанием префикса
  `orchestrator.WorkflowIDPrefix` (run id = префикс + task id по контракту).
- Миграции: свой мини-раннер (без новых зависимостей), один транзакт на
  миграцию, учёт в `schema_migrations`.
- gofmt-чистота всей репы требует LF в рабочем дереве (`core.autocrlf=false`
  в worktree); содержимое файлов в git это не касается (blob'ы LF).
