# Forge — durable LLM-конвейер с QA-гейтами

**RU:** self-hosted агентный конвейер на Go: заявка проходит путь
*скоринг → план → спецификация → кодогенерация → изолированный деплой →
браузерный QA с LLM-судьёй → очередь человеческих approval → отчёт с полной
историей и стоимостью*. Оркестрация — **Temporal (durable execution)**: прогон
переживает падение процесса, лимиты API и суточное ожидание человека; каждый
шаг имеет ретраи, heartbeat, таймауты и запись в историю.

**EN:** a self-hosted agentic pipeline in Go. One order flows
*score → plan → spec → codegen → jailed static deploy → browser QA with an
LLM judge (screenshots as evidence, verdict re-computed in code) → human
approval queue (web + Telegram) → run report with per-stage cost*. The backbone
is **Temporal durable execution** — not an in-memory python demo loop: kill a
worker mid-generation and the same run resumes on another worker in ≤ 45 s
(heartbeat contract, proven by an executable test, not a slide).

Чем это отличается от agent-демо: состояние живёт в журнале Temporal и Postgres,
а не в памяти процесса; каждая стадия — типизированный контракт со схемой,
bounded-ретраями и метриками; качество измеряется (p-длительности, попытки,
₽/прогон), а не «работает/не работает». Дизайн и приёмки:
[`docs/superpowers/specs/`](docs/superpowers/specs/2026-12-24-forge-design.md),
[`docs/PLAN.md`](docs/PLAN.md), отчёты пакетов — [`docs/wps/`](docs/wps/).

## Архитектура

```mermaid
flowchart LR
  subgraph API
    A[cmd/api :8090\nPOST /api/tasks]
  end
  subgraph Temporal["Temporal (durable engine) :7233"]
    W[ForgePipeline workflow\nretry / heartbeat / signals]
  end
  subgraph Worker["cmd/worker (N процессов)"]
    S1[Score / Plan / Spec\nllm.Structured + repair-цикл]
    S2[Codegen\nCodex CLI в docker | fake]
    S3[Deploy\n jailed static :8095]
    S4[BrowserQA\n MCP walk + LLM-судья]
    S5[RequestApproval\n → pg-очередь]
  end
  subgraph Side["боковые процессы"]
    M[cmd/mockllm :8999\nOpenAI-compatible]
    B[cmd/mcpbrowser :9101\ngo-rod → chromium CDP :9222]
    UI[cmd/webui :8091\n/approvals /runs /metrics-status]
    TG[cmd/tgbot\nTelegram approval]
  end
  PG[(Postgres :5433\nреестр, approval-очередь,\nstage_runs)]
  PROM[(Prometheus :9090\nforge_* метрики)]

  A -->|ExecuteWorkflow| W
  W <--> S1 & S2 & S3 & S4 & S5
  S1 & S4 -.LLM.- M
  S2 --> S3
  S4 -->|MCP streamable HTTP| B
  S5 --> PG
  UI -->|approval.decided signal| W
  TG --> W
  W --> PG
  W -.metrics.- PROM
```

Инфраструктура: `docker-compose.yml` (Temporal + Postgres + Prometheus +
headless-chromium). Воркеры — сколько угодно процессов: переживают рестарт,
dead worker обнаруживается heartbeat-таймаутом за ~30 с.

## Быстрый старт (git-bash / Linux / macOS)

```bash
# 0) требования: Docker Desktop, Go 1.27+, docker compose
export PATH="$LOCALAPPDATA/go/go/bin:$PATH"   # Windows/git-bash

# 1) инфра
docker compose up -d postgres temporal temporal-ui prometheus chromium
# (БД `forge` создаётся docker/postgres-init.sql на свежем volume)

# 2) весь контур одной командой (mockllm → mcpbrowser → worker → api → webui)
scripts/e2e_up.sh

# 3) заявка
curl -s -X POST localhost:8090/api/tasks \
  -H 'Content-Type: application/json' \
  -d '{"brief":"лендинг для кофейни «Пар»","kind":"landing"}'
# → {"task_id":"…","run_id":"forge-run-…","workflow_run_id":"…"}

# 4) approval: открыть http://localhost:8091/approvals → «Одобрить»
#    и увидеть отчёт: http://localhost:8091/runs/<run_id>
```

