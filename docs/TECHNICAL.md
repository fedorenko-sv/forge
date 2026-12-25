# Forge — техническое описание

[← README](../README.md) · [Демон](demo.md) · [План](PLAN.md)

Go 1.27 · Temporal · Postgres · go-rod/CDP · Codex CLI · Docker · Prometheus/OTel · Telegram Bot API
135 файлов, ~17 100 строк Go, 13 внутренних пакетов, 17 тестовых пакетов.

---

## 1. Что это и зачем

Forge — агентный конвейер, который принимает текстовый бриф задачи и доводит его до
проверенного результата: скоринг → план → ТЗ → генерация кода → развёртывание →
браузерный QA → подпись человеком → отчёт с метриками и стоимостью.

Ключевая идея: **кодинг-агент (Codex CLI) — это исполнитель одного шага, а не система**.
Вокруг него — завод с внешней памятью состояния, границами полномочий на каждом шаге,
независимым проверяющим и человеком в очереди на подпись. Отличия от «голого» харнеса
(Codex/Claude Code):

| | харнес | Forge |
|---|---|---|
| состояние | контекст сессии, живёт пока жив процесс | Temporal event history: переживает kill -9, перезапуск с места аварии (демо: ~41 с) |
| полномочия | агент сам решает, что делать | каждый шаг — отдельная activity со своим таймаутом, ретраями и контрактом вывода |
| проверка | «модель сказала что готово» | браузерный QA с кодовой верификацией вердикта: PASS только если каждый обязательный критерий подтверждён поодиночке |
| человек | вне цикла | очередь подписи (web + Telegram), переделка с фидбэком входит обратно в спецификацию |

## 2. Конвейер

```
brief ──▶ Score ──▶ Plan ──▶ Spec ──▶ Codegen ──▶ Deploy ──▶ BrowserQA ──▶ Approval ──▶ Report
          LLM JSON  LLM JSON  LLM JSON  Codex CLI   static    CDP + LLM     TG/web      метрики
          0.3₽/1k   3-5 эта-  секции    docker      serve     judge vision  карточка    ₽, латентность
          gate      пов       +feedback sandbox     :8095     критерии      Принять/    по стадиям
          <0.4 →                фидбэка             артефакт  (DOM/console/ Переделать  стоимость
          отсев                                   (7 фото     screenshot)  кнопки
                                                   в образе)                24h таймер
```

Все стрелки — события Temporal workflow `ForgePipeline` (`internal/orchestrator`).
QA-провал — не конец: вердикт с конкретикой (`c2: #form-success visible but empty after
submit`) возвращается в Codegen как фидбэк, автоматический ре-раунд. Человеческий
«Переделать» с замечанием — ре-вход на стадии Spec, т.е. фидбэк меняет ТЗ, а не только код.

### Контракты стадий (`internal/domain`)

Каждая LLM-стадия имеет JSON-контракт вывода, проверяемый кодом:

- **Score** → `{score: 0..1, rationale, red_flags[]}`; шлюз: score < 0.4 → остановка.
- **Plan** → `{stages[], criteria[]}` — критерии оттуда становятся проверками QA.
- **Spec** → секции ТЗ; принимает `feedback` предыдущего раунда.
- **QA judge** → `{criteria: [{id, pass, evidence}]}` — и затем **кодовая проверка**:
  workflow независимым проходом по DOM/консоли/скриншотам подтверждает каждый `pass`;
  «судья сказал PASS» без машинного подтверждения не проходит.

## 3. LLM-слой (`internal/llm`)

- Провайдер: любой OpenAI-совместимый шлюз (`/v1/chat/completions`). Прод —
  государственный «Мост» (Мост — единая точка доступа к ИИ-моделям), модели
  `llm` (alias агентной `cifra48/agent`) и `cifra48/llm`.
- **Структурированный вывод** (`Structured[T]`): JSON-режим шлюза + validation схемы
  + repair-раунд (битый JSON отправляется модели обратно с указанием ошибки).
- **Vision**: QA-судья получает скриншоты как data-URI; проверено на реальном шлюзе.
- **Токены из `usage` провайдера** — не оценки: `Usage.Estimated=false`.
- Ретраи: таймауты/429/408/5xx → retryable ApplicationError (Temporal backoff);
  остальные 4xx → permanent (не жжём квоту на битых запросах).
- Fallback-политика: `FORGE_LLM=openai` + `LLM_BASE_URL` → реальная модель;
  без этого — in-process mock стадий (юнит-тесты и «голый» `go run` не требуют сети).
- Урок интеграции: WAF шлюза отвечает 403 не-браузерным User-Agent → браузерный UA
  в заголовках; у Codex CLI нет собственного UA-заголовка — инжектится через
  `model_providers.forge.http_headers`.

## 4. Песочница кодогенерации (`internal/sandbox`)

`docker run --rm --user 10000:10000 --network bridge --env-file <одноразовый> -v <runDir>:/work`
— контейнер с Codex CLI (`forge/codex`), артефакт монтируется точечно.

- **Пин версии**: Codex CLI `rust-v0.80.0`. Новее — удалён `wire_api = "chat"`,
  а «Мост» не предоставляет `/v1/responses`. Проверено бинарным бисектом 0.80/0.99/0.110/0.140.
- **Сеть**: дефолт песочницы `none` ломает обращения к шлюзу; для codegen нужен
  `bridge` (`FORGE_CODEGEN_NETWORK`).
