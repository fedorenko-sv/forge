# WP-7 — Approval-контур: очередь + web + Telegram. Отчёт

Ветка `wp-7` (база — main после WP-1…5). Сигнатуры замороженных
`approval.Queue`/`registry.Registry` не тронуты.

## Что сделано

### 1. `internal/approval/registryqueue.go` — очередь поверх реестра
- `RegistryQueue` реализует `approval.Queue` поверх `registry.Registry`:
  items живут в `pending_approvals`, **id элемента = run_id** (PK схемы),
  повторный `Enqueue` того же run — upsert, а не дубль. Общий для api/webui/
  worker процессов после проводки PostgresRegistry (ниже).
- `PendingEnqueuer` (`EnqueuePending`) — runtime-шов поверх замороженного
  интерфейса реестра; его реализуют и `registry.Mem`, и `PostgresRegistry`
  (проверено по коду WP-1). Бэкенд без него даёт явную ошибку.
- `Sender`/`TemporalSender` — обёртка над
  `client.SignalWorkflow(runID, "", orchestrator.SignalApprovalDecided, d)`
  (мок-шов по требованию PLAN).
- `Service.Decide` — единый для web и Telegram конвейер решения:
  валидация `domain.ApprovalDecision` (reject без фидбека → `ErrInvalidDecision`,
  сигнал НЕ уходит) → `Get` → **нет в очереди / уже решено → идемпотентный
  no-op без сигнала (R8)** → сигнал → `MarkDecided` (ошибка маркировки только
  логируется: решение уже доставлено).

### 2. `internal/approval/telegram.go` — Telegram-канал
- `github.com/go-telegram/bot` v1.32.0, long polling (`b.Start(ctx)`).
- `TelegramFlow` — вся логика поверх узкого `Notifier`-интерфейса
  (SendMessage/EditMessageText/AnswerCallbackQuery; `*bot.Bot` его выполняет)
  → тестируется без сети (подставленный transport = фейк-структура).
- Inline-кнопки `forge:ok:<id>` / `forge:no:<id>`; reject собирает фидбек
  следующим сообщением чата (отмена `/cancel`), после решения кнопки
  «снимаются» правкой сообщения. Команды: `/start`, `/pending` (разбор
  очереди кнопками), плюс белые списки `TELEGRAM_ALLOWED_CHAT_ID`
  (env читается `os.Getenv` напрямую — env-карта конфига не ломали; запятая/
  точка с запятой, пустой = deny-all, мусор = падение на старте).
- `cmd/tgbot/main.go` — раннер бота (новый файл, вне исходного списка
  владения — см. «Отклонения»; с `DATABASE_URL` подключает PostgresRegistry,
  без него честный warning про Mem).
- `StartTelegramBot` блокирует до конца ctx; пустой токен — явная ошибка.

### 3. `cmd/webui/handlers_approval.go` — страницы (server-side, без JS)
- `GET /approvals` — список ожидающих (id, task, ссылка на депло, саммари);
- `GET /approvals/{id}` — деталь: run/task, BaseURL, саммари QA, textarea
  фидбека + кнопки «Одобрить»/«Отклонить»;
- `POST /approvals/{id}/decide` — форма `action=approve|reject`+`feedback`
  (trim), фидбек только с пробелами = reject без фидбека (отбит с подсказкой);
  после успешного решения redirect на список с заметкой; повторное решение →
  «уже решено — сигнал не отправлен» (R8); сбой Temporal → 502, очередь не
  тронута, можно повторить.
- `cmd/webui/main.go` — ровно одна правка (разрешённая строка очереди):
  `queue: approval.NewRegistryQueue(registry.NewMem())`.
- Тесты страниц: `cmd/webui/handlers_approval_test.go` (новый файл, см.
  «Отклонения») — httptest поверх продакшн-очереди (RegistryQueue) с
  подменным Sender: список/деталь/404, approve→303+сигнал, двойной submit →
  один сигнал, reject без фидбека отбит, unknown id → no-op.

### 4. `internal/activities/notify.go`
Только статус комментариев (маркер `STUB (partial WP-7)` снят честно: каналы
готовы) + лог `queue_backend`. Сигнатуры и поведения не менялись; инъекция
очереди — через `Deps.Queue`, как и предписано.

## Проведено проверок (git-bash)

- `go test ./internal/approval/... -v` — **18 PASS / 0 FAIL**: идемпотентность
  (RegistryQueue: второй Decide → not-pending, ровно 1 сигнал; Mem: второй
  Decide → already-decided), содержимое сигнала в sender-моке (run-id,
  approved, feedback, DecidedBy, DecidedAt), форма вызова TemporalSender
  (имя сигнала `approval.decided`, workflow-id адресация), ошибка сигнала →
  очередь не тронута, MarkDecided-сбой не откатывает решение, шов
  `PendingEnqueuer`,telegram update→decision на фейковом Notifier (approve,
  reject+фидбек, /cancel, двойной тап, whitelist, /pending кнопки, лимит 64
  байта callback_data), парсинг whitelist.
- `cmd/webui`: 4 теста HTTP-контуров зелёны.
- Общие DoD: `go build ./...`, `go vet ./...` — чисто;
  `gofmt -l ./cmd ./internal` — пусто; `go test ./...` — все пакеты `ok`.
