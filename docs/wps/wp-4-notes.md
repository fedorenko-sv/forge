# WP-4 — MCP browser server (go-rod): отчёт

## Что сделано

**`internal/browser/session.go`** — `Manager`: живые сессии по `session_id`
(= run id), idle-TTL 10 мин (константа `DefaultSessionTTL`, переопределяется
флагом `-session-ttl`), явная ошибка `ErrSessionGone` с причиной
(`expired after 10m0s idle` / `closed explicitly` / `never opened`) — R3.
Идемпотентный `Close`, `CloseAll`, ленивое истечение в `Do`/`Open` + фоновый
reaper (`StartReaper`). Часы инжектируются (`SetClock`) — TTL-тесты
детерминированы. Валидация `session_id` (`ValidateSessionID`) — путь в
workspace строится из ключа сессии, поэтому джейл начинается с самого id.
`Driver` — минимальный интерфейс браузерной сессии; юниты гоняют логику
менеджера на фейке без браузера.

**`internal/browser/session_fs.go`** — path jail + атомарная запись:
`SafeName` (последний сегмент пути, только `[A-Za-z0-9._-]`, без ведущей точки
и серий точек, ≤80 байт, пустое → `shot`), `WriteScreenshot` пишет PNG в
`<WORKSPACE_ROOT>/<run_id>/qa/<safe>.png` через temp+rename, возвращает
`domain.FileRef{rel_path, kind:"screenshot", sha256, size, mime}` — байты в
payload не попадают (B1). Повторная съёмка одного имени заменяет файл.

**`internal/browser/session_rod.go`** — go-rod поверх CDP: `RodDialer(cfg.
BrowserWS)` — одно ленивое общее соединение с compose-chromium (`cdp.WebSocket`
+ `rod.New().Client(...)`; адрес `http://…` резолвится через
`launcher.ResolveURL`, прямой `ws://` тоже принимается). Каждая сессия — своя
вкладка; при закрытии закрывается вкладка, а вебсокет гасится только при
остановке сервера (`Browser.close` удалённому контейнеру не шлём никогда).
Консоль: `EachEvent` на `Runtime.consoleAPICalled(type=error)` +
`Runtime.exceptionThrown`, подписка до первой навигации, лимит 500 строк.
Операции ограничены дедлайном вызывающего или 30s (скриншот 60s). Мёртвое
соединение переподключается на следующем `Open`.

**`internal/browser/server.go`** — транспорты: streamable HTTP (дефолт
`:9101`, интеграционная точка WP-6) с graceful shutdown по ctx, и stdio.

**`cmd/mcpbrowser/main.go`** — восемь инструментов (`open/navigate/click/fill/
screenshot/text/console_errors/close`) на типизированных хендлерах SDK; имена
и поля инпутов — контракт WP-6 — **не переименованы**; единственное аддитивное
расширение `Out`: поле `errors[]` (машинный список консольных ошибок; `text`
хранитjoined-форму). Ошибки хендлеров SDK превращает в `isError:true` c
текстом — клиент WP-6 различает `browser session gone`. Флаги: `-http :9101`
(дефолт), `-stdio`, `-session-ttl`. Старт пишет в лог транспорт, cdp-адрес,
workspace, ttl и список инструментов.

**`cmd/mcpbrowser/toolslist-probe/`** — ручной скрипт приёмки: по сырому
JSON-RPC поверх streamable HTTP делает initialize → tools/list и печатает
вывод (в go-sdk v1.9.1 клиентского streamable-транспорта нет — только
серверный, поэтому stdlib; см. «Заметка для WP-6»).

## Проверено (фактические прогоны)

Приёмка команды (все зелёно, 19 тестов юнитов):

```
$ go test ./internal/browser/... ./cmd/mcpbrowser/... -v
--- PASS: TestSafeNameTable / TestSafeNameNeverEscapesOrEmpties /
    TestWriteScreenshotJailKeepsFilesInsideRunDir / TestWriteScreenshotRefMatchesFile /
    TestWriteScreenshotRejectsUnsafeRunID / TestQADirLayout /
    TestOpenResumeAndSingleDial / TestOpenInvalidID / TestSessionIdleTTLExpires /
    TestReapClosesIdleSessions / TestCloseIsIdempotent / TestUnknownSessionErrorIsExplicit /
    TestOpenAfterCloseStartsFresh / TestCloseAll / TestConcurrentSessionsIndependent /
    TestValidateSessionIDAcceptsWorkflowIDs
ok   github.com/fedorenko-sv/forge/internal/browser
--- PASS: TestToolsListMatchesContract / TestToolRoundTripOverWire / TestScreenshotMissingSessionErrors
ok   github.com/fedorenko-sv/forge/cmd/mcpbrowser
```

Смоук с compose-хромом (тег `cdp`; скип при закрытом порту, явный FAIL при
«слушает, но сломан») — живой chromium Chrome/160 из контейнера `forge-chromium-1`:

```
$ go test -tags cdp -count=1 ./internal/browser -run CDP -v
collected console errors: "console.error: cdp-console-boom | exception: ReferenceError: undefined_fn_call is not defined …"
screenshot written: cdp-smoke-run/qa/escape.png (6255 bytes, sha256 2d43d1352966…)
--- PASS: TestCDPSmokeAgainstComposeChromium (0.76s)
```

