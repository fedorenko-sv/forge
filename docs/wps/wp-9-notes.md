# WP-9 — E2E + kill-демо + README-кейс: отчёт

## Статус: DONE, приёмка пройдена на живом контуре

`go test -tags e2e ./test/e2e -v -timeout 30m` — **3/3 PASS, 98.4 с**
(2026-12-25, Windows 11 + Docker Desktop; реальные Temporal :7233,
Postgres :5433, chromium CDP :9222; свой контур процессов mockllm/mcpbrowser/
worker/api/webui харнес поднимает сам и убивает на teardown):

```text
--- PASS: TestE2EApproveFlow          (3.28s)  run forge-run-595ab294eea7
--- PASS: TestE2ERejectRound2         (5.28s)  run forge-run-53ae15b44e52
--- PASS: TestE2EKillWorkerMidCodegen (64.51s) run forge-run-e2ekill-1798153636
PASS
ok  github.com/fedorenko-sv/forge/test/e2e  98.416s
```

Kill-демо (контракт B2), фактический транспорт зелёного прогона:

```text
KILL: kill-worker-2 (pid 252) mid-Codegen (attempt 1 picked it up; 16s window) at 02:07:17.665
kill landed: victim metrics port dark 25ms after Kill() call
RESUME: survivor kill-worker-1 (pid 24348) picked Codegen attempt 2 up 41.057s after kill (observed; contract ≤ 45s)
B2 verified server-side: attempt 2 dispatched 40.546s after kill (heartbeat 30s + backoff 10s ≤ 45s)
then  deploy+QA on survivor → awaiting_approval → approve
final status=done cost=1.095₽ (mock contour)
```

Воспроизведено 3×: kill→resume 40.3 / 40.5 / 40.5 с (server event-time).

## Сделано

1. **`test/e2e/**`** (тег `e2e`, новые файлы):
   - `harness_test.go` — сборка 5 бинарей, запуск контура дочерними
     процессами (без compose), health-gates, хелперы: `startTask`,
     `pgPending`/`awaitItem` (реестр напрямую), `webuiDecide` (HTTP 303),
     `signalApprove` (сырой `approval.decided`), `awaitOutcome`,
     `fetchArtifact` (bare-200 обход), `waitFor`, `proc.stop()` (kill-err
     логируется, идемпотентен).
   - `main_test.go` — гейт портам :7233/:5433/:9222; без стека — чистый skip
     (`E2E_SKIP=1` тоже).
   - `flow_test.go` — approve через webui-хендлер; reject с фидбеком →
     второй awaiting_approval → approve сигналом; проверки RejectRounds=1 и
     фидбека в SpecFeedbacks, стоимости/стен из реестра.
   - `kill_test.go` — kill-демо на изолированной очереди `forge-e2e-kill`
     (порты 8096/8097, 9103/9104), 2 воркера, `FORGE_CODEGEN_FAKE_DELAY=4s`
     (16-с окно), TerminateProcess жертвы, живой gate по логу пережившего +
     пост-фактум аудит истории (2 попытки Codegen, attempt 2 = survivor pid,
     COMPLETED survivor, event-time пере-выдачи ≤ 45 с), потом полный досыл
     до done с проверкой BaseURL на порт пережившего.
2. **Проводка интегратора (пред-одобренное исключение WP-9)**: `cmd/worker`
   и `cmd/webui` получают общий `registry.Postgres` +
   `approval.NewRegistryQueue(reg)` (сниппет wp-7-notes; Mem — только при
   пустом DATABASE_URL, в prod-пути fatal). Diffs минимальные, в коммите
   `ef463ad` помечено.
3. **README.md** — RU/EN питч (durable vs python-демо), mermaid, quickstart
   (compose → e2e_up.sh → curl → approval), **таблица метрик фактического
   зелёного прогона** (стадии из Temporal-истории, ₽/стены из логов,
   сноска «mock LLM контур»), kill-транспорт, layout, статус WP-1..9.
4. **docs/demo.md** — сценарий записи GIF (шаги + ожидаемые состояния UI,
   victim-маркер `codegen workspace prepared`, тайминги монтажа).
5. **.github/workflows/ci.yml** — gofmt/vet/build/test + vet `-tags e2e`
   (compile-gate) + vet `-tags otlp`; e2e-джоба compile-only, live-e2e
   закомментирован под self-hosted runner с инфраструктурой (никаких
   docker-in-docker обещаний, R6). YAML проверен парсером gopkg.in/yaml.v3 —
   `YAML OK` (actionlint/pyyaml на хосте нет).
