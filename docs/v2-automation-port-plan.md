# План переноса V2-автоматизации upstream в форк axisrow/agent-orchestrator

Статус: **исторический анализ и план, не реализация**. Исходный отчет от 2026-12-25; снимок upstream `dcbd934a31` (2026-12-23), fork/main на момент анализа указан в тексте. 2026-12-28 проверены доступность и merged-статус десяти основных PR по GitHub, уточнено авторство #11300. Остальные оценки и состояние форка относятся к снимку; перед реализацией требуется новая сверка. Этот документ не включает V2 и не меняет код.

Решения владельца, зафиксированные в плане:
- Переносим **только автоматизацию** Aditi/neversettle17-101 (V2-стек + #6955).
- Новый UI (линия Annieeeee11: bots-интерфейс, Kanban-перемены) — **вне переноса**. Действующий интерфейс форка и V1 не трогаем; для нужных статусов/режима — минимальный read-адаптер в существующем UI.
- Каждый ход помечается human/automation (#572 форк уже даёт механику); ручное вмешательство — исключение, фиксируется фактом.
- Авто CI/review/merge — только по проверенным правилам SuperAO-гейтов, без регрессий.

---

## 1. Подтвержденная карта PR (upstream `Untrivial-ai/agent-orchestrator`)

### 1.1 V2-стек преимущественно neversettle17-101, все MERGED

| PR | Merged (UTC) | Тема | Автоматизационное ядро (что берём) |
| --- | --- | --- | --- |
| [#11300](https://github.com/OrchestratorInc/agent-orchestrator/pull/11300) | 12-13 | mcp: session_wait через daemon task route | Блокирующее ожидание завершения сессии воркером/оркестратором (`mcpserver/orchestration.go`, task route, `conversation_task_status`) |
| [#11477](https://github.com/OrchestratorInc/agent-orchestrator/pull/11477) | 12-16 | wake outcomes, digest, user follow-ups, report retention | Исходы wake, дайджест, follow-ups к пользователю, retention отчётов. Миграция `20261215102110633_orchestrator_wake_outcomes.sql` |
| [#11219](https://github.com/OrchestratorInc/agent-orchestrator/pull/11219) | 12-16 | **Ядро V2** (+9564/−227, тесты +5621): identity `orchestrator.yaml` вместо OBJECTIVE.md, wake flow, follow-ups, pause, routines, `ao orchestrator` CLI, router `orchestratorevent` | Событийный роутер, identity, routines, pause/unpause, CLI (`ao orchestrator/wake/follow-up/report/routine`). Консолидация закрытых #11068/#11363/#11366; #10678 уже влит; #10732 (retire bots) — отдельно, UI-линия, не переносим |
| [#11686](https://github.com/OrchestratorInc/agent-orchestrator/pull/11686) | 12-17 | воркеры报告 done/blocked/waiting; оркестратор координирует без правок файлов | Отчёт воркера о состоянии + blocked-отчёты. Миграция `20261217160000000_orchestrator_blocked_reports.sql`, `worker_guard` |
| [#12091](https://github.com/OrchestratorInc/agent-orchestrator/pull/12091) | 12-21 | objective rules, routines, GitHub PR watches | `observe/prwatch` watcher, миграция `20261220140754261_orchestrator_pr_watches.sql`, project identity store. **frontend-часть не переносим** |
| [#12337](https://github.com/OrchestratorInc/agent-orchestrator/pull/12337) | 12-22 | один V2 для local и AO Cloud; shared `pkg/orchestratorv2` + `pkg/orchestratorshell` (allow-list), V1-доступ для V2-субагентов | Берём shared-пакеты и локальную ветку. Cloud-компаньон (`ao-control-plane#578`) — приватный, скип (форк = self-hosted). Тест `useWorkspaceQuery.cloud-kanban.test.ts` — UI, не переносим |
| [#12345](https://github.com/OrchestratorInc/agent-orchestrator/pull/12345) | 12-23 | тише отчёты/PR-watch; refresh работающих оркестраторов после обновления | Миграция `20261222063955221_orchestrator_prompt_launches.sql`, `harness_release_store` |
| [#12476](https://github.com/OrchestratorInc/agent-orchestrator/pull/12476) | 12-23 | локальный V2-оркестратор: всё, кроме repo changes и publishing | `chatdriver/localshell/block_git/block_files/block_scan` — permission allow-list, security-поверхность |
| [#12579](https://github.com/OrchestratorInc/agent-orchestrator/pull/12579) | 12-24 | выбор agent/model/effort для нового оркестратора | **UI (desktop+mobile) — не переносим** (вне задачи) |

Смежные коммиты той же линии (окно origin/main): #12358 (mention orchestrators — chat UI, skip), #12569 (sidebar, UI, skip), telemetry adoption/switch-backs (полезно, но опционально).

### 1.2 Атрибуция ревью — [#6955](https://github.com/OrchestratorInc/agent-orchestrator/pull/6955) (MERGED 2026-11-19, автор **jimzrt** — не Aditi)

«Tell the worker when an AO review run finishes»: исход получает **запрашивающая сессия**; исходы `approved / changes_requested / failed / cancelled / superseded`, у failed/cancelled/superseded — recorded reason; в нотисе PR, reviewed commit, run, ревьюер (+модель). Human-triggered и scheduled ревью completion-нотис не queue-ят; sync-ошибка триггера возвращается в CLI. Миграции: `20261022081903875_review_run_worker_notice.sql`, `..._attempts.sql`, `20261119061500000_review_requester.sql`; ядро — `lifecycle/review_done.go`, `lifecycle/reactions.go`, `internal/review/run_lifecycle.go`. **В fork/main отсутствует** — переносим отдельным, самым первым этапом (не зависит от V2-стека).

---

## 2. Fork main: собственные гарантии и защита при переносе

| Гарантия | Источник (проверено) | Что это даёт плану | Зона конфликта с V2 |
| --- | --- | --- | --- |
| Delivery ledger, append-only | ишью #242 (CLOSED, «строгий учёт», pull-семантика) + PR #270 (MERGED 2026-11-03, slice 1: `delivery_events` journal в той же транзакции, audit guards, delivery metrics) | Судьба каждого отчёта восстанавливается по цепочке событий → **причина/ответственный/время для доставки и ожиданий уже имеют носитель**. Требование «явно причина, ответственный, время» реализуем поверх него | `report_store`, `reports.sql`, `service/report/*` — их трогают #11477/#11686/#12345 |
| done ≠ ready | ишью #577 (OPEN): «0 PR не означает 0 результата — проверять артефакты до завершения» | Отчёт воркера done/blocked/waiting (#11686) обязан пройти artifact-проверку до перевода в done; ready отдельно | `orchestrator_follow_ups`, outcomes |
| CI/review lifecycle | ишью #596 (OPEN, SuperAO stage 4; зависит от #577/#436; переиспользует AutoReview/TriggerAutoPush, SCM observer, review engine, #407, #591/#592) | Точка интеграции #6955 и PR-watch (#12091): независимое ревью по verified-правилам, без ручных пинков | `watched_prs.go`, `prwatch`, `scm/observer` |
| Dedup воркеров | ишью #610 + PR #613 (MERGED 2026-12-25): claim едет со spawn-request, отказ **до** создания worktree/агента | V2 wake/routine-спавны обязаны идти через тот же admission-гейт | `chat_spawn.go`, session_manager |
| Квоты/ретраи | #608 (третья attempt после рестарта демона), #496/#609 (структурированная причина отказа 429), #560 (ретраи read-SCM) | Не трогать при порте; V2 wake-retries встают после #608 | `daemon/lifecycle_wiring` |
| Маркировка ходов | #572 (`0a1cc9d70f`): prompt source **human/event/unknown** на каждый ход | Готовый механизм для «human vs automation»; расширяется на V2-источники (wake/routine/follow-up = event) | `session_manager/prompt*` |
| Merge-гейты | #543 (Merge держится, пока AO changes_requested), #545 (отказ merge по устаревшему head), #539/#547 (redeliver verdict), #554 (гасить остановившийся review pass), QA-стек #524→#576 (QA по exact SHA) | Авто-merge по проверенным правилам = эта цепочка; V2 не добавляет своего merge-пути | `lifecycle/review_done.go` (#6955) |

Технические ловушки fork-линии (проверено по дереву):
- Истории `fork/main` и `origin/main` **не имеют общего предка** (`git merge-base` пуст): fork/main — port-линия, ведётся патчами. `git merge` невозможен — только `format-patch`/`apply` или `cherry-pick -x`.
- База fork/main `0724be5631` (2026-12-25); снимок origin/main `dcbd934a31` не содержит #12579 — перед портом нужен свежий fetch.
- Миграции форка — 90xx (`9011…9019+`), upstream — timestamped. В `migrate_burned_versions_test.go` два списка (canonical + fork-local); upstream-миграции добавляются в canonical, порядок — по timestamp внутри него.
- Новые CLI-команды (`ao orchestrator/wake/follow-up/report/routine`) требуют классификации телеметрии (`telemetrymeta/cli.go`, legacyActorlessUserCLICommands), иначе красный CI.
- `access//mcpserver` в форке нет (по карте #558 rev.2) — перед #11300 сверить `access/catalog.go` и `mcpserver/catalog.go` в fork/main.
- Регенерация обязательна: `npm run sqlc`, `npm run api`; CLI DTO — ручные, зеркалим отдельно; i18n-ключи резолвятся через product-ui (грепать весь репо).

---

## 3. Сравнение подходов

| | Целостный staged перенос (весь стек волнами) | Узкие slices (по одному PR) |
| --- | --- | --- |
| Скорость до первого verify | Долго (фундамент без координации не виден) | Быстро на каждый PR |
| Конфликты | Один большой resolve на волну, смежные файлы (`orchestrator_follow_ups.sql/store` правят 4 PR) чинятся за раз | Те же файлы резолвятся 4 раза |
| Rollback | Крупный (revert волны) | Атомарный per-PR |
| Риск полусостояния | Ниже внутри волны (контроллеры и identity приходят вместе) | Выше: router без identity, outcomes без follow-ups |
| Соответствие port-линии форка | Частичное (форк привык к узким патчам) | Полное, но 9 резолвов одной поверхности — дороже суммарно |

**Рекомендация — гибрид:** 3 волны по слоям (фундамент → координация → наблюдаемость), внутри волны смежные PR идут одним коммит-рядом в порядке upstream merge; #6955 — отдельный нулевой этап, он старше и независим. UI-файлы отсеиваются на этапе apply (критерии в §5).

---

## 4. Минимальный план этапами (каждый 10–20 мин, будущая реализация)

Все этапы — на локальной ветке, ответвлённой от `fork/main` (имя в неймспейсе сессии, например `ao/agent-orchestrator-<n>/v2-automation`); **без пуша/PR** до явного приказа. Rollback любого этапа = revert его коммитов; ветка throwaway до финальной приёмки.

| # | Этап (время) | Делаем | Проверяемый результат | Регрессионный гейт | Rollback |
| --- | --- | --- | --- | --- | --- |
| 0 | Подготовка (10') | `git fetch origin`; свежий снимок origin/main (включая #12579); ветка от `fork/main`; baseline | `git status` чист; baseline зелёный: `go build ./...` + `go test ./internal/storage/sqlite/... ./internal/service/report/...` | Тесты ledger (#270) зелёные до начала | Сложить ветку |
| 1 | #6955 review-outcome notices (15') | Патч #6955 (миграции review_run_worker_notice*/review_requester + `lifecycle/review_done.go`, `reactions.go`, `internal/review/run_lifecycle.go`), адаптация к fork-конвейеру #539/#547/#543/#545; `npm run sqlc`/`npm run api` | Факт: воркер-инициатор получает outcome с reason; human/scheduled — без нотиса (тест `review_done_test.go` + offline-тест форка на redelivery #547) | `go test ./internal/lifecycle/... ./internal/review/... ./internal/service/review/...`; гейты #543/#545 зелёные | Revert 1 коммита |
| 2 | Фундамент: #11477 → #11219, минус UI (20'×2) | Wake outcomes/digest/follow-ups/retention, затем ядро: identity, router, routines, pause, CLI; **frontend/i18n-файлы не применяем** (apply с `--exclude` или откат путём) | Миграции в canonical-списке, `npm run sqlc`/`npm run api` без диффа генерации; CLI-факт: `ao orchestrator --help` отвечает, команды классифицированы в telemetrymeta | `go test ./internal/storage/... ./internal/cli/... ./internal/httpd/...` (CLI-тест целиком — правило телеметрии); `check-doc-links` | Revert коммитов волны; миграции только добавленные |
| 3 | Координация: #11300 + #11686 (20') | Task route session_wait; отчёты done/blocked/waiting + blocked_reports миграция; **спавны V2 через admission #613** | Поведенческий факт: blocked-отчёт попадает в `delivery_events` с причиной/актором/временем; audit-гварды #270 не нарушены (тесты journal) | `go test ./internal/mcpserver/... ./internal/service/orchestratorevent/...`; done≠ready-проверка #577 в тесте outcomes | Revert волны |
| 4 | Наблюдаемость: #12091 (backend) + #12345 + #12337 (shared pkg) + #12476 (20') | PR-watch watcher, prompt launches, refresh после обновления, `pkg/orchestratorv2`+`pkg/orchestratorshell` (локальная часть; cloud — скип), allow-list «всё кроме repo changes/publishing» | Факт: watcher порождает follow-up через роутер, не пишет в PR; allow-list тесты (`block_test.go`) зелёные; prompt_v2 рендерится только для mode=v2 | `go test ./backend/pkg/... ./internal/observe/prwatch/...`; `go vet ./...` (правило портов) | Revert волны |
| 5 | Human/automation маркировка (15') | Расширение #572: wake/routine/follow-up = `event`; user prompt = `human`; ручной stop/steer/cancel/merge-override = факт intervention (actor+reason+time) в `delivery_events`; ручное — исключение, автоматика — штатный путь | Факт в БД: каждый ход имеет source; каждое ручное вмешательство — строку в journal | Тесты `session_manager/prompt*` + audit #530 зелёные | Revert |
| 6 | Отмены ревью: корректные vs ошибочные (15') | Поверх #6955: `superseded` (новый head) и cancel владельца с reason = корректные; cancel без инициатора/reason, повторный cancel, cancel завершённого run = подозрительная → факт в journal + сигнал `ao doctor` (по образцу #211) | Таблица исходов в тесте: 3 корректных пути, 3 подозрительных, каждый с recorded reason | `go test ./internal/lifecycle/...` + doctor-тест | Revert |
| 7 | UI-адаптер минимум (15') | В существующих статусных поверхностях V1 — тексты DisplayStatus для новых фактов (blocked/waiting/wake-outcome); без новых колонок, экранов, i18n-ключей сверх необходимого; OrchestratorMode остаётся `v1` (дефолт, V2 не активируется) | `npm run typecheck`; точечный vitest затронутых компонентов; код-факт: diff UI ≤ малый, V2-компоненты отсутствуют | `npm run typecheck`; гейты §5-критериев (ниже) — вручную по чек-листу | Revert |
| 8 | Финальные гейты (20') | `npm run lint` (все Go-тесты + golangci-lint 2.14.0), `go test -race` по затронутым пакетам, codegen-drift, `node scripts/check-doc-links.mjs` | Полный зелёный прогон + сводка в PR-описании по правилу Testing/Before-After (при будущем PR) | CI-плечи `ci-ok` при пуше — вне этого плана | — |

Тяжёлые сборки (electron package, renderer-smoke и пр.) по условию задачи не запускаются — при будущей реализации их выполняет отдельная команда/CI.

---

## 5. Канбан и новый UI (Annieeeee11): критерии исключения

Контекст (проверено): «Kanban» в коде — существующая V1-борда сессий (`domain/kanban.go`: building/validating/needs_review/ready/archive, производные факты, read-time derivation); она **уже есть в fork/main**. Линия Annieeeee11 — UI-коммиты bots-интерфейса V2 («bot panel status words», «workspace repositories tab», «workers in right panel», usage limit в bot chat); merged PR с её логином — 0, коммиты входят в PR-линию neversettle17-101.

**Не переносим вообще** (критерий A — файл UI и не нужен для доставки фактов):
`frontend/src/renderer/components/{projectbots,bots,chat/TurnSettingsBar,AgentSwitchPicker,TaskComposer,SessionView}*`, `useProjectBot*`, `useWorkspaceQuery*` (UI-ветки, cloud-kanban), `NewOrchestrator*`, `agentPicker*`, `packages/mobile/lib/orchestrator/*`, `packages/mobile/app/sheets/*`, все `i18n/*.json` из V2-PR.

**Не переносим** (критерий B — меняет действующие V1-экраны форка): любые изменения колонок/статусов борды, sidebar (#12569),NotificationCenter-редизайны из V2-стека.

**Переносим только backend-часть**, даже если она «для UI» (критерий C — автоматизация читает факт): notification kinds, event-факты, outcomes — если их потребляет роутер/journal/CLI, а не только рендер.

**Минимальный адаптер статусов в существующем UI** (единственное UI-изменение):
- новые V2-факты (blocked/waiting/wake-outcome) отображаются существующими `DisplayStatus`-строками в текущих колонках;
- новых колонок, новых экранов, включения bots-режима — нет; `OrchestratorMode.WithDefault()` = `v1` остаётся точкой включения, V2-код портируется **неактивированным** (штатное отключение = отсутствие активации, не выковыривание кода);
- включение V2-режима/UI — отдельное будущее решение владельца.

«Отключить штатно» формулируется так: V2 backend лежит в дереве и покрыт тестами, но недостижим из UI и CLI-дефолта; зависимый код не удаляется вслепую, потому что это port-линия — удаление ломает будущие патчи.

---

## 6. Human vs automation и ревью-атрибуция

- **Маркировка ходов:** базис — fork #572 (prompt source `human/event/unknown`). V2 добавляет источники: wake, routine (cron), follow-up, PR-watch → `event`; прямой ввод пользователя и CLI от человека → `human`; нераспознанное → `unknown` (не маскировать).
- **Ручное вмешательство = исключение:** stop/steer/cancel/merge-override/claim-takeover человеком пишут факт intervention (actor, reason, time) в `delivery_events` (#270). Автоматика факта intervention не создаёт. Отчёт о доставке/ожидании всегда содержит: причину (failure/superseded/no-recipient reason — #6955, #551, #609), ответственного (инициатор — #6955 requester, session/actor), время (event time journal).
- **Авто CI/review/merge по проверенным правилам:** точка входа admission (#610/#613) → exact-head verify (#545/#576) → независимое ревью (#596/#6955) → merge-гейт (#543) . Новых merge-путей V2 не создаёт; регрессии ловятся тем, что каждый этап держит зелёными тесты перечисленных гейтов (колонка «Регрессионный гейт» в §4).
- **Отмены ревью:** корректная = `superseded` (замена head) или cancel владельца с reason; ошибочная/подозрительная = cancel без инициатора или reason, повторный cancel одного run, cancel уже завершённого run → факт + сигнал doctor (этап 6).

---

## 7. Отчет об авторе (проверенное, без домыслов)

**neversettle17-101** — публичный GitHub-профиль: https://github.com/neversettle17-101

Подтверждено:
- Автор (login в metadata PR) V2-линии: #11219, #11477, #11686, #12091, #12337, #12345, #12476, #12579. Уточнение по GitHub от 2026-12-28: #11300 автор illegalcall, а #6955 — jimzrt. Смежные #12358 и #12569 были отмечены в исходном исследовании.
- Имеет личный форк AO `neversettle17-101/agent-orchestrator` (pushed 2026-11-24) с ветками в AO-неймспейсе (`ao/agent-orchestrator-16/...`) — сам работает через AO-сессии. Репо `ao-backend-arch-design` (2026-05).
- Основные темы помимо V2-ядра: sidebar оркестраторов, mentions оркестраторов в чате, телеметрия adoption/switch-backs V2, UI bots-панели.

Совпадения V2 с SuperAO (эпик форка #594): PR-watch (#12091) ↔ #596 SCM observer/AutoReview; done/blocked/waiting (#11686) ↔ #577 done≠ready + delivery ledger #270; review outcome notices (#6955) ↔ #596 review lifecycle + #539/#547; admission (#11300 route, task) ↔ #610/#613; prompt launches/harness refresh (#12345) ↔ #608.

Расхождения: V2 координирует переходами LLM-оркестратором (жёстко ограничен: no repo edits, no publishing — #12476, allow-list shell), SuperAO (#594) требует **детерминированного контроллера без LLM** на обычных переходах; V2 несёт cloud-ветку (control-plane) — форку не нужна (self-hosted); bots-UI V2 — вне переноса.

Не подтверждено / не приписывать:
- Роль, работодатель, принадлежность к OrchestratorInc — неизвестны.
- **Annieeeee11** («Just_Anniee», аккаунт 2023-09) — логин существует, merged PR в апстриме — 0; её UI-коммиты входят в PR-линию neversettle17-101. Прямая связь «новый интерфейс = Annieeeee11» по публичным метаданным PR не подтверждается (автор PR — neversettle17-101); зафиксировано как формулировка владельца.
- #6955 — автор **jimzrt**, не Aditi; связь с ней не подтверждена.
- Публичный проект «SuperAO» у neversettle17-101 или вообще на GitHub — не найден (поиск repos); SuperAO — собственный эпик форка (#594).

Ссылки: PR — `https://github.com/OrchestratorInc/agent-orchestrator/pull/<n>`; форк-эпик — `https://github.com/axisrow/agent-orchestrator/issues/594`.

---

## 8. Риски и открытые вопросы

1. **Объём:** только #11219 — ~9.5k строк кода + 5.6k тестов; суммарный стек заметно больше. Смягчение: волны §4, каждая независимо верифицируема.
2. **Несвязанные истории** → только патч-порт; merge/cherry-pick без `-x` запрещён политикой форка.
3. **Миграции:** три upstream-timestamped волны в canonical-список; конфликт нумерации с 90xx-форком исключён (разные схемы), но порядок применения в двух списках проверять на `migrate_burned_versions_test.go`.
4. **`access//mcpserver` отсутствует в форке** (карта #558 rev.2) — перед этапом 3 сверить и решить: переносить ли access-каталог или адаптировать task route под текущий форк-гейт.
5. **Снимок origin/main устарел** (без #12579) — этап 0 начинает с fetch; между #12476 и #12579 возможны смещения файлов UI, которые мы всё равно не применяем.
6. **Открытый вопрос владельцу:** включать ли телеметрию adoption V2 (полезно для аудита переключений) или переносить без неё — по умолчанию план берёт её (это automation-факт, не UI).
7. **Ишью #610 остаётся OPEN** при смерженном #613 — при будущей реализации закрыть/прокомментировать по правилам форка (fork-PR не закрывает upstream-ишью; это форк-ишью — закрыть вручную владельцу).