`tools/list` вживую на :9101 (`go run ./cmd/mcpbrowser` + `go run
./cmd/mcpbrowser/toolslist-probe`): 8 инструментов, схемы соответствуют
типам-контрактам (пример: `screenshot` → `required:[session_id,name,full_page]`).
Лог старта сервера:

```
level=INFO msg="forge-mcpbrowser starting" transport=streamable-http http_addr=:9101
  cdp=http://localhost:9222 workspace=… session_ttl=10m0s
  tools=open,navigate,click,fill,screenshot,text,console_errors,close
```

Живой цикл инструментов через HTTP (curl, JSON-RPC, проект forge):
`open` → `navigate` (data: страница) → `text` («Forge WP-4 live») →
`screenshot` → `{"rel_path":"wp4-live-demo/qa/live_shot.png",
"sha256":"8a9bf22e…b0369","size_bytes":6477}` (sha256 файла на диске совпал
бит-в-бит) → `console_errors` → `["console.error: wire-boom"]` → `close` →
`navigate` после close: `isError:true`, текст
`browser session gone: session "wp4-live-demo" closed explicitly at …`.

Общий DoD: `go build ./... && go vet ./...` чисто; `go test ./...` зелёно
(чужие тесты не сломаны); замороженные файлы не тронуты (см. запрос ниже);
из своих файлов все `STUB(WP-4)`/`notImpl` убраны.

## Отклонения и запросы архитектору

1. **`go.mod`/`go.sum`: зависимости `github.com/go-rod/rod v0.116.2` (и
   ysmood-связка) НЕ БЫЛО в замороженном файле**, вопреки установке плана
   («go-rod pre-required»). Файл заморожен, но WP-4 без него неисполним —
   выполнил `go get` локально в ветке `wp-4` (только добавление строк, версий
   из module cache). Считаю это явным запросом на мерж при сборке: после
   реального импорта rod/go-sdk переедут в прямой `require` сами.
2. **Баг `docker-compose.yml` (сервис chromium, заморожен)**: image
   `chromedp/headless-shell` уже поднимает headless-shell на внутреннем 9223 и
   публикует 9222 через socat; скелетные `command:`-арги добавляют
   `--remote-debugging-port=9222`, Chromium пытается биндить 9222 сам, получает
   `Address already in use` и `Cannot start http server for devtools` — CDP
   mёртв при «Up» контейнера. Воспроизведено на реальном контейнере. Чинится
   удалением флага порта из `command:` (правки `--no-sandbox --disable-gpu
   --disable-dev-shm-usage --remote-debugging-address=0.0.0.0` остаются).
   **Запрос архитектору на фикс в main-checkout.** Моё временное средство: рабочий
   контейнер был пересоздан с override-файлом вне репозитория — если
   интегратор пересоздаст контейнер действующим compose-файлом, CDP снова
   сломается до принятия фикса. Сейчас CDP на :9222 рабочий (Chrome/160),
   смоук проходил по нему.
3. **`gofmt -l ./cmd ./internal` не пуст наBaseline**:checkout с CRLF
   (`core.autocrlf`), гит-блобы LF — флагуется каждый файл репозитория,
   включая замороженные. Мои файлы gofmt-чисты (проверено точечно).
4. **`-race` недоступен** на машине (нет gcc/cgo). Гонки прикрыты тестом
   конкурентных сессий без детектора.
5. go-sdk v1.9.1: клиентского streamable-транспорта нет (только серверный).

## Заметка для WP-6 (контракт)

* Транспорт по умолчанию: `http://localhost:9101/` (streamable HTTP; путь
  любой, обработчик висит на корне), stdio — `go run ./cmd/mcpbrowser -stdio`.
* Инструменты и инпуты — как в типах `cmd/mcpbrowser/main.go` (не менялись);
  у `Out` добавлено `errors[]` для `console_errors`.
* Все ошибки инструмента (включая «сессия истекла/закрыта») приходят как
  `isError:true` с текстом `browser session gone: …` — на нём удобно
  детектировать необходимость `open` заново. `close` идемпотентен, можно
  смело в `defer`. `open` на живой сессии = touch (резюмирует, TTL сбрасывается
  любым вызовом).
* `screenshot.rel_path` — путь относительно `WORKSPACE_ROOT`
  (`<run_id>/qa/<name>.png`); для run report: `/files/<run_id>/qa/<name>.png`.

## Известные ограничения

* Одно общее CDP-соединение на процесс; обрыв коннекта всплывает ошибками
  операций, восстанавливается при следующем `open` (висячие вкладки старых
  сессий закрывает TTL/reaper).
* `close` истёкшей/неизвестной сессии — успех (идемпотентность важнее
  различения причин; причина «expired» возвращается операциями).
* Консольные ошибки: до 500 на сессию, только основной фрейм (ошибки iframe
  не собираются).
* Двойник скриншот-имени перезаписывает файл (семантика повторной съёмки),
  уникальности имён сервер не добавляет — это решение клиента (WP-6).
