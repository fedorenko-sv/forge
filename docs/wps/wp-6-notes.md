# WP-6 — QA-стадия: MCP-клиент + LLM-судья: отчёт

## Что сделано

**`internal/browser/mcpclient.go`** — `MCPClient`, реализация замороженного
`browser.Client` поверх streamable-HTTP MCP-транспорта mcpbrowser
(дефолт `http://localhost:9101/`). Только stdlib JSON-RPC по проводному
протоколу `cmd/mcpbrowser/toolslist-probe` (initialize →
notifications/initialized → tools/call, заголовок `Mcp-Session-Id`, ответы
plain JSON или SSE data-lines): в go-sdk v1.9.1 клиентского
streamable-транспорта нет — это ожидалось (замечка WP-4). Контракты WP-4
соблюдены: поля инструментов `session_id/url/selector/text/name/full_page`;
`screenshot` → `domain.FileRef` из `rel_path/sha256/size_bytes` (байты в
клиент и в payloads не попадают — B1); текст ошибки `browser session gone`
оборачивается в `browser.ErrSessionGone` — `errors.Is` работает. Один
`MCPClient` = одна браузерная сессия по run id (R3): до `Open` вызовы
инструментов дадут явную ошибку, `Close` до `Open` — no-op (defer-safe).
Эндпоинт переопределяется env `FORGE_MCP_URL` (config.Config заморожен —
прямое чтение, прецедент WP-5).

**`internal/qa/walk.go`** — скриптованный обход артефакта:
navigate(BaseURL) → полностраничный скриншот → по каждому критерию проба;
эвристика маршрутизации (RU/EN ключевые слова): критерии про форму/заявку
получают полный флоу scaffold-хуков `#contact-name/#contact-phone/
#contact-message → click #contact-submit → text #form-success` + скриншоты
`_filled/_submitted`; прочие — render-пробу по секционному селектору
(`#hero-title/#features-title/#about-title/#contact-title` по ключевым
словам). Неудача пробы — ЭТО ДОКАЗАТЕЛЬСТВО (`Observation.Pass=false`), не
ошибка активности; ошибку возвращают только транспортные сбои и
session-gone. В конце — `console_errors`.

**`internal/qa/judge.go`** — судья: `llm.Structured` на JudgeModel,
system-промпт `internal/qa/prompts/judge.md` (go:embed) начинается с
`FORGE_STAGE:judge` — фикстура `llm.NewStageMock`/`cmd/mockllm` отработала в
живом прогоне; скриншоты уходят сообщениями `ImageRef{Path}` (путь резолвится
от WorkspaceRoot; `llm.OpenAIChat` сам соберёт data: URI). Repair-цикл R2 —
бесплатно из `llm.Structured`. Плюс `FitBudget`: прикидывает QAReport к
`domain.PayloadBudgetSoft` (64 KiB, B1) усечением заметок/summary/консоли —
FileRef-индекс не выбрасывается никогда.

**`internal/qa/walk.go` → `Reconcile` — финальный PASS считает код:**
`pass = каждый mandatory критерий имеет (Observation.Pass И judge.Pass)`;
отсутствующая у модели проверка mandatory-критерия = fail; model top-level
`pass` не читается как истина (при расхождении в summary добавляется
`[code override…]`); notes с сыгранными консольными ошибками; порядок checks
детерминирован (sorted id), `FeedbackText()` готов для авто-регена.

**`internal/activities/qa.go`** — активность `BrowserQA`: один вызов = одна
сессия (R3): Open → walk → судья → reconcile → `Close` в defer на
`context.WithoutCancel` (сессия не переживает активность даже при отмене
контекста; close идемпотентен). Heartbeat B2: немедленный beat на каждый шаг
обхода + тикер `sandbox.DefaultHeartbeatInterval` (12 с) сквозь долгий
vision-вызов судьи. QA-fail — нормальный результат (отчёт валиден, ошибка не
возвращается); транспортные/судейные ошибки уходят в retry-политику
воркфлоу. Костер: usage судьи → `costFromUsage` (WP-3 хелпер).

**`internal/qa/live_qa_test.go`** — живой интеграционный чек, тег `qa_live`
(skip, если :9101 молчит): fake-codegen деплой scaffold → статик-сервер
`:8095` → реальный MCPClient → mcpbrowser → compose-chromium.

## Проверено (фактические прогоны)

Приёмка (`go test ./internal/qa/... ./internal/browser/... ./internal/activities/... -v`) — зелёно:
- qa: 15 тестов (walk flow/render-fail/session-gone, эвристики плана,
  6 reconcile-таблиц включая override и недетерминированный ввод, маркер
  промпта, фикстура-судья + ImageRef-части, битый JSON→repair, budget 64 KiB);
