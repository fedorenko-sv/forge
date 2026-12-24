# Forge — план работ (work packages)

Документ для параллельной реализации независимыми агентами. Обязательное
чтение перед стартом: `docs/superpowers/specs/2026-12-24-forge-design.md`
(что строим + settled-решения) и `docs/architecture-review.md` (как строим,
BLOCKER/RISK-меры). Контракты уже в коде — менять их можно только через
архитектора (секция «Заморожено» ниже).

## Правила для всех WP

- Windows/git-bash. Go в PATH: `export PATH="$LOCALAPPDATA/go/go/bin:$PATH"`.
  Нативным утилитам — пути `C:/...`, не `/c/...`. `make` на машине нет — все
  команды ниже сырые.
- **Только локальные коммиты** в `main` (`git -c user.name="fedorenko-sv"
  -c user.email="fedorenko3d@yandex.ru" commit`); push/создание GitHub-репо
  запрещены.
- Ключи только из env. demo-контур обязан работать на `go run ./cmd/mockllm`
  без реальных ключей.
- Каждый WP: перед правкой файла — прочитать его; свои файлы переписывать
  целиком можно, чужие — нет. Свой WP-отчёт: `docs/wps/wp-N-notes.md`
  (что сделано, что проверено командой, известные ограничения — unique-файл,
  конфликтов нет).
- Общие DoD (плюс специфичные ниже):
  1. `go build ./... && go vet ./...` — чисто;
  2. `gofmt -l ./cmd ./internal` — пусто;
  3. `go test ./...` — зелёно (чужие тесты не сломаны);
  4. замороженные файлы не тронуты (см. исключения);
  5. из чужих stub-файлов ничего не удалено; из своего — все `STUB(WP-x)`/`panic("WP-x…")` убраны.
- Проверка Инфра (нужна большинству WP):
  `docker compose up -d postgres temporal temporal-ui prometheus chromium`
  (из корня; Docker Desktop должен работать). Быстрая замена temporal-части:
  `temporal server start-dev --db-filename "$LOCALAPPDATA/temporal-dev.db"`
  (нативный CLI, UI :8233).
- Порты: Temporal 7233, Temporal UI 8080, Postgres-на-хосте 5433, Prometheus
  9090, CDP 9222, forge-api 8090, webui 8091, worker-metrics 9102, static 8095,
  mockllm 8999. (Обоснование — architecture-review R5.)

### Заморожено (правка — только через архитектора; WP-исключения помечены)

| Путь | Почему |
|---|---|
| `go.mod`, `go.sum` | конфликты; новую зависимость запросить в wp-N-notes.md, мержит архитектор |
| `internal/domain/**` | контракты стадий, лимит payload |
| `internal/orchestrator/workflow.go`, `activities.go` | durable-мозг и контракт активностей |
| `internal/config/config.go` | единая env-карта |
| `internal/registry/registry.go` (интерфейс), `internal/approval/queue.go` (интерфейс Queue/Item), `internal/browser/contract.go` | швы между WP |
| `cmd/worker/main.go` | кроме WP-8 (2–3 строки interceptor) |
| `cmd/webui/main.go` | кроме WP-7 (1 строка очереди) |
| `docker-compose.yml` | кроме WP-1 (init-скрипт Postgres) |
| `Makefile`, `.golangci.yml`, `.github/**` | кроме WP-9 (ci.yml) |

### Чеклист детерминизма workflow-кода (для WP-3 и всех, кто тронет orchestrator)

Никаких: `time.Now()`/`time.Sleep` (только `workflow.Now/Sleep`), `math/rand`,
goroutine/каналов вне workflow-примитивов, карты без сортировки при обходе,
глобальной мутации, сети/диска/БД. IO — только за `orchestrator.Activities`.
Единственный детектор — replay-тесты в test environment (WP-3 их и держит).

## Таблица WP