- Живая проверка web (live Temporal dev :7233, `go run ./cmd/webui`):
  `GET /healthz` → ok; `GET /approvals` отдаёт отрендеренную страницу
  очереди («Очередь пуста…», HTML ниже); `GET /approvals/unknown` → 404.

```
$ curl -s localhost:8091/healthz
ok
$ curl -s localhost:8091/approvals | grep -E "h1|colspan"
<h1>Approval-очередь</h1>
...
<tr><td colspan="5">Очередь пуста — ожидаем прогонов до стадии approval.</td></tr>
$ curl -s -o /dev/null -w "HTTP %{http_code}\n" localhost:8091/approvals/unknown
HTTP 404
```

## Известные ограничения

1. **Живой кросс-процессный прогон (worker→webui одним прогоном) невозможен
   до проводки** (см. следующий раздел): `cmd/worker/main.go` заморожен и не
   передаёт `Deps.Queue`, поэтому воркер пишет в свой in-process Mem; webui
   до мержа ниже — тоже в свой. Это и есть строка/строки интегратора, PLAN
   так и проектировал («полный контур — после WP-1»).
2. **Postgres в этой среде недоступен с хоста**: все подключения к
   `localhost:5433` падают `SASL auth: password authentication failed for
   user "temporal"`, хотя в контейнере `forge-postgres-1` тот же
   пользователь/пароль проходит (`psql -h 127.0.0.1` ok) и собственные
   интеграционные тесты WP-1 с `DATABASE_URL=postgres://temporal:***@localhost:5433/forge`
   сейчас тоже падают — т.е. это состояние инфраструктуры, не WP-7.
   Пробованный pg-smoke (RegistryQueue поверх реального `PostgresRegistry`:
   enqueue→upsert→list→get→mark-decided→строка decisions) упирается в тот же
   SASL. `docker restart` контейнера заблокирован политикой сессии —
   интегратору: пересоздать проброс порта и прогнать `go run` smoke из
   git-истории коммита WP-7 (скрипт был одноразовым, вывод — отказ SASL).
   Reset пароля (`ALTER USER temporal PASSWORD 'temporal'`) из контейнера
   не помог с хоста.
3. **Telegram без токена** — только моки (принято PLAN). Риск-メモ:
   `callback_data` ≤ 64 байта = «forge:ok:» + run_id; run_id =
   `forge-run-<task-id>`, id задач WP-1 короткие — тест фиксирует лимит.
4. Мусорных состояний обратной совместимости нет: старые плейсхолдерные
   маршруты `GET /approvals`/`POST /approvals/decide` заменены контрактом
   PLAN (`/approvals/{id}...`); внешних ссылок на них в репо не осталось.

## Проводка для интегратора (после мержа WP-7; единственное, что осталось)

1. **webui** — замена ОДНОЙ строки в `cmd/webui/main.go` (моя строка
   помечена комментарием). При `DATABASE_URL` создать `pg` до конструктора `app`:
   ```go
   reg, err := registry.NewPostgres(ctx, cfg.DatabaseURL) // иначе registry.NewMem()
   a := &app{
       ...
       queue:    approval.NewRegistryQueue(reg), // ← та же reg, что и в registry:
       registry: reg,
   }
   ```
2. **worker** — одна правка в `cmd/worker/main.go` (вне разрешённых
   исключений, значит делается интеграцией/архитектором):
   ```go
   var reg registry.Registry = registry.NewMem()
   if cfg.DatabaseURL != "" {
       pg, err := registry.NewPostgres(context.Background(), cfg.DatabaseURL)
       if err != nil { log.Error("registry", "err", err); os.Exit(1) }
       defer pg.Close()
       reg = pg
   }
   w.RegisterActivity(activities.New(activities.Deps{Cfg: cfg, Registry: reg,
       Queue: approval.NewRegistryQueue(reg)}, log))
   ```
   После этого `RequestApproval` activity пишет в `pending_approvals`, и
   webui/tgbot (тот же DSN) видят очередь тем же кодом.
3. **Telegram-бот** — отдельным процессом: `TELEGRAM_BOT_TOKEN=...
   TELEGRAM_ALLOWED_CHAT_ID=<id>[,<id>...] DATABASE_URL=... go run ./cmd/tgbot`.
   Запрос архитектору (по процедуре PLAN): `TELEGRAM_ALLOWED_CHAT_ID` в
   env-карту `config.Config` (сейчас читается `os.Getenv` в двух местах —
   `cmd/tgbot` и заметки ниже — как и допускал PLAN).

## Замечено по ходу (не WP-7)

- `internal/activities/forge.go` пришёл из main с CRLF — валил общий gofmt-
  гейт; нормализовал переводы строк (патч 68/68 строк, только EOL).
- `github.com/go-telegram/bot v1.32.0`: задача заявляла его pre-required, но
  строки не было ни в go.mod main, ни в arch-истории (модуль лежал в кэше —
  ровно кейс `9cf1c3 build: add jackc/pgx/v5 ... go.mod line was missing`).
  Добавил `go get`-ом из кэша на ветке wp-7 (0 транситивных зависимостей;
  `go mod tidy` промоутил в direct require). При мерже go.mod конфликтует —
  резолвится как обычно tidy-коммитом после мержа.

## Итоговые команды приёмки

```
go test ./internal/approval/... -v   # 18 PASS
go build ./... && go vet ./...       # чисто
gofmt -l ./cmd ./internal            # пусто
go test ./...                        # все ok
```