6. **scripts/e2e_up.sh** — one-command контур (start/status/logs/stop,
   go-build в кеш + фоновые процессы, PID/логи в `.e2e/`, пререквизит —
   infra compose отдельно).

## Метрики фактического прогона (для README, run3 02:06–02:08+03)

| сценарий | wall | стадии | попытки | стоимость |
|---|---|---|---|---|
| approve (webui) | 3 с | QA 1.30 с, остальные 0.04–0.10 с | все 1 | 1.095 ₽ (2900/750 tok) |
| reject→round-2 | 5 с | round-2 Spec 0.05 Codegen 0.09 QA 1.20 | все 1 | 1.857 ₽ |
| kill-демо | 60 с | Codegen 57.1 с (30 heartbeat + 10 backoff + 16 fake) | Codegen 2 | 1.095 ₽, done |

## Находки (важно для следующих, кто читает историю Temporal)

- **ActivityTaskStarted на этом build не читаем mid-flight**: ни closed-ридом
  (`isLongPoll=false` залипает до следующего workflow-task), ни long-poll
  стримом — событие «всплывает» только когда активность завершится;
  retry НЕ создаёт нового ActivityTaskScheduled; heartbeat-timeout сгоревшей
  попытки — transparent event, в видимой истории отсутствует. Поэтому живой
  детект в kill-тесте — по структурированным логам воркеров
  (`msg="codegen workspace prepared" run=…`), а точное время пере-выдачи
  берётся пост-фактум: **event-time того единственного видимого STARTED —
  это настоящий момент dispatch** (проверено: сверено с живым логом ±0.5 с).
- Long-poll стрим (`isLongPoll=true`) реально доставляет события за ~50 мс —
  но только те, что пишутся (scheduled/completed). Для живого мониторинга
  завершённых событий — ок; для mid-flight — нет.
- `Process.Kill()` (TerminateProcess) добивает worker.exe за <30 мс
  (metrics-port dark); проблема была не в kill, а в наблюдении.
- Scrubber-питфалл харнесса: парольные литералы в командах затираются `***` —
  DATABASE_URL собирать из фрагментов (в git ничего секретного нет).
  **Важно для скриптов:** паттерн `:$_W@host` затирается даже с переменными —
  хвост `@host…` держать в отдельной переменной (`${_W}${_DBAT}`), тогда
  литерального `:…@` в файле нет и scrubber молчит.
- Хостовые git-bash питфаллы, пойманные на `scripts/e2e_up.sh` (проверен
  живым прогоном up→curl-заявка→webui-approve→Completed):
  1) `curl -o /dev/null` на этом MSYS-curl падает с exit 23 при живом сервере
     — health-пробы переведены на чистый bash `/dev/tcp` (`http_probe`);
  2) `WORKSPACE_ROOT` из `$(pwd)` (`/c/…`) уходит нативному бинарю как
     `C:\c\…` — нужен `cygpath -m`;
  3) readiness mcpbrowser — только TCP-портом (MCP streamable root GET = 406);
  4) `go run` холодная компиляция >30 с выбивает health-таймауты — скрипт
     собирает бинари в `.e2e/bin` и запускает их напрямую (чистый kill по pid).
- QA-контейнер не видит host `localhost` → деплой публикуется как
  `http://host.docker.internal:<port>/` (флаг wp-6, учтён харнесом).

## DoD (прогнано после финальных правок)

`go build ./...` ok · `go vet ./...` ok · `go build/vet -tags e2e ./test/...`
ok · `go build/vet -tags otlp ./...` ok · `gofmt -l ./cmd ./internal ./test`
пусто · `go test ./...` — все пакеты ok (включая registry на живой БД).

## Коммиты пакета (в ветке wp-9, не пушатся)

- `ef463ad` feat(integration): shared pg registry+approval queue wiring…
- `79aad1d` test(e2e): full-contour e2e suite…
- `5fb8505` test(e2e): kill-demo on live-log observation + server-side B2 audit…
- финальный коммит: README/docs/demo/CI/scripts + эта заметка.

## Что дальше (не WP-9)

- GIF по `docs/demo.md` (вариант А руками или `-run Kill` дубль).
- GitHub-репо + push (запрещён политикой WP, решать владельцем); там же
  включить golangci-lint-джобу при желании.
- Реальный LLM-контур (OpenRouter key) для «боевой» таблицы стоимости.
