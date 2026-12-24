# Архитектурный ревью Forge — как строим

Дата: 2026-12-24. Роль: senior Go / distributed systems. Ревьюю **HOW**; решения
из секции «Решения после builder-check» дизайн-дока не пересматриваются
(fail-маршрутизация, Codex CLI, CDP-браузер, статический артефакт, цена kill,
greenfield) — там я работаю только с реализационными следствиями.

Проверено на реальной машине: Go 1.27.5; `go get` всех зависимостей проходит
(прокси доступны, прокси для Go-модулей не нужен); `temporalio/auto-setup:1.29.7`,
`temporalio/temporal:latest` (CLI-дистрибутив 1.11.x), `temporalio/ui:latest`,
`chromedp/headless-shell`, `postgres:16`, `prom/prometheus:v3` — тянутся из
реестров (проверено `docker manifest inspect`). `go build/vet` скелета — проходят.

## Вердикт

Проект реализуем как спроектирован. Два BLOCKER касаются не «что», а «как»:
(1) браузерные скриншоты нельзя проносить через payloads/историю Temporal —
иначе демо-прогон упрётся в лимиты и история раздуется; (2) обещанная в
демо-сценарии пауза 30 с после `kill` недостижима без heartbeat-политики у
долгих активностей. Оба исправлены в дизайн-доке (правки помечены ниже).
Дальше — RISK-и с обязательными мерами и NIT-и.

---

## BLOCKER

### B1. Скриншоты и артефакты через payload Temporal — нельзя (исправлено в доке)

Лимиты Temporal Service по умолчанию: один payload (input/output/attachment
события) — **2 MiB** (`limit.blobSize`, ошибка на 4 MiB), gRPC-сообщение —
**4 MiB**, история workflow — **50 000 событий / 50 MiB** (по достижении —
терминальная ошибка, continue-as-new не задан). PNG-скриншот после base64 —
1–3 MiB. 10–14 скриншотов QA-стадии, вшитые в activity result, легально не
проходят лимит blobSize и гарантированно раздувают историю; «run report
пересобирается из истории Temporal» в буквальном чтении невыполнимо.

**Контрактное правило (заморожено в `internal/domain`):** через Temporal летают
только компактный JSON-контракт (мягкий бюджет 64 KiB, жёсткий 256 KiB на
activity input/output) и ссылки `FileRef{rel_path, sha256, size, kind}`. Байты —
в workspace прогона на томе, ключённом execution id (том уже в решении про kill).
Run report собирает скриншоты с диска по FileRef. Бюджет — константа
`domain.PayloadBudget` и unit-тест, что ни один canned-контракт его не превышает.

### B2. «Резюме через 30 секунд после kill» требует heartbeat (исправлено в доке)

Temporal замечает смерть воркера по `heartbeatTimeout` (если активность шлёт
heartbeats) либо по `StartToCloseTimeout` (иначе). Долгая codegen-активность без
heartbeat переживает kill воркера «молча» до истечения StartToClose — это минуты,
демо-сценарий («через 30 с продолжается») не сходится.

**Обязательная политика для долгих активностей (codegen, browser_qa):**
`Heartbeat` из цикла runner'а каждые 10–15 с, `HeartbeatTimeout = 30s`,
`StartToCloseTimeout = 15m`, `RetryPolicy.MaximumAttempts = 2`. Heartbeat-details
(`activity.RecordHeartbeat(ctx, progress)`) — счётчик файлов/шагов: после
перезапуска виден прогресс упавшей попытки, аномалия «двойной оплаты LLM» из
решения про kill остаётся видимой в метриках, как и задумано. Короткие LLM-стадии:
StartToClose 2m, без heartbeat.

---

## RISK (с обязательными мерами)

### R1. Детерминизм workflow-кода
Workflow-код исполняется replay'ем; запрещены: `time.Now()`/`time.Sleep`
(только `workflow.Now/Sleep`), direct-random, гонки и сайдэффекты (сеть, диск,
БД, глобальное состояние), map-итерации без сортировки. Go SDK не перехватывает
`time.Now()` статически — полагаться на рантайм нельзя. **Меры, реализованные в
скелете:** (a) пакет `internal/orchestrator` импортирует только
`go.temporal.io/sdk`, `internal/domain` и stdlib без IO; весь IO — за
интерфейсом активностей; (b) `internal/domain` — чистые типы, не импортирует ни
pgx, ни go-rod, ни net/http; (c) ревью-чеклист в PLAN (DoD каждого WP,
касающегося orchestrator); (d) replay-тесты в Temporal test environment (WP3) —
единственный механизм, реально ловящий недетерминизм.