Ручной вариант (по одному процессу — как в Makefile): `go run ./cmd/mockllm`,
`go run ./cmd/mcpbrowser -http :9101`,
`FORGE_CODEGEN_FAKE=1 DATABASE_URL=postgres://temporal:***@127.0.0.1:5433/forge?sslmode=disable \
 FORGE_DEPLOY_BASE_URL=http://host.docker.internal:8095/ go run ./cmd/worker`,
`go run ./cmd/api`, `go run ./cmd/webui`.
Ключей для демо-контура не нужно: LLM — локальный `cmd/mockllm`
(OpenAI-совместимый, фикстуры по маркерам `FORGE_STAGE:*`), кодогенерация —
`FORGE_CODEGEN_FAKE=1`. Про реальный LLM/Codex — env-карта `internal/config`.

Примечание Docker Desktop: chromium живёт в контейнере и не видит
`localhost` хоста, поэтому для настоящего QA-обхода деплой публикуется по
`FORGE_DEPLOY_BASE_URL=http://host.docker.internal:8095/`.

## E2E и kill-демо

```bash
go test -tags e2e ./test/e2e -v -timeout 30m   # только на живом контуре
```

Сьют поднимает свой полный контур (mockllm, mcpbrowser, worker с
fake-codegen, api, webui на общем Postgres) и прогоняет три сценария:
approve через webui-хендлер, reject с фидбеком → второй раунд → approve через
сырой Temporal signal, и kill-демо: два воркера на изолированной очереди,
hard kill (`TerminateProcess` ≡ `kill -9`) того, кто ведёт Codegen, — контракт
B2 «резюме на другом воркере ≤ 45 с» проверяется и живым логом пережившего
воркера, и постфактум по истории Temporal (attempt 2 = 2-я доставка Codegen,
её event-time = настоящий момент повторной выдачи). Фрагмент фактического
транспорта зелёного прогона (e2e, 2026-12-25 02:07 +03, run
`forge-run-e2ekill-1798153636`):

```text
KILL: kill-worker-2 (pid 252) mid-Codegen (attempt 1 picked it up; 16s window) at 02:07:17.665
kill landed: victim metrics port dark 25ms after Kill() call
RESUME: survivor kill-worker-1 (pid 24348) picked Codegen attempt 2 up 41.057s after kill (observed; contract ≤ 45s)
B2 verified server-side: attempt 2 dispatched 40.546s after kill (heartbeat 30s + backoff 10s ≤ 45s)
then  deploy+QA on survivor → awaiting_approval → approve
final status=done cost=1.095₽ (mock contour)
```

Тот же результат воспроизведён трижды подряд (40.3 / 40.5 / 40.5 с серверного
event-time).

## Метрики фактического прогона

Зелёный прогон `go test -tags e2e ./test/e2e` целиком — 98.4 с, 3/3 PASS
(2026-12-25, Windows + Docker Desktop, реальные Temporal/Postgres/chromium).
Длительности стадий — из истории Temporal каждого прогона; стоимость и
стены — из логов теста.

| сценарий | wall (заявка→done) | стадии (sum-длительности) | попытки | стоимость* |
|---|---|---|---|---|
| approve через webui (`595ab294eea7`) | **3 с** (тест 3.28 с) | Score 0.05 · Plan 0.04 · Spec 0.04 · Codegen 0.08 · Deploy 0.07 · **QA 1.30** · Approval 0.10 с | все 1 | **1.095 ₽** (2900/750 токенов, regens 0) |
| reject → раунд-2 → signal (`53ae15b44e52`) | **5 с** (тест 5.28 с) | раунд-1 как выше; раунд-2: Spec 0.05 · Codegen 0.09 · QA 1.20 · Approval 0.09 с | все 1 | **1.857 ₽** (rejects 1, фидбек дошёл в Spec) |
| kill-демо mid-Codegen (`e2ekill-1798153636`) | **60 с** (тест 64.5 с) | Codegen **57.1 с** = гибель воркера + heartbeat-timeout 30 с + backoff 10 с + 16 с fake-генерации на пережившем; QA 1.41 с | Codegen: 2 (1 сожжена heartbeat-таймаутом) | **1.095 ₽**, final done |

