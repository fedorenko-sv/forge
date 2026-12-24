# WP-8 — Метрики + run report + OTel-трейсы: отчёт

## Что сделано

### Метрики (`internal/metrics/`)
- `metrics.go` — канонические коллекторы на default-регистре (имена строго из
  констант пакета): `forge_stage_duration_seconds` (histogram, labels
  stage/status, бакеты до 900 с под codegen/QA), `forge_stage_attempts_total`,
  `forge_llm_tokens_total` (labels stage/direction/estimated),
  `forge_run_cost_rubles` (summary, label task_kind), `forge_runs_total`
  (label status). `Serve` (:9102) не тронут.
- `interceptor.go` — `Interceptors` (`metrics.New` / `metrics.ForWorker`):
  worker-interceptor (`interceptor.WorkerInterceptor`, SDK v1.53 — единый
  хук, не отдельные activity/workflow-списки).
  - Activity: длительность попытки (wall clock), attempts counter (каждая
    попытка увеличивает счётчик — ретраи видны), токены из контрактов
    результатов (типизированный switch + JSON-probe fallback), и — главное —
    `StageRun{Attempt: activity.GetInfo().Attempt}` c wall-clock
    StartedAt/EndedAt в реестр (чинит отсутствие attempt из workflow, см.
    комментарий `runStage`). Запись реестра — через
    `context.WithoutCancel` (ctx активности уже отменён при фейле).
  - Workflow: по завершении — `runs_total{status}` и
    `forge_run_cost_rubles{task_kind}`; дедуп по `runID|status` (реплеи
    пересчитывают результат — не двойной счёт). Ограничение: дедуп живёт в
    процессе воркера; рестарт воркера может пересчитать завершённый ранее
    прогон (принятая аппроксимация, отмечено в коде).
  - `ForWorker` берёт `DATABASE_URL → registry.NewPostgres`, без него — Mem
    (dev). В `cmd/worker/main.go` (заморожен, исключение WP-8) — ровно
    правка `worker.Options.Interceptors` (процессор-цепочка: metrics +
    tracing), ~5 строк.

### Трейсинг (`internal/tracing/`) — ДЕЛАЛСЯ ЧАСТИЧНО, см. блокер ниже
- `tracing.Setup(log) ([]interceptor.WorkerInterceptor, Config)` — при пустом
  `OTEL_EXPORTER_OTLP_ENDPOINT` чистый no-op (дефолт); при выставленном —
  предупреждение и пустая цепочка (воркер не падает из-за observability).
- Полная OTLP-реализация (sdktrace TracerProvider + otlptracegrpc +
  contrib NewActivityTracer/NewWorkflowTracer, `service.name=forge-worker`)
  лежит в `otlp_on.go` за build-тегом `otlp`; дефолтный билд —
  `exporter_off.go`.

> **БЛОКЕР (запрос архитектору, go.mod заморожен).** В ТЗ WP было сказано,
> что otel-стек «pre-required», но фактически его в go.mod/go.sum нет:
> `grep opentelemetry go.sum` = 0, и в main после мержей тоже. Просьба
> добавить и прогнать tidy:
> - `go.opentelemetry.io/otel`
> - `go.opentelemetry.io/otel/sdk`
> - `go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc`
> - `go.temporal.io/sdk/contrib/opentelemetry`
> После этого воркер собирается с `-tags otlp` и `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317`,
> трейсы пойдут в collector-профиль (`docker compose --profile otel up -d`
> профиль в compose есть, я его не поднимал — инфра заморожена; проверка
> span-ов в логе collector не выполнялась).

### Report (`internal/report/`)
- `history.go::BuildFromEvents` — чистый парсер списка событий истории:
  секция на каждый ActivityTaskScheduled (повторы codegen-регенов видны
  отдельными секциями), attempts по ActivityTaskStarted (ретраи сворачиваются
  в одну секцию), scheduled/started(first/last)/completed →
  duration последней попытки, статусы succeeded/failed/timed_out/running,
  вход/выход из payload'ов (JSON, B1), summary по домен-контрактам
  (score/summary/verdict.summary/base_url/queue-id), поиск всех FileRef
  (`rel_path`) в output → `Media[rel] = /files/<run_id>/<rel>`; санитайз
  rel_path (traversal отклоняется). Терминальные события workflow →
  status/outcome/cost/regens/rejects/BaseURL/ErrorNote.
- `TemporalBuilder` — GetWorkflowHistory. **Важная находка live:** на этом
  build Temporal фильтр `CLOSE_EVENT` возвращает только терминальное событие
  (проверено пробом: 1 из 52 событий), поэтому используется `ALL_EVENT`
  (отдельный коммит с фиксом и комментарием).
- `StubBuilder` (на него ссылается замороженный `cmd/webui/main.go`) теперь
  рабочий: лениво диалит Temporal из env-конфига once на процесс.
- Фикстура истории `testdata/history_7stages.json` (protojson, 7 стадий +
  транзиентный фейл Codegen с ретраем + FileRef-скриншоты) — генерируется
  `FORGE_W8_FIXTURE=1 go test -run TestFixtureRoundTrip`, тест сверяет
  round-trip и строит полный 7-стадийный отчёт из файла.