### R2. «Structured output» у OpenAI-совместимых провайдеров неоднороден
Giga/OpenRouter не гарантируют strict json_schema. Стадия не имеет права
полагаться на провайдерский режим. **Мера (в скелете):** весь схемный вывод идёт
через `llm.Structured[T]`: запрос `response_format=json_object` (best effort) →
извлечение JSON (снятие markdown-ограждений) → `encoding/json` →
`Validate() error` типа → bounded repair-цикл (промпт-починка со схемой и битым
ответом, максимум 3 попытки) → эскалация ошибки стадии. Проверка схемы — наши Go
типы + Validate(), не провайдер.

### R3. Состоятельность браузерной сессии
MCP-сервер с браузером — stateful. Если «открыть браузер» и «сделать скрин» —
разные активности/сессии, убийство воркера оставляет висящий CDP-процесс, а
replay на другом воркере не находит сессию. **Мера:** вся QA-проверка — одна
активность `BrowserQA`, внутри которой один CDP-сессионный жизненный цикл
(connect → прогон чек-листа → close). MCP-сервер ведёт сессии по `run_id` с idle
TTL (рекоменд 10 мин) и обязан поднимать осмысленную ошибку «session expired»,
а не зависать. go-rod `leakless` добирает осиротевшие дочерние процессы.

### R4. Идемпотентность записи в реестр
Activity при ретраях/зиг-загах переигрывается целиком; запись стадии в Postgres
обязана быть upsert по `(run_id, stage, attempt)`. Реестр — только проекция для
запросов; workflow не читает из реестра ничего (иначе — скрытый сайдэффект и
разрыв детерминизма).

### R5. Ops: версии образов и особенности Docker Desktop Windows
- Temporal-сервер в compose: `temporalio/auto-setup:1.29.7` + `postgres:16`
  (реальная персистентность — честный durable-нарратив; состояние переживает
  рестарт compose). UI — образ **`temporalio/ui`** (не `ui-server`, его на Hub
  нет), env `TEMPORAL_ADDRESS=temporal:7233`, `TEMPORAL_CORS_ORIGINS`.
  Проверенные команды — ниже.
- Нативная альтернатива для быстрой разработки (без Docker): Temporal CLI
  (`winget install Temporal.TemporalCLI`, v1.11.x) — `temporal server start-dev`
  поднимает сервер **со встроенным Web UI** на :8233, SQLite in-memory
  (`--db-filename` — с персистентностью). Работает на Windows нативно.
- Порт 8080 занят Temporal UI → свои порты: API 8090, web UI 8091, worker
  metrics 9102, mock LLM 8999, CDP 9222, Postgres на хосте 5433 (5432 часто занят
  локальным PG у разработчика).
- Prometheus в контейнере скрейпит воркеры на хосте через `host.docker.internal`
  (в Docker Desktop резолвится из Linux-контейнеров).

  ```bash
  # основной путь (из корня репозитория):
  docker compose up -d postgres temporal temporal-ui prometheus chromium
  # gRPC: localhost:7233, Temporal UI: http://localhost:8080, PG: localhost:5433
  # быстрый путь без Docker:
  winget install Temporal.TemporalCLI
  temporal server start-dev --db-filename "$LOCALAPPDATA/temporal-dev.db"
  # gRPC: localhost:7233, UI: http://localhost:8233
  ```

### R6. CI e2e при локальном-only репозитории
Проект без GitHub до поры — workflow-стаб не исполняется. E2E обязан запускаться
локально одной командой (`go test -tags e2e ./test/e2e/...` против
docker compose стека); CI-файл — зеркало тех же команд на ubuntu-latest для
будущего публичного репозитория. Не строить e2e, который невозможно проверить
здесь и сейчас.

### R7. Учёт стоимости при неполном usage
Часть OpenAI-совместимых эндпоинтов (в т.ч. отдельные модели Giga) возвращает
`usage` не всегда/неточно. Тип `domain.Cost` содержит `Estimated bool`; при
отсутствии usage — оценка эвристика (chars/4) с флагом. Метрика ₽ на прогон
маркируется как оценка, а не правдивые счета — иначе README-кейс враньём попахивает.

