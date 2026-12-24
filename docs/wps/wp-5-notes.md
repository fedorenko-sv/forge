# WP-5 — Scaffold + codegen (Codex CLI) + deploy: отчёт

Ветка `wp-5`. Коммиты: `eaccfce` (код+тесты+scaffold), далее отчёт.
Ничего не пушилось.

## Что сделано

### `scaffold/landing/**` (новый)
Минимальный чистый лендинг без сборки: `index.html` + `styles.css` +
`app.js` (ванильный, RU-плейсхолдеры). Хуки для QA-проходов WP-6 гарантированы
id: `#hero-title`, `#hero-cta`, `#features`, `#about`, `#contact-form`,
`#contact-name`, `#contact-phone`, `#contact-message`, `#contact-submit`,
`#form-error`, `#form-success`; форма валидируется локально (без сети) и
ставит `data-submitted="true"` — детерминированный маркер для клика-тестов.

### `internal/sandbox/workspace.go`
`Workspace` = раскладка `<root>/<run_id>/{artifact,logs,.codex}`.
`Prepare(runID)` — create-свежей копии scaffold с перезаписью (re-gen
сначала сносит `artifact/`, затем `copyFile` пишет через tmp+rename —
полупустой файл после kill невозможен). `SafeRunID` — whitelist одного
сегмента пути (первая линия path-jail). `FileRef` (sha256+size+mime по
расширению), `DirRef` — агрегатный sha256 по отсортированному манифесту
`rel sha256 size` (детерминированно), `ListFiles/CountFiles`.
`DefaultScaffoldDir()` — `FORGE_SCAFFOLD_DIR` или поиск `scaffold/landing`
от cwd вверх (config.Config заморожен, env- knob живёт здесь).

### `internal/sandbox/codex.go`
- `Runner`-контракт + `BuildPrompt` (EN-инструкции, RU-контент, обязательные
  id-хуки, «static only, no network/build»).
- `FakeRunner` (`FORGE_CODEGEN_FAKE=1`): детерминированная подмешка —
  плейсхолдер-бренд `Название компании` → бренд из брифа + манифест
  `forge-changes.json`; тот же Activity-контракт, сеть/LLM не трогает.
 Honours ctx (проверено тестом отмены). Тесты дают тот же sha256 дерева на
  одинаковом входе.
- `CodexRunner`: headless `codex exec` в Docker по спецификации — один
  контейнер на попытку (`--rm`), volume `<runDir>:/work`, workdir
  `/work/artifact`, `$CODEX_HOME=/work/.codex` (пишем `config.toml` с
  кастомным OpenAI-совместимым провайдером из cfg.LLM*), секрет
  **только** через `--env-file` (0600, в `logs/codex.env`; тест
  `TestCodexConfigTOMLNoSecret` гарантирует отсутствие ключа в config),
  сеть по умолчанию `none` (изоляция sandbox; гейлер LLM — `FORGE_CODEGEN_NETWORK`),
  `--user 10000:10000`, volume-run-timeout `FORGE_CODEGEN_TIMEOUT` (12m <
  StartToClose 15m) + явный `docker stop` контейнера при смерти ctx (Windows:
  kill CLI не убивает контейнер). Лог — `logs/codex.log` (FileRef kind "log").
- `RunWithHeartbeats` — B2-драйвер: первый beat сразу, далее тик 12 с
  (полоса 10–15 с) с `{files, elapsed_s}`; сам sandbox не импортирует Temporal.

### `internal/sandbox/static.go`
`StaticServer` — singleton-на-адрес (`EnsureStaticServer`, идемпотентен для
re-deploy), ленивый старт **внутри** первой Deploy (`cmd/worker/main.go` не
тронут). Маршрут `GET /<run_id>/<rel>` → `<root>/<run_id>/artifact/<rel>`
(rel=="" → index.html): URL-decode → `path.Clean` → whitelist run-id →
jail-префикс-проверка → `os.Stat`. Отдача через `http.ServeContent`, НЕ
`http.ServeFile`: последний 301-редиректит прямой запрос `*/index.html`
(классика FileServer), а DoD требует голого 200 (тест с `CheckRedirect`
фиксирует). 405 на не-GET, 404 на чужие runs/несуществующее.