### WebUI (`cmd/webui/`)
- `handlers_report.go`: `GET /runs/{run_id}` — server-side страница отчёта
  (статус, бриф, ₽/токены, таблица стадий с попытками/длительностями,
  раскрывающиеся input/output, миниатюры QA-скриншотов, ссылка на
  /metrics-status); a.report перепривязывается к общему temporal-клиенту
  (main.go не тронут). `GET /files/{run_id}/{rel…}` — раздача файлов
  воркспейса: runID whitelist-regex + запрет `..`, релатив-чистка с
  отклонением выхода за run-дир, финальная проверка префикса
  `cfg.WorkspaceRoot`; content-type по расширению, ServeContent (range).
- `handlers_metrics.go`: `GET /metrics-status` — скрейпит worker
  `/metrics` (3 с таймаут), парсит text exposition, оставляет forge_*
  (bucket'ы режет), RU-подписи канонической поверхности, авто-refresh 5 с;
  `GET /metrics-raw` — сырой проксированный текст для curl.

## Что проверено командой

Юнит/акцепт (git-bash, оффлайн):
```
$ go test ./internal/metrics/... ./internal/report/... -v   # зелёно
   metrics: activity-интерцептор (метрики+токены+attempt-строка реестра,
   failed-путь), workflow-интерцептор (runs_total ровно 1 при реплеях,
   cost summary), extractCost/taskKind; тесты на temporal test env.
   report: фикстура → полный отчёт 7 стадий, round-trip json, живой парсер,
   running/failed histories, cleanRel.
$ go test ./internal/tracing/... ./cmd/webui/...            # зелёно
   (jail юнит + e2e traversal, страница /runs из stub-builder, metrics
   page с httptest-worker, состояние "worker недоступен")
$ go build ./... && go vet ./...                            # чисто
$ gofmt -l ./cmd ./internal                                 # пусто (моя часть)
$ go test ./...                                             # весь репозиторий зелёно
```

Live (инфра: temporal :7233, prometheus :9090, postgres :5433):
```
$ WORKSPACE_ROOT=... FORGE_CODEGEN_FAKE=1 DATABASE_URL=... go run ./cmd/worker
$ docker exec forge-temporal-1 temporal workflow start --address temporal:7233 \
    --type ForgePipeline --task-queue forge --workflow-id forge-run-wp8-demo \
    --input '{"task":{"id":"wp8-demo","brief":"landing for cafe Par","kind":"landing"},...}'
$ docker exec forge-temporal-1 temporal workflow signal ... --name approval.decided \
    --input '{"approved":true,"decided_by":"wp8-live",...}'
curl :9102/metrics → forge_stage_duration_seconds_count{stage="Score..RequestApproval",status="succeeded"} ×7,
  forge_stage_attempts_total ×7, forge_llm_tokens_total (Score/Plan/Spec in|out),
  forge_runs_total{status="done"} 1, forge_run_cost_rubles_sum{task_kind="landing"} 0.591
curl :9090/api/v1/query forge_stage_duration_seconds_count / forge_runs_total /
  forge_run_cost_rubles_sum / rate(forge_llm_tokens_total[5m]) — все серии видны
  в Prometheus (job=forge-worker, инстанс host.docker.internal:9102)
psql stage_runs: 14 строк (2 прогона × 7 стадий), attempt=1, статус, wall-clock timestamps
go run ./cmd/webui:
  GET /runs/forge-run-wp8-demo → 200, все 7 стадий, «cafe Par», 0.59 ₽, base_url
  GET /files/forge-run-wp8-demo/artifact/index.html → 200 text/html
  traversal: "/../", "/artifact/../../", "%2e%2e" → 404/403/307→404, ни один не прочел чужой файл
  GET /metrics-status → 200, forge_* таблицы; /metrics-raw → текст
```

## Известные ограничения
1. OTel-экспортёр не в go.mod — трейс-демо ждёт мержа зависимостей (см.
   блокер выше); вся остальная часть трейсинга (Setup-контракт, тег-variant)
   готова.
2. Дедуп `runs_total`/cost живёт в процессе воркера: рестарт воркера может
   повторно засчитать уже завершённый прогон (в коде отмечено).
3. Времена StageRun из интерсептора — wall clock; workflow пишет workflow
   clock. Отчёт строится по истории Temporal (EventTime = wall clock сервера)
   — согласовано с риском «wall clock vs workflow clock» из PLAN.
4. `metrics.ForWorker` создаёт свой коннект Postgres; когда архитектор
   переведёт `activities.Deps.Registry` на PostgresRegistry в main.go, стоит
   пробросить один общий экземпляр в интерцептор (main.go заморожен, я не
   трогал дальше исключения).
5. Collector-профиль не поднимал (инфра заморожена, «integrator-managed»);
   после мержа otel-зависимостей проверка span-ов = `--profile otel up` +
   worker с `-tags otlp` + env endpoint.
6. Страница `/metrics-status` — компактная замена Grafana по доковому
   «на усмотрение билдера»; история >страницы у Temporal неpaged-тестирована
   (контракт B1 держит историю маленькой; итератор SDK пагинацию делает сам).