| WP | Тема | Размер | Зависимости | Волна |
|---|---|---|---|---|
| WP-1 | API + реестр Postgres | 3–4 ч | скелет | 1 |
| WP-2 | OpenAI-клиент + mockllm | 2–3 ч | скелет | 1 |
| WP-3 | Текстовые стадии + replay-тесты workflow | 3–4 ч | скелет (llm-контракт готов) | 1 |
| WP-4 | MCP browser server (go-rod) | 3–4 ч | скелет + compose chromium | 1 |
| WP-5 | Scaffold + codegen (Codex CLI) + deploy | 4 ч | скелет | 1 |
| WP-6 | QA-судья: MCP-клиент + промпты + verdict | 3 ч | скелет; интеграция — после WP-4/5 | 2 |
| WP-7 | Approval: pg-очередь + web + Telegram | 3–4 ч | скелет; полный контур — после WP-1 | 2 |
| WP-8 | Метрики + run report | 3–4 ч | скелет; качество отчёта — после WP-1..6 | 2 |
| WP-9 | E2E + README-кейс + kill-демо | 3 ч | все | 3 |

Порядок мержа (после зелёного DoD каждого): 1 → 2 → 4 → 5 → 3 → 6 → 7 → 8 → 9.
На сборке после каждого мержа: `go build ./... && go test ./...`.

---

## WP-1 — API Gateway + реестр Postgres (3–4 ч)

**Владеет:** `cmd/api/**`; `internal/registry/postgres.go`,
`internal/registry/*_test.go`, `internal/registry/migrations/**`;
одна правка в `docker-compose.yml` (init-скрипт создания БД `forge`).
**Цель:** приём заявок и читаемая проекция состояния.

- `POST /api/tasks {brief,kind}` → `registry.PutTask` +
  `client.StartWorkflow`: ID `orchestrator.WorkflowIDPrefix+"-"+taskID`,
  `WorkflowIDReusePolicy: REJECT_DUPLICATE`, args `domain.WorkflowInput`
  (лимиты циклов — из конфига по умолчанию, зашить 2/2 через константы workflow).
  Ошибки старта → транзакционная отмена записи таска.
- `GET /api/tasks`, `GET /api/runs/{run_id}` (Temporal Describe + реестр;
  Temporal — истина, расхождение не чиним, показываем), `GET /healthz`.
- `PostgresRegistry` — upsert по PK схемы `schema.sql` (идемпотентность, R4);
  `CREATE DATABASE forge` через init-mounted `docker/postgres-init.sql`.
- **Приёмка (git-bash, infra up):**
  - `go test ./internal/registry/... -v` (unit + integration; integration
    скипается без `DATABASE_URL`, с ним — проходит);
  - `DATABASE_URL=postgres://temporal:***@localhost:5433/forge?sslmode=disable go test ./internal/registry/ -run Integration`
  - `go run ./cmd/api` + другой сессией:
    `curl -s -X POST localhost:8090/api/tasks -H 'Content-Type: application/json' -d '{"brief":"landing for cafe Par","kind":"landing"}'`
    → 200 c `task_id`/`run_id`; в Temporal UI (`localhost:8080`) виден
    `forge-run-…` на стадии Score (стабы).
- **DoD:** общие + все ручные проверки прогнаны, вывод curl в wp-1-notes.md.

## WP-2 — OpenAI-клиент и mockllm (2–3 ч)

**Владеет:** `internal/llm/openai.go`, `internal/llm/openai_test.go`,
`cmd/mockllm/**`. `schemaout.go` (цикл repair) не трогать — он рабочий, есть тесты.
- `OpenAIChat.Chat`: POST `{base}/chat/completions`, Bearer, ctx-timeout,
  маппинг ошибок (4xx — permanent, не ретраить: обёртывать в
  `temporal.NewNonRetryableApplicationError`; 5xx/сеть — обычная ошибка,
  ретраит workflow). Vision: `content`-parts с `data:` URI из `ImageRef.Path`.
  Нет `usage` → chars/4, `Estimated=true` (R7). `JSONMode` → `response_format`.