### R8. Двойной канал approval
Web и Telegram шлют один и тот же сигнал; возможна гонка двух решений. Workflow
принимает **первое** решение (`workflow.Await` на канале, остаток сигнала
дренируется), повторный сигнал — no-op; UI/бот показывают «уже решено».
Идемпотентность на уровне workflow дешевле, чем в двух клиентах.

## NIT

- Опечатки дизайн-дока поправлены: «иттеративно», «dашборд», «метриках».
- «Playwright-подобный набор инструментов» в README — формулировка честная,
  держать именно так (уже решение).
- В доке встреча «Playwright» и «Playwright MCP-сервер» осталась в исторических
  секциях (цели/компоненты) — финальная позиция зафиксирована в
  «Решениях после builder-check» (go-rod поверх CDP); противоречия в требованиях
  нет, но в README писать только финальную версию.
- `continue-as-new не требуется` — верно и при суточном ожидании approval:
  событий от таймеров/сигналов на порядки меньше лимита истории.

---

## Temporal-Go: конкретика, принятая в скелете

- SDK `go.temporal.io/sdk v1.53.0` (`go get` проверен). Namespace `default`,
  task queue `forge` (env override).
- Один workflow `ForgePipeline`; каждая стадия — activity с явным
  `RetryPolicy` и timeout'ами (см. B2); retry политикой рулит оркестратор,
  activity внутри себя ретраев на сеть не делает (иначе двойное умножение).
- Сигнал `approval.decided`, payload `domain.ApprovalDecision`.
- ID прогона = Workflow ID (не генерить свой UUID в workflow — детерминизм);
  берётся из `workflow.GetInfo`.
- Тесты: `testsuite.TestWorkflowEnvironment` (детерминированно, без сети),
  activity-моки через mockery-style интерфейс `orchestrator.Activities`.
- Activity регистрация — структура методов (имена методов = имена активностей:
  `Score`, `Plan`, `Spec`, `Codegen`, `Deploy`, `BrowserQA`, `RequestApproval`).

## Браузер: go-rod (выбор зафиксирован)

Из пары «go-rod/chromedp» берём **go-rod**: высокоуровневые селекторы с
автоожиданием (меньше boilerplate в QA-чеклистах), `leakless` — гарантированная
убиваемость дочернего Chromium при падении процесса (прямо работает на kill-демо),
удобный `rod.Connect(ws)` к `chromedp/headless-shell` в контейнере (скачивать
Chromium на хост не нужен). chromedp — на порядок больше кода на
equivalentный чек-лист, выгоды здесь нет.

## Экономика демо-прогона — sanity

| Блок | Модель | Токенов (оценка) | ₽ (оценка) |
|---|---|---|---|
| score + plan + spec | дешёвая (Giga/Ceres-mini или аналог OpenRouter) | 6–12K суммарно | 0.5–3 |
| codegen (Codex CLI, контекст лендинга) | средняя | 50–150K | 10–40 |
| QA-судья, 2–4 вызова со скринами (vision) | средняя vision | 10–30K | 5–15 |
| repair-циклы, в среднем ×1.3 | | | +10–20% |

Итого **~15–60 ₽** на зелёный прогон; reject-цикл с авто-регенерацией codegen
домножает codegen — отсюда bounded-счётчик regenerate из дизайна. Ограничение
артефакта «статика, маленький scaffold» — главный рычаг удешевления, он уже
принят. Выход за 100 ₽ на демо-прогон — сигнал, что scaffold разросся; метрика
`forge_run_cost_rubles` делает сигнал наблюдаемым.

## Правки, внесённые в дизайн-док (BLOCKER)

1. `## Компоненты` / п.6 Observability: run report — binary артефакты с диска по
   FileRef, в истории Temporal только ссылки (B1).
2. `## Решения после builder-check` / «Цена перезапуска после kill»: обязательная
   heartbeat-политика для долгих активностей и таймауты (B2).
3. `## Решения после builder-check` / «Браузер»: выбор зафиксирован — go-rod
   (было «go-rod/chromedp»).
4. Мелкие опечатки (NIT).