\* **mock LLM контур**: LLM — локальный `cmd/mockllm` (₽ — честная оценка
`chars/4`, не реальная цена API; реальные модели: ≈15–60 ₽/прогон),
кодогенерация — `FORGE_CODEGEN_FAKE=1`. QA-обход настоящий: mcpbrowser →
chromium, реальные скриншоты и verdict-сверка. Хронология «заявка→done»
включает ожидание человека в approve (в тестах — мгновенный клик/сигнал).

## Что внутри репозитория

```text
cmd/api          HTTP gateway: POST /api/tasks, GET /api/runs/{id}   (WP-1)
cmd/worker       Temporal worker: activity-регистрация, метрики      ( WP-8 exception)
cmd/webui        /approvals · /runs/{id} · /metrics-status · /files/ (WP-7/8)
cmd/mockllm      OpenAI-совместимый мок по стадиям FORGE_STAGE:*     (WP-2)
cmd/mcpbrowser   MCP-сервер браузера (go-rod → chromium CDP)         (WP-4)
cmd/tgbot        Telegram-канал approval (inline-кнопки)             (WP-7)
internal/domain  замороженные контракты стадий + payload-лимиты
internal/orchestrator  ForgePipeline: ретраи, heartbeat, HITL-сигналы
internal/activities    стадии: text/codegen+deploy/qa/notify
internal/llm           OpenAI-клиент, repair-цикл structured output
internal/sandbox       workspace jail, Codex/fake runners, static deploy
internal/qa            обход + судья + кодовая сверка вердикта
internal/approval      RegistryQueue, R8-идемпотентный decide, Telegram
internal/registry      Postgres-проекция (upsert по PK), миграции
internal/metrics       forge_* коллекторы + worker-интерцептор
internal/report        реконструкция отчёта из истории Temporal
internal/tracing       OTel-шов (тег otlp)
test/e2e         полный контур: approve / reject-round2 / kill-demo   (WP-9)
docs/            дизайн, план WP, architecture-review, отчёты WP-1..9, demo.md
scripts/e2e_up.sh  one-command контур без compose
```

## Статус пакетов (все смержены в main)

| WP | Тема | Отчёт |
|---|---|---|
| WP-1 | API + реестр Postgres | [wp-1-notes](docs/wps/wp-1-notes.md) |
| WP-2 | OpenAI-клиент + mockllm | [wp-2-notes](docs/wps/wp-2-notes.md) |
| WP-3 | текстовые стадии + replay-тесты | [wp-3-notes](docs/wps/wp-3-notes.md) |
| WP-4 | MCP browser server | [wp-4-notes](docs/wps/wp-4-notes.md) |
| WP-5 | scaffold + codegen + deploy | [wp-5-notes](docs/wps/wp-5-notes.md) |
| WP-6 | QA-судья (walk + judge + reconcile) | [wp-6-notes](docs/wps/wp-6-notes.md) |
| WP-7 | approval: pg-очередь + web + Telegram | [wp-7-notes](docs/wps/wp-7-notes.md) |
| WP-8 | метрики + run report + OTel-шов | [wp-8-notes](docs/wps/wp-8-notes.md) |
| WP-9 | e2e + kill-демо + README-кейс | [wp-9-notes](docs/wps/wp-9-notes.md) |

## English quick facts

- **Durable by construction.** Workflow state is an event journal; workers are
  disposable. Two heartbeat-checked long activities (codegen, QA) get
  retry-on-another-worker in ~30–41 s, asserted by `test/e2e` on real Temporal.
- **Typed stages.** Every stage is a validated struct over `llm.Structured`
  with a bounded repair loop; the QA verdict is *recomputed in code* from
  per-criterion evidence, model output is not trusted blindly.
- **Human-in-the-loop that scales across processes.** The approval queue is a
  Postgres table; web, Telegram bot and raw signals all converge on one
  idempotent decide path (first decision wins).
- **Observable.** Prometheus `forge_*` metrics, per-run report rebuilt from
  Temporal history (stage durations, attempts, screenshots, ₽), OTel seam
  behind `-tags otlp`.
- Costs: one green demo run ≈ 15–60 ₽ on real models (mock contour here costs
  0 and prints estimated usage honestly).

License: TBD (демо-портфолио). Contact: fedorenko3d@yandex.ru.
