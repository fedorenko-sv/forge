# WP-2 — OpenAI-клиент и mockllm: отчёт

Ветка `wp-2`. Коммиты: `1000cf8` (клиент + httptest-тесты), `1d855ec`
(mockllm-флаг + wire-тесты), третий — этот отчёт.

## Что сделано

### `internal/llm/openai.go` — `OpenAIChat.Chat`

- `POST {BaseURL}/chat/completions`, заголовок `Authorization: Bearer <APIKey>`
  (пустой ключ — заголовок не шлётся), `Content-Type: application/json`.
- **Таймаут:** на каждый вызов `context.WithTimeout(ctx, HTTPTimeout сек)`
  (0 → 120 с). Дедлайн вызывающего (activity-таймаут Temporal) всегда
  приоритетнее — клиент без собственного client-level timeout. Ретраев здесь
  нет — ими рулит RetryPolicy оркестратора (architecture-review).
- **Маппинг ошибок:**
  - `4xx` → `temporal.NewNonRetryableApplicationError(msg,
    "llm_api_client_error", nil, status)` — активити падает сразу, workflow не
    ретраит; в текст ошибки кладётся обрезанное (500 симв.) и очищенное от
    управляющих символов тело ответа, API-ключ в сообщения не попадает;
  - `5xx`, сетевые ошибки, ошибки декодирования → обычные `error` — ретраит
    workflow.
- **Vision:** сообщения с `Images` уходят как `content`-parts
  `[{type:"text"}, {type:"image_url", image_url:{url:"data:..."}}]`;
  `ImageRef.DataURI` проходит насквозь, `ImageRef.Path` читается с диска и
  base64-ится в data: URI (mime по расширению, дефолт `image/png`).
  Отсутствующий файл не роняет вызов — в parts идёт явная текстовая пометка
  `[image unavailable: …]` (судья видит отсутствие доказательства, а стадия
  не тонет из-за гонки записи скриншота).
- **Usage (R7):** нет `usage` (или все нули) → `chars/4` по текстовому содержимому
  запроса и ответа, `Estimated=true`. В оценку намеренно НЕ входят base64
  картинок — эвристика текстовая, как и требует R7 («маркировать оценкой»).
- **JSONMode** → `"response_format": {"type":"json_object"}`; `Temperature`,
  `MaxTokens` пробрасываются.

### `cmd/mockllm`

- Контракт маркеров `FORGE_STAGE:<stage>` сохранён без изменений (диспетч —
  прежний `llm.MockChat`).
- Новый env-флаг `MOCKLLM_BAD_SCHEMA=N`: первые N запросов получают HTTP 200
  с prose-ответом вместо JSON — этого хватает, чтобы `llm.Structured` ушёл в
  repair-цикл; с запроса N+1 сервер здоров. Счётчик потокобезопасный, каждый
  «битый» ответ пишется в лог со стадией и остатком. `MOCKLLM_ADDR` — как был.
- Обработчик вынесен в `newServer(log, mock, badFirstN)` — тот же код
  проверяется и in-process тестами, и живым `go run`.

### Тесты

- `internal/llm/openai_test.go` (httptest): happy (Bearer/путь/тело/usage),
  JSONMode+параметры, usage-missing→estimated, all-zero usage→estimated,
  401→ApplicationError c `NonRetryable()==true` и без утечки ключа,
  502→обычная ошибка, refused-connection→обычная ошибка, дедлайн ctx
  родителя, vision parts (файл→data: URI c побайтовым round-trip + inline
  DataURI), отсутствующий файл→текстовая пометка.
- `cmd/mockllm/main_test.go` (wire, httptest.NewServer вокруг реального
  хэндлера): score/plan через `llm.Structured` по маркерам; judge с vision-
  сообщением; `MOCKLLM_BAD_SCHEMA=2` → repair-цикл восстанавливается и
  приземляется на штатную фикстуру; `/healthz`.
- `cmd/mockllm/main_live_test.go` (тег `live`): прогон против запущенного
  `go run ./cmd/mockllm` на :8999, скипается если сервер не поднято.

## Приёмка (вывод дословно)

### `go test ./internal/llm/... ./cmd/mockllm/... -v` (фрагмент)