- mockllm: сохранить контракт маркеров `FORGE_STAGE:<stage>` (от него зависят
  фикстуры); добавить поведение по флагу env: `MOCKLLM_BAD_SCHEMA=N` — первые
  N ответов битые по схеме (проверка repair-цикла живым прогоном).
- **Приёмка:** `go test ./internal/llm/... -v` (httptest-сервер: happy,
  usage-missing→estimated, 4xx→non-retryable, vision parts); живой smoke:
  `go run ./cmd/mockllm` + `go test ./internal/llm -run Live -tags live` или
  curl-пример в notes.

## WP-3 — Текстовые стадии + replay-тесты workflow (3–4 ч)

**Владеет:** `internal/activities/text.go`, `internal/activities/text_test.go`,
`internal/orchestrator/workflow_test.go`, `internal/activities/factory_test.go`.
- Score/Plan/Spec: промпты (RU/EN по вкусу, начинаются с `FORGE_STAGE:<stage>`)
  → `llm.Structured` на `Deps.Chat`; `Spec` обязан учитывать `Feedback`
  (reject-раунд) и заполнять `FeedbackApplied`; cost из usage.
  Промпты — константами в этот же файл или `prompts/`-подкаталог своего авторства
  (`prompts/score.md` и т.д. — ваши новые файлы).
- replay-тесты `testsuite.TestWorkflowEnvironment` c моками `Activities`:
  happy path → `StatusDone`; QA-fail→regen (счётчик в=out.AutoRegens, spec НЕ
  перевызывается при авто-регене); QA-лимит → `StatusFailedQA`; approve-сигнал;
  reject с фидбеком → второй вызов Spec непустым Feedback; лимит rejectов →
  `StatusFailedExhausted`; агрегат `RunOutcome.Cost`.
- Тесты на живом контуре НЕ нужны (network-free).
- **Приёмка:** `go test ./internal/orchestrator/... ./internal/activities/... -v`.

## WP-4 — MCP browser server (3–4 ч)

**Владеет:** `cmd/mcpbrowser/**`, `internal/browser/server.go`,
`internal/browser/session*.go`, их тесты. Типы инпутов в `cmd/mcpbrowser/main.go`
— имена инструментов/полей контракты WP-6; расширяй, не переименовывай.
- go-rod `rod.Connect(cfg.BrowserWS)` к compose `chromium`; сессии по
  `session_id`(=run_id) с idle-TTL 10 мин и `close`; ошибка истёкшей сессии —
  явная (R3). `screenshot` пишет PNG в `<WORKSPACE_ROOT>/<run_id>/qa/`
  (атомарно, имя санитизировать — path jail) и возвращает sha256/size.
  `console_errors` из go-rod console hook. `--http :9101` streamable HTTP
  (дефолт для интеграции) + stdio-режим.
- **Приёмка:** `go test ./internal/browser/... ./cmd/mcpbrowser/... -v`
  (юниты: jail, TTL, идемпотентный close); смоук c compose-хромом (skip если
  9222 недоступен, тег `cdp`): navigate→screenshot→файл на диске. Ручная
  проверка вывода `tools/list` (MCP inspector или скрипт) — лог в notes.

## WP-5 — Scaffold + codegen + deploy (4 ч)

**Владеет:** `scaffold/landing/**` (новый шаблон-заготовка: чистые
HTML/CSS/JS, минимум, RU-копирайт-плейсхолдеры), `internal/activities/codegen.go`,
`internal/sandbox/**` (workspace.go, codex.go, static.go, тесты).
- workspace: `internal/sandbox.Workspace` — prepare(runID) = копирование
  scaffold в `<root>/<runID>/artifact` (перезапись при ре-генерации),
  helpers для FileRef (sha256, rel path, size).