- browser: 7 новых mcpclient-тестов против scripted fake-MCP на httptest
  (рукопожатие+заголовок сессии на всех запросах, session_id во всех
  инструментах, SSE-ответы, FileRef из screenshot, классификация ошибок
  `session gone`, structuredContent, RPC-ошибки) + 12 тестов WP-4 не сломаны;
- activities: `TestBrowserQAHappyPathVerdictAndLifecycle` (1 Open/1 Close,
  скрипт формы, evidence+cost в отчёте), `TestBrowserQAFailIsResultNotError`
  (битая форма → PASS=false, feedback с c2, сессия закрыта), валидация входов.

Общий DoD: `go build ./... && go vet ./...` (плюс `go vet -tags "qa_live cdp"`)
— чисто; `go test ./...` зелёно; `gofmt -l` по моим файлам пусто.
Замороженные файлы не тронуты; STUB(WP-6) из qa.go удалён полностью.

**Живая интеграция (пройдена, не отложена):** `go run ./cmd/mcpbrowser -http
:9101` (WORKSPACE_ROOT=scratch) + `go run ./cmd/mockllm` +
`go test -tags qa_live ./internal/qa -run Live -v` → PASS 6.48s:
```
step walk c1: pass=true (section #hero-title: "live QA check")
step walk c2: pass=true (form submitted, thank-you: Спасибо! Заявка принята.)
screenshot ok: wp6-live-run/qa/00_landing_full.png (85209 bytes, sha bc8bbc6a…)
screenshot ok: wp6-live-run/qa/02_form_c2_submitted.png (24525 bytes …)
judge via live mockllm http://localhost:8999/v1
verdict pass=true checks=2 console=0
```
после close: повторный close идемпотентен, вызов инструмента → `ErrSessionGone`.
Сервер log: `browser session opened session=wp6-live-run` → `closed`.

## Отклонения и правки вне владения

1. **Промпт**: по PLAN `prompts/judge.md`, но `go:embed` не достаёт до
   корня репозитория — placed `internal/qa/prompts/judge.md` по прецеденту
   WP-3 (`internal/activities/prompts`). Корневой `prompts/judge.md` не
   создавался (дубль без читателя).
2. **`internal/activities/factory_test.go` (файл WP-3, минимальная правка)**:
   соседний guard «WP-6 BrowserQA stub» после реализации стаба обязан
   адаптироваться — ровно паттерн merge-коммита 86f4a2b для WP-5
   («adapt neighbour guard to implemented WP-5»). Заменён вызов стаба на
   реальный `BrowserQA` со скриптованным scaffold-фейком (`newQaFake`,
   определён в моём `qa_test.go`). Смысл guard (сосед остаётся
   contract-valid) сохранён; интегратору: принять или откатить своим коммитом.
3. **Env-knob** `FORGE_MCP_URL` (дефолт `http://localhost:9101/`) — читается
   напрямую, config.Config не тронут. Для live-теста: `FORGE_QA_LIVE_STATIC`,
   `FORGE_QA_LIVE_BASE`.

## Интеграционные флаги для WP-8/9

- **Chromium в контейнере не видит `localhost:8095` воркера.** Для реальных
  прогонов `FORGE_DEPLOY_BASE_URL` должен вести на адрес хоста, доступный из
  контейнера (`http://host.docker.internal:8095/` на Docker Desktop) —
  иначе QA-обход получает connection refused на navigate. В живом чеке выше
  base строил именно так.
- `cmd/worker/main.go` заморожен и не инжектит `Deps.Browser` — активность
  сама поднимает `MCPClient` (env `FORGE_MCP_URL`), поэтому воркеру нужен
  только запущенный mcpbrowser на :9101.
- Судья жрёт `JudgeModel` (LLM_MODEL_JUDGE); c mockllm достаточно маркера
  `FORGE_STAGE:judge` (фикстура уже есть, WP-2 её не менял).
- Heartbeats уже в железе активности (12 с + beat на шаг) — WP-9 kill-демо
  может бить воркер посреди QA; WP-8 интерцептор увидит попытки штатно.

## Известные ограничения

- Эвристика «критерий → проба» scaffold-центрична (ключевые слова RU/EN);
  незнакомая формулировка получает базовую render-пробу — смысл критерия
  всё равно доигрывает судья по скриншотам, а код-сверка не даёт PASS на
  ничего не доказанных mandatory.
- `#form-success` читается по text-content (evaluate JS в контракте MCP нет);
  скрытый до отправки элемент отличен от пострела по признаку «текст
  появился/форма заполнилась без ошибок» + судья со скриншотом.
- Один MCPClient = одна сессия; конкурентные прогоны на одном воркере
  открывают по клиенту на активность (так и делает `qaBrowser()`).
- Транспорты MCP: только streamable HTTP (stdio-режим mcpbrowser клиентом
  не используется — воркеру нужен сетевой эндпоинт).
