# WP-3 — Текстовые стадии Score/Plan/Spec + replay-тесты workflow

Ветка `wp-3`. Объём по docs/PLAN.md §WP-3 выполнен полностью, сеть не
использовалась (temporal test environment + мок `Deps.Chat`).

## Что сделано

### Текстовые стадии (`internal/activities/text.go`)
- `Score`, `Plan`, `Spec` — по одному вызову `llm.Structured` поверх
  `Deps.Chat`; JSON-режим только подсказка, схема — наши Go-типы + `Validate()`
  и bounded repair-цикл внутри `llm.Structured` (R2). Ретраев внутри активностей
  нет — политику держит workflow (без двойного умножения).
- Вызов идёт через пакетный дженерик `askStage[T]`, а не через `any`:
  методы Go не могут иметь параметры типа, а проброс `any` в
  `llm.Structured` молча сломал бы валидацию схемы (T вывелся бы в `any`).
- Стоимость: `costFromUsage` — токены из usage провайдера, флаг `Estimated`
  наследуется (R7); ₽ — демо-эвристика `approxRublesPer1KTokens = 0.3`
  (константа в text.go, зашкаливать за экономику из ревью не должна).
- Reject-раунд: при `SpecInput.Feedback != ""` текст вставляется в user-промпт
  блоком `HUMAN REVIEW FEEDBACK (обязательно к применению)`, а `FeedbackApplied`
  гарантированно непустой даже если модель проигнорировала поле — fallback
  дословно повторяет фидбек (аудит-контур цикла reject не бывает пустым).
- LABELS брифа сортируются перед рендером — байт-стабильный промпт.

### Промпты
- `internal/activities/prompts/{score,plan,spec}.md`, подключены `go:embed`.
  Осознанное размещение: PLAN допускает «константами в этот же файл или
  prompts/подкаталог своего авторства»; корневой `prompts/` недоступен
  `go:embed` (только внутри дерева пакета), а чтение с диска в рантайме
  ломает worker при запуске не из корня репозитория. Итого — свой
  подкаталог внутри пакета, который я владею.
  Все файлы начинаются с маркера `FORGE_STAGE:<stage>` — по нему ключуются
  фикстуры `llm.NewStageMock` / `cmd/mockllm` (демо-путь без ключей жив).
  Тест `TestStagePromptsCarryMockllmMarkers` сторожит маркер.

### Replay-тесты workflow (`internal/orchestrator/workflow_test.go`)
`testsuite.WorkflowTestSuite` + рукописный фейк `orchestrator.Activities`
(compile-time проверка), покрывающий весь список PLAN:
| Кейс | Тест |
|---|---|
| happy → done, сигналу approve, реестр стадий по каноническому порядку | `TestHappyPathApproveDone` |
| агрегат `RunOutcome.Cost` + стоимость на каждом `StageRun`, `Estimated` OR'ится | `TestCostAggregationAcrossStages` |
| QA-fail → авто-реген codegen с фидбеком вердикта, Spec НЕ перевызывается, `SpecFeedbacks` не пачкается | `TestQAFailRegeneratesCodegenWithoutSpecRecall` |
| лимит QA (`MaxAutoRegens=1`) → `failed_qa`, approval не запрошен, ошибки нет | `TestQABudgetSpentFailsQA` |
| reject с фидбеком → второй `Spec` с непустым `Feedback`, `RejectRounds=1` | `TestRejectRoundRecallsSpecWithFeedback` |
| 3 reject при `MaxRejects=2` → `failed_reject_limit`; score/plan — один раз на workflow | `TestRejectLimitExhausted` |
| битый вход → падение до первой активности | `TestWorkflowInputValidation` |

Сигналы подаются `RegisterDelayedCallback` (0s/1s/2s): именованные события
виртуального времени идут строго до 24-часового таймера ожидания approval,
поэтому порядок reject→reject→reject / reject→approve детерминирован.

### Тесты активностей (`text_test.go`, `factory_test.go`)
- Все три стадии прогнаны против `llm.NewStageMock()` — тех же фикстур, какие
  отдаёт HTTP-сервер `cmd/mockllm`; проверены значения, маппинг usage→Cost,
  форма запроса (`StageHint`, модель, `JSONMode`, маркер в system-промпте,
  бриф/labels в user-промпте).
- Битая по схеме схема эскалирует ошибкой после `1+DefaultMaxRepairs` вызовов;
  ошибка чата транслируется всеми тремя стадиями; `Estimated` из оценочного
  usage доезжает до `domain.Cost`.
- `factory_test.go`: дефолты `activities.New` (nil Chat → StageMock → demo-путь
  работает с нулевой конфигурацией) + сторож «чужие стабы не сломаны»
  (Codegen/Deploy/BrowserQA/RequestApproval — схемы валидны, очередь Mem
  принимает).

## Что проверено командой

```
$ go build ./... && go vet ./...        # чисто
$ go test ./internal/orchestrator/... ./internal/activities/... -v
# 7 тестов оркестратора + 11 тестов активностей — все PASS (вывод ниже)
$ go test ./...                         # зелёно целиком, чужие тесты не сломаны
```

Полный вывод приёмки (`-v`): все 18 тестов `--- PASS`, `ok
internal/orchestrator`, `ok internal/activities` (2026-12-25, Go 1.27.5).

## Известные ограничения / замечения другим WP

1. **gofmt CRLF — baseline-аномалия, не моя.** В рабочем дереве все
   ранее существовавшие файлы (включая замороженные: `internal/llm/*`,
   `internal/domain/*`, `cmd/**`) лежат с CRLF, и `gofmt -l ./cmd ./internal`
   помечает их все на чистом checkout — DoD-пункт «gofmt пусто» невыполним без
   переконвертации чужих/замороженных файлов, чего я не делал. Свои файлы
   (`text.go`, `text_test.go`, `factory_test.go`, `workflow_test.go`,
   prompts) — LF, `gofmt -l` по ним пусто. Решает архитектор на мерже
   (`.gitattributes` + `git add --renormalize`).
2. **Стаб WP-5 Deploy склеивает URL без слэша**: `trimSlash(DeployBase) +
   runID + "/"` при дефолтном `FORGE_DEPLOY_BASE_URL=http://localhost:8095/`
   даёт `http://localhost:8095run-9/`. Файл чужой — не трогал; в
   `factory_test.go` проверкам только валидность и вхождение run-id, баг
   передан в WP-5 через эту заметку.
3. ₽ в стоимости текстовых стадий — демонстрационная эвристика (константа),
   реальные тарифы провайдера в конфиге не заведены; WP-8 при желании
   перекроет интерцептором.
4. Живого прогона через `cmd/mockllm` здесь нет намеренно (WP-3 network-free);
   эквивалент демо-пути закрыт юнит-тестами на `NewStageMock` — фикстуры те же.

## Файлы

- переписан: `internal/activities/text.go` (стабы-маркеры `STUB(WP-3)` удалены)
- новые: `internal/activities/prompts/{score,plan,spec}.md`,
  `internal/activities/text_test.go`, `internal/activities/factory_test.go`,
  `internal/orchestrator/workflow_test.go`, `docs/wps/wp-3-notes.md`
- замороженные файлы не тронуты; `go.mod`/`go.sum` не менялись.

Коммиты: `feat(activities): WP-3 text stages...`,
`test(orchestrator): WP-3 replay tests...`, `docs(wp-3): notes`.