- codex runner: docker run образа с Codex CLI (задание на свой OpenAI-совместимый
  endpoint из cfg; кастомный provider по образцовой конфигурации, секреты —
  только env-файл контейнера, network изоляция sandbox), volume-run-timeout,
  **heartbeat каждые 10–15 с** с прогрессом (B2). Флаг `FORGE_CODEGEN_FAKE=1`:
  копировать scaffold + подмешать changes из простого паттерна (контур e2e/CI
  без Codex), путь fake-реализации — тот же Activity-контракт.
- deploy: раздать `.../artifact` на `cfg.DeployStaticAddr` префиксом `/<run_id>/`
  (встроенный `http.FileServer`, path jail). Идемпотентен для re-deploy. Сервер —
  singleton на процесс воркера, ленивый старт внутри первой `Deploy` (в
  `cmd/worker/main.go` не лезть — он заморожен); `Deps` не меняется.
- **Приёмка:** `go test ./internal/sandbox/... -v` (prepare-копия; fake-codegen;
  static server serves jail-путь; sha256). Ручной smoke fake-путом с живым
  worker: curl `localhost:8095/<run>/index.html` — 200 (html из scaffold).

## WP-6 — QA-стадия: MCP-клиент + LLM-судья (3 ч)

**Владеет:** `internal/activities/qa.go`, `internal/browser/mcpclient.go`,
`internal/qa/**`, `prompts/judge.md`.
- `browser.MCPClient` поверх MCP SDK (`mcpclient.StreamableClient` к
  mcpbrowser) реализует `browser.Client` (контракт frozen).
- Стадия: Open→пройтись по mandatory criteria (navigate, click/fill по
  разумным селекторам scaffold, screenshot каждого состояния)→собрать
  evidence→`llm.Structured` судья (`JudgeModel`, сообщения со `ImageRef`,
  выход `QAVerdict`; summary+checks по каждому criterion; PASS только если
  все mandatory прошли — финальная сверка кодом, не на веру модели)→Close
  (defer; heartbeat между чек-пунктами, B2).
- **Приёмка:** `go test ./internal/qa/... ./internal/browser/... ./internal/activities/... -v`
  (судья на фикстурах: pass/fail/битый JSON→repair-цикл; budget-тест
  QAReport); интеграционная проверка — в WP-9.

## WP-7 — Approval-контур: очередь + web + Telegram (3–4 ч)

**Владеет:** `internal/approval/registryqueue.go`, `internal/approval/*_test.go`,
`internal/approval/telegram.go`, `cmd/webui/handlers_approval.go`,
одна строка в `cmd/webui/main.go` (`queue: approval.NewMem()` → конструктор из
cfg+registry), `internal/activities/notify.go` (только если нужна инъекция
registry-очереди — через Deps, сигнатуры те же).
- RegistryQueue поверх `registry.Registry` (pending_approvals; общий для api/
  webui/worker процессов — то есть нужен WP-1 для боевого контура, но юнит-слой
  писать против интерфейса и `registry.Mem`).
- Отправка решения: `temporal.Client.SignalWorkflow(runID, "",
  orchestrator.SignalApprovalDecided, decision)` — обернуть в свой `Sender`
  интерфейс для моков; повторное решение → уже решено, сигнал не шлём (R8).
- Telegram: `github.com/go-telegram/bot`, long polling, inline-кнопки
  approve/reject (reject собирает feedback сообщением), whitelist по
  `TELEGRAM_ALLOWED_CHAT_ID` (env, свой ключ добавить запросом архитектору
  или читать os.Getenv напрямую — env-карту не ломать).
- **Приёмка:** `go test ./internal/approval/... -v` (идемпотентность, sender-мок,
  telegram update→decide c подставленным transport); web-часть: ручная проверка
  в живом контуре (описание + скриншот-лог в notes; без WP-1 — через Mem).

## WP-8 — Метрики + run report + OTel-трейсы (3–4 ч)