- **Запись**: `codex exec` по умолчанию read-only-песочница → `--sandbox workspace-write`.
- **Бюджет токенов**: reasoning-модель с default-effort сжигает бюджет до tool-call —
  `model_reasoning_effort=low`, `model_max_output_tokens=24000`.
- **Дизайн-доктрина в промпте**: обязателен план (палитра/шрифты/hero) до кода,
  анти-клише («кремовый фон + терракота», «SaaS-карточки»), слом 375px, WCAG AA контраст.
- **Стоки в образе** (`/opt/assets`, 7 фото Unsplash, отобранных vision-моделью
  по монтаж-листу): генератор не зависит от интернета и не выдумывает URL —
  файлы копируются в артефакт.
- Heartbeat каждые 12 с (`RunWithHeartbeats`) — длинный codegen не выглядит зависшим
  для Temporal-детектора, при этом убийство воркера детектируется быстро.

## 5. BrowserQA (`internal/browser`, `internal/qa`)

CDP (headless Chromium в docker, `:9222`) или MCP-брокер (`:9101`).
Чек-лист: критерии из Plan — каждый проверяется отдельно (селекторы, console errors,
видимость после submit); скриншоты full-page + mobile 375px уходят судье и в карточку подписи.
Вердикт `PASS` возможен только если **все** обязательные критерии подтверждены кодом.

## 6. Очередь подписи (`internal/approval`, `cmd/tgbot`)

Postgres-таблица `pending_approvals` (run_id PK, brief, base_url, summary, screenshot_path).
Карточка в Telegram (whitelist по chat_id, идемпотентность по run_id):

- фото QA-скриншота (SendPhoto, graceful fallback на текст);
- говорящий заголовок/описание из брифа (не `forge-run-…`);
- вердикт `QA: N/N ✓`, стоимость в ₽, номер попытки;
- кликабельные ссылки превью на хост-имени (не `host.docker.internal`);
- кнопки **Принять** / **Переделать** (переделка — следующим сообщением замечание,
  оно уходит в Spec раунда 2); веб-зеркало очереди на `:8091/approvals`.

Урок: long-polling Telegram не переживает два инстанса на одном токене
(`Conflict: terminated by other getUpdates`) — ровно один потребитель, осиротевшие
процессы убивать.

## 7. Надёжность

- **Durable state**: всё состояние — в event history Temporal. Убийство воркера
  посреди codegen: workflow возобновляется за секунды после рестарта воркера,
  activity ретраится с начала без потери пройденных стадий. Демо: ~41 с при контракте ≤45 с,
  воспроизведено 4 раза.
- **Ретраи с классификацией**: `NonRetryableApplicationError` для перманентных
  отказов (битый JSON после repair-раунда, 4xx кроме 429/408, contract violation).
- **Таймауты по стадиям** + heartbeats в долгих activity.
- **Границы**: кодогенерация не видит сети кроме шлюза (network bridge + firewall-политика
  docker), артефакт — единственный смонтированный путь, запуск от non-root uid.

## 8. Стоимость и латентность

```
₽ = FORGE_PRICE_RUBLES_PER_1K × (prompt_tokens + completion_tokens) / 1000
```

- Токены — фактические из `usage` шлюза (`Estimated=false`), тариф — конфигурируемый
  параметр (демо-заглушка 0,3 ₽/1K; реальный тариф шлюза — в токенах организации).
- Метрики Prometheus (`:9102/metrics`): `forge_llm_tokens_total{stage,direction,estimated}`,
  гистограммы длительности по 7 стадиям, счётчик прогонов по вердиктам.
- Отчётный экран `/runs/{id}` — стоимость и латентность на прогон, скриншоты QA.
- OTel-трейсинг опционально (`-tags otlp`): трейс = workflow, спан = activity.

## 9. Тесты и качество

- 17 пакетов unit/contract-тестов (`go test ./...`), все стабильно зелёные.
- e2e-набор (`-tags e2e`, `test/e2e/`): полный approve-путь, reject→round-2,
  kill-demo восстановление; живой прогон `ok … 97.2s`.
- CI (`.github/workflows/ci.yml`): build + vet + test + сборка с тегами `e2e otlp`.
- Живые прогоны на реальном шлюзе + реальном Codex в контейнере — страница
  «Зерно и Пар»: арт-директор-рецензия внешнего vision-судьи — «в портфолио».

## 10. Как запустить

```bash
docker compose -p forge up -d          # postgres, temporal, chromium, prometheus
scripts/e2e_up.sh                      # mockllm, mcpbrowser, worker, api, webui
curl localhost:8090/api/tasks -d @task.json
open http://localhost:8091             # очередь подписи
```

Боевой LLM-контур: `.env` с `LLM_BASE_URL/LLM_API_KEY/LLM_MODEL`, экспорт
`FORGE_LLM=openai FORGE_CODEGEN_FAKE=0 FORGE_CODEGEN_IMAGE=forge/codex:latest
FORGE_CODEGEN_NETWORK=bridge`. Демо-контур работает без ключей вообще (`cmd/mockllm`).

## 11. Известные ограничения

- Подпись в Telegram: ровно один инстанс бота на токен.
- Превью-ссылки доступны внутри LAN/VPN (host-name, не `host.docker.internal`).
- Песочница codegen требует Docker; без него — fake-runner (контракты те же).
- TUN-прокси на хосте: long-lived TLS-стримы из контейнеров чувствительны к MTU —
  проверять при смене сетевого стека.
- Тариф «Моста» в ₽ за токен публично не опубликован — стоимость нормируется
  токенами, перевод в рубли настраивается.
