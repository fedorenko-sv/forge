# Forge — демо-сценарий (для записи GIF/видео)

Пошаговый скрипт одноимённого демо из дизайн-дока (`## Демо-сценарий для
видео/GIF`). Все команды — git-bash на Windows, репозиторий в корне, Go в
PATH: `export PATH="$LOCALAPPDATA/go/go/bin:$PATH"`.

Длительность реального прогонов по времени: см. таблицу в README («Метрики
фактического прогона»). На записи держим темп: заявка → рост стадий → kill →
resume → approval → отчёт.

## 0. Подготовка (один раз, до записи)

```bash
# Инфра (integrator/dev) — один раз:
docker compose up -d postgres temporal temporal-ui prometheus chromium

# Контур приложения одной командой (go-run в фоне, логи в .e2e/):
scripts/e2e_up.sh
scripts/e2e_up.sh status   # все :8999/:9101/:9102/:8090/:8091 → 200/ok
```

Окна терминала для записи (2 колонки + браузер):

- T1 — терминал commands; T2 — `tail -f .e2e/worker.log` (живые логи стадий и
  heartbeat-контракта); B — браузер.

Браузерные вкладки (держать открытыми, показывать по ходу сценария):

1. `http://localhost:8091/approvals` — очередь approval;
2. `http://localhost:8091/runs/<run_id>` — отчёт прогона (открываем в шаге 5);
3. `http://localhost:8091/metrics-status` — живые метрики стадий;
4. `http://localhost:8080` — Temporal UI (workflow-история);
5. `http://localhost:8095/` — статик-сервер (деплоятся лендинги `/<run_id>/`).

Фишка для кадра: в Temporal UI включить авто-refresh списка workflows.

## 1. Заявка (T1)

```bash
curl -s -X POST localhost:8090/api/tasks \
  -H 'Content-Type: application/json' \
  -d '{"brief":"лендинг для кофейни «Пар»","kind":"landing"}'
```

Ожидаемый вывод (поля `task_id`, `run_id`, `workflow_run_id`) — подчеркнуть
камерой `run_id`, он дальше везде. В T2 за этим моментом идут строки активностей
`Score → Plan → Spec` (каждая — LLM-вызов к mockllm, на реальном контуре — к
боевой модели), затем `Codegen` (в демо-контуре `FORGE_CODEGEN_FAKE=1`).

## 2. Kill воркера посреди codegen (T1)

Ждём после заявки несколько секунд; codegen в дефолте длится доли секунды,
поэтому для показательного kill добавляем stretch-флаг ОБА воркера и бьём тот,
который взял attempt (в логе — строка `msg="codegen workspace prepared"
run=<run_id>`; или, проще, используем готовый тест):

```bash
# вариант А (живой демонстрационный, руки на клавиатуре):
# перезапускаем оба worker с FORGE_CODEGEN_FAKE_DELAY=8s (окна W1 и W2):
FORGE_CODEGEN_FAKE_DELAY=8s go run ./cmd/worker   # W1
FORGE_CODEGEN_FAKE_DELAY=8s go run ./cmd/worker   # W2  (4 чанка × 8s = 32s окно)
# в T2 ждём "codegen workspace prepared" — это воркер-жертва, и:
taskkill //PID <pid-выбранного-воркера> //F
```

Ожидаемое состояние UI (главный кадр демо):

- в Temporal UI: workflow **Running**, activity `Codegen` attempt 1 — статус
  heartbeat timeout;
- молчание ~30–40 с (это и есть контракт B2: heartbeat 30 с + backoff 10 с);
- в логе оставшегося worker: `Codegen attempt 2` стартует ≤45 с после kill,
  затем `Deploy → BrowserQA` — и через секунды вкладка 5 начинает отдавать
  `GET /<run_id>/index.html → 200`.

Проверка «не потеряли состояние»: тот же `run_id`, та же workflow-история —
новая attempt, НЕ новый workflow.

Альтернатива без ручного тайминга (для чистого дубля): прогнать e2e kill-тест
и записать его лог — `go test -tags e2e ./test/e2e -run Kill -v`.

## 3. QA и очереди (B)

После resume: в T2 — `BrowserQA` (mcpbrowser открывает сессию → скриншоты в
`workspace/<run_id>/qa/` → судья), затем `approval requested`. Вкладка 1
(`:8091/approvals`) из «Очередь пуста» превращается в карточку: run_id, ссылка
на деплой, саммари QA. Показать переход по «решить →».

## 4. Approval одной кнопкой (B)

Клик «Одобрить». Ожидаемое: 303 → список с плашкой «обращение … одобрено»,
очередь пуста. В T2: `approved by=web`. В Temporal UI workflow — Completed.

Вариант для GIF «две руки»: второй прогон отклонить кнопкой «Отклонить» с
фидбеком — через ~20–30 с карточка появится снова (round 2, спецификация
перевызвана с фидбеком), затем одобрить.

## 5. Отчёт прогона (B)

Вкладка 2: `http://localhost:8091/runs/<run_id>` — все стадии с длительностями
и попытками (у kill-прогона: Codegen attempt 2), QA-скриншоты, вердикт судьи,
итоговая стоимость. Прокрутить сверху вниз 3–4 с — финальный кадр.

Дальше вкладки 3 (метрики `forge_stage_duration_seconds`, `forge_runs_total`,
`forge_run_cost_rubles`) — 2–3 с, затем чёрный.

## 6. Тайминги для монтажа

| Шаг | Кадр | Ориентир |
|---|---|---|
| 1 | curl + ответ | 4 с |
| 2 | taskkill + Temporal UI | 8 с + пауза 30–40 с (ускорить ×4) |
| 2 | attempt 2 + 200 на :8095 | 6 с |
| 3 | approvals-очередь | 6 с |
| 4 | клик «Одобрить» + Completed | 5 с |
| 5 | run report + metrics | 8 с |
| — | титр: kill→resume ≤45 с, wall time прогона | 4 с |

## 7. Уборка после записи

```bash
scripts/e2e_up.sh stop
# инфраструктуру compose не трогаем (общая); workspace остаётся для отчётов:
ls workspace/<run_id>/qa/
```