**Владеет:** `internal/metrics/**` (register + activity-interceptor),
`internal/tracing/**` (+ запрос архитектору на `go.temporal.io/sdk/contrib/opentelemetry`),
`internal/report/**` (+тесты, фикстуры истории в `internal/report/testdata/`),
`cmd/webui/handlers_report.go`, `cmd/webui/handlers_metrics.go`, правка
worker.Options (interceptors + tracing) — исключение в `cmd/worker/main.go`.
- Interceptor: длительность стадии (histogram, labels stage/status), попытки
  (counter), `forge_run_cost_rubles`, runs_total — метрики из
  `metrics.*`-констант; activity.GetInfo.Attempt → точные попытки в реестр
  (заодно лечит отсутствие attempt в workflow, см. комментарий runStage).
- Трейсы (design comp.6): `tracing.Setup` — sdktrace TracerProvider + OTLP
  gRPC exporter (endpoint из env, стандарт OTel), интерцепторы
  contrib/opentelemetry (workflow+activity) → воркер; collector поднимается
  `docker compose --profile otel up -d` (span'ы в stdout collector-а —
  достаточно для демо, jaeger опционально). Проверка: прогон с включённым
  профилем → в логе collector видны trace-id прогона и spans стадий.
- Report.Builder: `DescribeWorkflowExecution` + history events (через
  `GetWorkflowHistory`), разбор activity scheduled/started/result в
  `report.Report`; скриншоты — FileRef→`/files/<run>/<rel>`; страница
  `/runs/{run_id}`, файл-сервер с path jail под `cfg.WorkspaceRoot`.
  Метрики-страница: проксировать/распарсить worker /metrics (текстовый формат).
- **Приёмка:** `go test ./internal/metrics/... ./internal/report/... -v`
  (после прогонов стабов worker :9102/metrics содержит `forge_stage_duration`;
  фикстура истории → полный отчёт прогона из 7 стадий).

## WP-9 — E2E, kill-демо, README-кейс (3 ч)

**Владеет:** `test/e2e/**` (tag `e2e`), `README.md`, `docs/demo.md`,
`.github/workflows/ci.yml`, `scripts/e2e_up.sh`.
- Сценарий e2e (mockllm + fake-codegen + Mem-очередь допустим, если без PG;
  но прогон через полный compose-контур предпочтителен): POST task → дождаться
  awaiting_approval → signal approve через test temporal client →
  RunOutcome.Status=done; отдельный тест: reject→round-2; отдельный:
  `taskkill`/`docker kill` воркера посреди fake-codegen → ≤45 с (heartbeat)
  run продолжается (B2-контракт в железе).
- README: RU+EN, диаграмма (mermaid), быстрые шаги (compose up → go run worker
  → api → mockllm → curl), таблица метрик фактического прогона (взять из
  mockllm-прогона: токены, попытки, длительности), честная сноска «mock-контур».
- **Приёмка:** `go test -tags e2e ./test/e2e/... -v` зелёно на живом контуре;
  CI-файл синтаксически валиден (actionlint, если поставлен — иначе yaml-lint
  через `python -c 'import yaml'`).

---

## Карты в руки (что уже готово к использованию)

- `go build/vet/test`, `gofmt` — зелёно на скелете.
- `cmd/mockllm` — живой OpenAI-совместимый сервер (проверен curl-ом).
- `llm.Structured` — рабочий repair-цикл (тесты есть).
- Workflow, сигналы, retry/heartbeat-политики — в `internal/orchestrator/workflow.go`.
- `docker-compose.yml` проходит `docker compose config`; команды запуска —
  в Makefile и architecture-review §R5.

## Риски плана

- WP-5 (Codex в контейнере) — единственный WP с реальной внешней
  неопределённостью; fake-флаг обязан покрыть e2e, чтобы WP-9 не блокировался.
- Telegram-часть WP-7 без токена проверяется только моками — принять как есть,
  живая проверка в день, когда есть бот.
- Временные метки StageRun из workflow идут от `workflow.Now` (таймстейм
  Temporal), из интерсептора WP-8 — wall clock; отчёту брать интерсепторные
  (источник — реестр), в notes это отметить.