```text
=== RUN   TestOpenAIChatHappyPath
--- PASS: TestOpenAIChatHappyPath (0.02s)
=== RUN   TestOpenAIChatJSONModeSetsResponseFormat
--- PASS: TestOpenAIChatJSONModeSetsResponseFormat (0.00s)
=== RUN   TestOpenAIChatMissingUsageEstimated
--- PASS: TestOpenAIChatMissingUsageEstimated (0.01s)
=== RUN   TestOpenAIChatZeroUsageTreatedAsMissing
--- PASS: TestOpenAIChatZeroUsageTreatedAsMissing (0.01s)
=== RUN   TestOpenAIChat4xxIsNonRetryable
--- PASS: TestOpenAIChat4xxIsNonRetryable (0.00s)
=== RUN   TestOpenAIChat5xxIsRetryable
--- PASS: TestOpenAIChat5xxIsRetryable (0.00s)
=== RUN   TestOpenAIChatNetworkErrorRetryable
--- PASS: TestOpenAIChatNetworkErrorRetryable (0.00s)
=== RUN   TestOpenAIChatContextDeadline
--- PASS: TestOpenAIChatContextDeadline (0.03s)
=== RUN   TestOpenAIChatVisionContentParts
--- PASS: TestOpenAIChatVisionContentParts (0.01s)
=== RUN   TestOpenAIChatVisionMissingFileDegradesToTextNote
--- PASS: TestOpenAIChatVisionMissingFileDegradesToTextNote (0.01s)
=== RUN   TestStructuredHappyPathStripsFences
--- PASS: TestStructuredHappyPathStripsFences (0.00s)
=== RUN   TestStructuredRepairLoopRecovers
--- PASS: TestStructuredRepairLoopRecovers (0.00s)
=== RUN   TestStructuredGivesUpAfterBound
--- PASS: TestStructuredGivesUpAfterBound (0.00s)
=== RUN   TestMockStageFixturesAreSchemaValid
--- PASS: TestMockStageFixturesAreSchemaValid (0.00s)
PASS
ok  	github.com/fedorenko-sv/forge/internal/llm	3.010s
=== RUN   TestStageMarkersOverTheWire
--- PASS: TestStageMarkersOverTheWire (0.02s)
=== RUN   TestVisionJudgeOverTheWire
--- PASS: TestVisionJudgeOverTheWire (0.01s)
=== RUN   TestBadSchemaFlagDrivesRepairLoop
--- PASS: TestBadSchemaFlagDrivesRepairLoop (0.15s)
=== RUN   TestHealthz
--- PASS: TestHealthz (0.00s)
PASS
ok  	github.com/fedorenko-sv/forge/cmd/mockllm	3.107s
```

### Полный `go test ./...`

```text
ok  	github.com/fedorenko-sv/forge/cmd/mockllm	0.499s
ok  	github.com/fedorenko-sv/forge/internal/domain	0.091s
ok  	github.com/fedorenko-sv/forge/internal/llm	0.395s
(остальные пакеты — [no test files])
```

### Живой smoke: `go run ./cmd/mockllm` (обычный режим)

```text
== healthz ==
ok
== score stage via curl ==
{"choices":[{"finish_reason":"stop","index":0,"message":{"content":"{\"score\":0.82,\"red_flags\":[],\"rationale\":\"clear scope, fair budget, fixed deadline\"}","role":"assistant"}}],"created":1798147238,"id":"mock-1798147238323","model":"mock-model","object":"chat.completion","usage":{"completion_tokens":90,"prompt_tokens":300,"total_tokens":390}}
```

`go test ./cmd/mockllm -run Live -tags live -v` против этого же сервера:

```text
=== RUN   TestLiveMockllmScoreStage
    main_live_test.go:39: live mockllm OK: score=0.82 usage={PromptTokens:300 CompletionTokens:90 Estimated:false}
--- PASS: TestLiveMockllmScoreStage (0.02s)
PASS
ok  	github.com/fedorenko-sv/forge/cmd/mockllm	0.255s
```

Контракт маркеров при content-parts (vision) тоже держится —
`FORGE_STAGE:plan` с parts-массивом вернул штатный план-JSON.

### Живой smoke: `MOCKLLM_BAD_SCHEMA=2 go run ./cmd/mockllm`

```text
== req#1 ==
{"choices":[{...,"message":{"content":"Sorry, I could not format the answer as JSON this time.",...}},..."usage":{"completion_tokens":12,"prompt_tokens":40,"total_tokens":52}}
== req#2 ==
{"choices":[{...,"content":"Sorry, I could not format the answer as JSON this time.",...}
== req#3 ==
{"choices":[{..."content":"{\"score\":0.82,\"red_flags\":[],\"rationale\":\"clear scope, fair budget, fixed deadline\"}",...,"usage":{"completion_tokens":90,"prompt_tokens":300,"total_tokens":390}}
== server log ==
level=INFO msg="forge mockllm listening" addr=:8999 bad_schema_first_n=2 ...
level=INFO msg="mockllm: forced bad-schema reply" stage=score remaining=1
level=INFO msg="mockllm: forced bad-schema reply" stage=score remaining=0
```

То есть ровно первые 2 ответа битые, третий — штатный;
`TestBadSchemaFlagDrivesRepairLoop` показывает, что `llm.Structured`
против этого сервера доходит до валидной фикстуры через repair-цикл.

### DoD

```text
go build ./... && go vet ./...   — чисто
gofmt -l ./cmd ./internal        — пусто
go test ./...                    — зелёно (см. выше)
замороженные файлы               — не изменены (git diff пуст по ним)
panic("WP-2…") и ErrNotImplemented из openai.go убраны; из mockllm-стаба — без остатка
```

## Известные ограничения

- Оценка токенов chars/4 считает только текст; vision-часть (base64) в
  prompt-оценку не входит — при отсутствии usage она занижает prompt-стоимость
  judge-вызовов. Это согласовано с R7 («оценка, помеченная как оценка»).
- `llm_api_client_error` выбирает не-ретрай для всех 4xx, включая редкие
  «временные» 429 у отдельных шлюзов. Для 429 c retry-after ретрай был бы
  уместнее — решение за оркестратором, если понадобится, уточним семантику
  через архитектора (тип ошибки позволяет ветвиться по `details[0]=status`).
- Тег `live` для проверки живым mockllm: `go test ./cmd/mockllm -run Live
  -tags live` (в PLAN вариант пути был `./internal/llm` — файл с тегом
 放在了 `cmd/mockllm`, т.к. владение тестами `internal/llm` ограничено
  `openai_test.go`).
- Зависимости: новых нет, хватило stdlib + уже требуемого `go.temporal.io/sdk`.