### `internal/activities/codegen.go` (STUB(WP-5) убран)
`Codegen`: prepare → runner (fake по env, иначе `CodexRunner` из cfg.LLM*)
под `RunWithHeartbeats` → `DirRef("artifact")` + `FileRef(artifact/index.html)`
+ LogRef; cost `Estimated=true` (агентный spend активности неизвестен —
честно по R7). Без внутренних ретраев. `Deploy`: проверка артефакта, lazy
singleton-сервер на `cfg.DeployStaticAddr`, `BaseURL = DeployBase/<run_id>/`.

### Попутный блокер, который пришлось починить (вне моих файлов, 1 строка)
`worker.RegisterActivity(*Forge)` регистрирует **каждый** экспортированный
метод; `Forge.RunWorkspace() string` (возврат без `error`) ронял воркер
паникой на старте — скелетный воркер не запускался вообще. Метод сделан
неэкспортируемым (`runWorkspace`), путь-контракт не изменился, внешних
потребителей в дереве не было (`grep` проверен). Правка в `forge.go` —
минимально возможная; alternatives (`RegisterActivityWithOptions`) требует
правки замороженного `main.go`. **Нужна ратификация архитектором.**

## Приёмка

### 1. `go test ./internal/sandbox/... -v` — зелёно (17/17)
```
--- PASS: TestPrepareCopiesScaffold
--- PASS: TestPrepareOverwritesOnRegeneration
--- PASS: TestPrepareRejectsUnsafeRunID
--- PASS: TestFileRefSHA256Correctness
--- PASS: TestFileRefEscapesRejected
--- PASS: TestDirRefDeterministic
--- PASS: TestFakeRunnerEditsScaffold
--- PASS: TestFakeRunnerDeterministic
--- PASS: TestFakeRunnerHonoursContextCancel
--- PASS: TestBuildPromptContent
--- PASS: TestCodexConfigTOMLNoSecret
--- PASS: TestRunWithHeartbeats
--- PASS: TestRunWithHeartbeatsPropagatesError
--- PASS: TestStaticServerServesJailedArtifact
--- PASS: TestStaticServerJailRejectsEscapesAndUnknownRuns
--- PASS: TestStaticServerMethodAndMissing
--- PASS: TestEnsureStaticServerSingleton
ok  github.com/fedorenko-sv/forge/internal/sandbox	0.667s
```
Покрыты все четыре пункта приёмки: prepare-копия (вкл. перезапись при
ре-гене и jail run-id), fake-codegen, static server (jail + редирект-free
200), sha256 (эталон через crypto/sha256 + детерминизм DirRef).
Плюс сквозной activity-тест `TestCodegenDeployFakePath`
(`internal/activities`): Codegen→regen→Deploy→HTTP GET на живом
синглтоне→Deploy-без-артефакта-падает.

### 2. Ручной live-smoke fake-путём (живой worker) — СДЕЛАН
Инфра: контейнер Temporal из compose-сета стартовал и упал
(`POSTGRES_SEEDS env must be set if DB is postgres12` — конфиг
`docker-compose.yml`, заморозка WP-1/архитектора; комент в notes ниже).
Поэтому для смоука поднят временный dev-сервер Temporal
(`temporalio/auto-setup:1.29.7 temporal server start-dev`, порт 17233,
удалян после), general compose-сет не трогал.

Воркер: `FORGE_CODEGEN_FAKE=1 go run ./cmd/worker`, затем
`temporal workflow start --type ForgePipeline` (id `forge-run-wp5smoke`):

```
GET  http://localhost:8095/forge-run-wp5smoke/index.html  -> 200 (scaffold html, brand из брифа)
GET  .../styles.css -> 200
GET  /forge-run-wp5kill2/index.html  (после kill-демо, см.3) -> 200
traversal (4 варианта ../, %2e%2e, ..%2f)               -> 404
unknown run                                              -> 404
POST                                                     -> 405
```

### 3. Kill-демо B2 — проверено на живом движке
Прогон `forge-run-wp5kill2` с `FORGE_CODEGEN_FAKE_DELAY=3s` (новый env-knob,
 растягивает fake-ран для WP-9). Worker убит mid-codegen; история Temporal:
```
21:37:39 Codegen scheduled  heartbeatTimeout=30s startToClose=900s maxAttempts=2
21:37:39 Codegen attempt 1  identity 40068@CRL-WS-25@   <- worker убит здесь
21:38:20 Codegen attempt 2  identity 16280@CRL-WS-25@
         lastFailure: "activity Heartbeat timeout" (TIMEOUT_TYPE_HEARTBEAT)
21:38:32 Deploy/BrowserQA/RequestApproval attempt 1, run -> awaiting approval
```
Детект смерти по heartbeat-timeout (не по StartToClose): последний beat
21:37:39 → timeout 21:38:09 → retry-backoff 10 с → attempt 2 стартовала
21:38:20, то есть ~33–41 с от kill до возобновления — контракт «≤45 с» (B2)
выдержан. Прогон продолжился тем же workflow с сохранённого workspace;
аномалия «повторной оплаты» не возникла — fake идемпотентен, реальная ветка
пишет манифест поверх.

### 4. Общий DoD
- `go build ./... && go vet ./...` — чисто;
- `go test ./...` — зелёно (activities/sandbox/domain/llm);
- `gofmt -l` — **мои файлы чисты**; репозиторийные pre-existing файлы
  помечаются gofmt из-за CRLF в working tree (git-bash checkout,
  `core.autocrlf=false`, файлы закоммичены с CRLF-байтами) — трогать чужие
  файлы не стал; чинится одной реформат-коммит-волной на уровне репо;
- замороженные файлы: `go.mod/go.sum`, `domain/**`, `orchestrator/**`,
  `config.go`, интерфейсы швов, `cmd/**`, `docker-compose.yml` — не тронуты
  (единственная правка вне владения: unexport `RunWorkspace`, см. выше);
- `STUB(WP-5)`/panic из `codegen.go` удалены полностью.

## Известные ограничения / честно

1. **CodexRunner не прогонялся против реального образа.** Блокер — нет
   pre-baked образа с Codex CLI (`FORGE_CODEGEN_IMAGE` пуст; сборка образа
   с npm-глобал `@openai/codex` + сетевой доступ вне_doD WP-5, Go часть —
   только spec: аргументы `docker run`, конфиг-провайдер, env-file, jail).
   Флаг fake-пути покрывает e2e/CI (и покрыт — п.2/3). Тесты контура идут
   через тот же `Runner`-контракт, так что замена подмены на реальный образ
   — внешний шаг, логику активностей не меняющий.
2. **docker-compose Temporal падает** (`POSTGRES_SEEDS` не задан при
   `DB=postgres12` в `temporalio/auto-setup:1.29.7`; нужен
   `POSTGRES_SEEDS=postgres` + `POSTGRES_DB=temporal` в env сервиса).
   Файл заморожен за WP-1/архитектором — передаю как факт, сам не чинил.
3. `DeployBase` (`FORGE_DEPLOY_BASE_URL`) — доверенный env: внутренний URL
   сервиса; сам сервер слушает `cfg.DeployStaticAddr`.
4. Мелкий контрактный нюанс: `CodegenInput` не несёт Task.Brief, промпт/фейк
   строят бренд из `Spec.Summary` — единственный авторитетный вход стадии.
5. Синглтон статик-сервера keyed по строке адреса (т.е. все Deploy одного
   воркера делят `:8095`); после падения процесса сервер поднимется при
   первой следующей Deploy — артефакты на томе, URL не меняется.

## Env-knobs WP-5 (запрошены в env-карту через notes; читаются напрямую)
| Переменная | Назначение | Дефолт |
|---|---|---|
| `FORGE_CODEGEN_FAKE` | `1` → детерминированный fake-раннер | — |
| `FORGE_CODEGEN_FAKE_DELAY` | длительность чанка fake-работы (kill-демо WP-9) | `0` |
| `FORGE_SCAFFOLD_DIR` | явный путь scaffold-шаблона | поиск `scaffold/landing` |
| `FORGE_CODEGEN_IMAGE` | образ с Codex CLI | пуст → ошибка реального пути |
| `FORGE_CODEGEN_NETWORK` | docker network sandbox-контейнера | `none` |
| `FORGE_CODEGEN_TIMEOUT` | volume-run-timeout docker-попытки | `12m` |
| `FORGE_CODEGEN_DOCKER_BIN` | бинарь docker | `docker` |

Зависимостей новых не понадобилось — только stdlib + уже объявленные
`go.temporal.io/sdk` (activity.RecordHeartbeat) и `internal/domain`.
