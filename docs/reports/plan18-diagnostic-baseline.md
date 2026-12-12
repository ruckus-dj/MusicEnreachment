# План 18, D1: диагностическая база фоновых сбоев (инвентаризация)

**Статус: срез статической инвентаризации, не отчёт о поведении стенда.**
Документ фиксирует, где именно теряются причины фоновых сбоев, кто принимает
решение о повторе, кто сохраняет и кто выводит диагностику. Источник — чтение
кода рабочей копии 13 декабря 2026 г.; стенд, `/downloads` и производственные
данные не использовались. Это входная база для D1 плана
[`18-path-based-files-and-background-failures.md`](../plans/todo/18-path-based-files-and-background-failures.md),
а не доказательство исправления. Ссылки на строки — якоря текущего дерева.
Разделы «Сейчас» и «Рекомендация» разделены намеренно.

## 1. Цепочка решения и сохранения (общая)

1. `jobs.diagnoseDelivery` (`backend/internal/jobs/delivery_diagnostics.go:28`)
   — глобальный worker-middleware: зарегистрирован в `river.Config` вместе с
   `requireConfiguredQueue` (`backend/internal/jobs/jobs.go:84`), поэтому
   покрывает **все** River-worker-ы из `registerWorkers`, а не отдельные виды.
   Он заводит `deliverydiagnostic.WithOutcome`, вызывает worker, затем
   `safeDeliveryError`, `deliveryProviderFailure`, `recordDeliveryReason`,
   `logDeliveryExecution` и возвращает безопасную ошибку.
2. `deliverydiagnostic` (`backend/internal/deliverydiagnostic/outcome.go`)
   переносит уже устоявшийся доменный исход: `WithOutcome` (32),
   `ReportFailure` (44, первый CAS побеждает), `KnownReason` (52),
   `NewOutcome` (17, неизвестный код → `reason_unknown`, статус вне 100–599
   и вне трёх исключений обнуляется).
3. `jobs.safeDeliveryError` (`delivery_diagnostics.go:149`) выбирает отмену,
   snooze или обычную ошибку. Классификация — `classifyBackgroundError:180` и
   `deliveryDomainReason` (`delivery_retry_diagnostic.go:61`).
4. `recordDeliveryReason` (`delivery_diagnostics.go:87`) пишет
   `deliveryDiagnostic` в River metadata `output`; `readDeliveryDiagnostic:380`
   принимает его только при точном совпадении `AttemptedAt` и известном reason.
5. SQL-проекции читают это же поле: `safeDeliveryReasonSQL` и
   `currentOperationExecution` (`backend/internal/persistence/current_operations_execution.go`),
   `listPipelineDetachedDeliveries` (`backend/internal/persistence/pipeline_delivery_diagnostics.go`).
6. API отдаёт `DeliveryReason`, `DeliveryHTTPStatus`, `SafeError`
   (`backend/internal/api/operations.go:181–187`). `SafeError` берётся из
   `operation`, а `DeliveryReason` — из River metadata; это два независимых
   источника.

### 1.1. Три ручных allowlist-а, а не один общий

Список известных причин продублирован вручную в трёх местах:

- Go: `deliverydiagnostic.KnownReason` (`deliverydiagnostic/outcome.go:52–63`).
- SQL: `safeDeliveryReasonSQL` (`persistence/current_operations_execution.go:5–31`),
  используемый и в `currentOperationExecution`, и в `pipeline_delivery_diagnostics.go`.
- OpenAPI/API: `OperationResponse.DeliveryReason` enum
  (`backend/internal/api/operations.go:181`).

**Сейчас** наборы совпадают (23 значения); расхождения нет, но и генерации нет.
`worker_interrupted` отсутствует во всех трёх: сейчас это только лог
`delivery_settlement` и не терминальный отказ (см. §2.1). Любое добавление кода
надо делать во всех трёх местах и в тестах, иначе projection или API молча
потеряют значение (`readDeliveryDiagnostic` и SQL просто вернут
`reason_unknown`/пусто).

## 2. Инвентаризация семейств

### 2.1. Уточнения по двум прежним формулировкам

- **`KnownReason` не «дублируется в SQL» как один источник.** Это независимые
  Go/SQL/OpenAPI-списки с одинаковым текущим набором. Риск — рассинхронизация
  при изменении, а не уже произошедшее расхождение.
- **`worker_interrupted` — не обязательно сбой.** В `logDeliverySettlement`
  (`delivery_diagnostics.go:317–330`) `EventKindJobInterrupted` выставляет
  `retry = true` и лишь логирует `worker_interrupted`; это мягкое прерывание,
  которое River перезапускает, а не терминальный failed. Поэтому его нельзя
  механически добавлять в `KnownReason`/failure-enum. Если его нужно показывать,
  то отдельным полем состояния/события (`interrupted`, `retry=true`), не
  подменяя причину сбоя.

### 2.2. Семейства

| Семейство | Точные якоря | Сейчас | Где теряется причина |
|---|---|---|---|
| Прямой `reason_unknown` | `deliverydiagnostic/outcome.go:19,58`; `jobs/delivery_diagnostics.go:161,212,311,372,377`; `provideractivity/execution.go:95`; `jobs/source_analysis_worker.go:821` | `reason_unknown` — одновременно «безопасный» и «неизвестный» код. `classifyBackgroundError` возвращает его при отсутствии типизированного признака. `recordedDeliveryReason` превращает любой неразборчивый `delivery:`-текст в `reason_unknown`. | `reason_unknown` проходит `KnownReason` и сохраняется как валидный; потеря причины неотличима от честного «неизвестно». |
| Строчный `unknown` вне allowlist | `service/provider_fetch.go:905`; `integrations/acoustid/client.go:85`; `service/provider_outcome.go:12`; `service/acoustid_durable.go:122` | Провайдерский код `unknown` и `readFailure` → `reason_unknown` через `NewOutcome`. Специфичный `safe`-текст существует, но в `delivery_reason` не попадает. | Доменный код и HTTP-статус обезличиваются до записи; причина остаётся только в `operation.safe_error` или логах. |
| `invalid_command` и другие коды вне списка | `service/acoustid_durable.go:125,129`; `service/provider_outcome.go:13–24`; `deliverydiagnostic/outcome.go:53–58` | `invalid_command`, `invalid_input`, `encode_failed` не маппятся в `providerOutcome` и отсутствуют в `KnownReason`; `invalid_command` → `reason_unknown`. `source_changed`, `configuration_unavailable` маппятся в `inputs_changed`. | Код валиден для домена, но не для диагностики; API и SQL allowlist его не знают. |
| Обходы через `errors.Join` | `service/publication_simple_install.go:115,121,123,461,469,483,489,494`; `service/publication_simple_staging.go:50,77,97,127`; `service/publication_executor.go:266,287,297,301`; `service/publication_staging.go:179,187`; `service/publication_first_candidate.go:643`; `jobs/publication_auto_album_worker.go:143`; `jobs/incoming_matching_reconcile_worker.go:68,72`; `jobs/library_artwork_worker.go:126,133,140,144` | `errors.Join` сохраняет обе ошибки в цепочке, но `classifyBackgroundError` выбирает первую совпавшую ветку. При `Join(unknown, JobSnooze)` или `Join(primary, cleanup)` исходный доменный тип может не найтись, а очистка — замаскировать первичную причину. Комментарий в `publication_worker.go:64–70` прямо признаёт, что retry допускается только по standalone-ошибке. | Вторичный сбой очистки не отделён; причина классифицируется по первому совпавшему типу; `errors.Join` с `JobSnooze` теряет intended reason. |
| `JobSnooze` / таймер | `jobs/delivery_retry_diagnostic.go:15–25`; `jobs/delivery_diagnostics.go:166–175`; `jobs/delivery_execution_stage.go:36–42`; `service/publication_executor.go:316`; `service/publication_staging.go:179,187`; `service/publication_first_candidate.go:643`; `service/provider_fetch.go:478,961,1051`; `jobs/matching_apply_worker.go:60` | «Таймер — не доказательство причины»: `safeDeliveryError` берёт reason из `deliverySnooze.reason`, если он есть, иначе `reason_unknown`. `observeWorkerAction` намеренно гасит snooze, чтобы не считать его сбоем stage. Голый `river.JobSnooze` в `publication_executor.go:316` и `matching_apply_worker.go:60` не несёт reason. | Причина ожидания ресурса и причина отложенного повтора не всегда сохраняются; `currentDeliveryRetry` распознаёт snooze по metadata, но не по причине. |
| Отмена и прерывание | `jobs/delivery_diagnostics.go:155–165,191–194,317–340`; `jobs/publication_auto_album_worker.go:83,97,120,129`; `jobs/publication_source_cleanup_worker.go:49,62`; `jobs/library_artwork_worker.go:120,127` | Удалённая отмена (`rivertype.ErrJobCancelledRemotely`) → `cancelled`. `JobCancelError` классифицирует `Unwrap`, при `reason_unknown` подменяет на `cancelled`. Обычный `context.Canceled` → `cancelled`. `JobInterrupted` → `worker_interrupted` только в лог, `retry=true`. | `worker_interrupted` не сохраняется как failure-reason — и не должен; проблема лишь в том, что нет отдельного persisted-состояния «прервано, будет повтор». `JobCancel` с доменной причиной может потерять её. |
| Успешный `ack` при неуспешном бизнес-результате | `jobs/delivery_diagnostics.go:63–66,97–110,149–154`; `jobs/source_analysis_worker.go:244–249`; `jobs/publication_source_cleanup_worker.go:56–68`; `jobs/publication_lyrics_preparation_worker.go:53–64`; `jobs/publication_first_cover_worker.go:63–96`; `persistence/current_operations_execution.go:66–67` | `delivery_failed` ставится только если worker вернул `nil` **и** вызвал `ReportFailure`. `acknowledgeChildFailure` есть в трёх worker-ах. `SourceAnalysisWorker` сохраняет `state=failed` и возвращает `nil` (строка 249), `PublicationSourceCleanupWorker` возвращает `nil` для `Failed/Cancelled/RecoveryRequired` (56–68) без `ReportFailure`. | River видит `completed`, `delivery_reason` пуст, `delivery_failed` не выставлен; неуспешный бизнес-результат виден только в `operation.state/safe_error`. |
| Пустой `safe_error` | `service/operations.go:405–409,422–427,561–565`; `persistence/publication_lyrics_lookup.go:322–325`; `persistence/musicbrainz_ttl_cooldown.go:99–103` | Явные guard-ы запрещают пустой `safe` для `Fail*`. Но `Succeed*` законно передаёт `""`. `failProviderOperation` может выбрать fallback `"unknown"` (`provider_fetch.go:904–906`), который после `providerOutcome` становится `reason_unknown`. | Нет проверки, что при `state=failed` есть непустой безопасный текст, если запись идёт не через эти методы. `delivery_reason` и `safe_error` не связаны. |
| SQLSTATE | `jobs/delivery_diagnostics.go:223–253`; `deliverydiagnostic/database.go:8–40`; `service/provider_outcome.go:28–33` | `deliverySQLState` читает `SQLState()` или `pgdriver.Error.Field('C')`, проверяет ровно 5 символов `[0-9A-Z]`. `contentionSQLState` = `55P03`, `40001`, `40P01`. `database_action` — только четыре места публикации. SQLSTATE пишется только в лог `worker_execution`, не в `deliveryDiagnostic`, не в API, не в operation. | В API/UI нет SQLSTATE и точного действия БД; неразличимы долгий SQL, ожидание блокировки, `NOWAIT` и конфликт версий. Прочие SQLSTATE сворачиваются в `database_error`. |
| Отложенная доставка и повтор | `deliverydiagnostic/outcome.go:32–39`; `jobs/delivery_diagnostics.go:34,87–95`; `persistence/current_operations_execution.go:46–67`; `persistence/pipeline_delivery_diagnostics.go:44–69` | Диагностика содержит `AttemptedAt` и `Attempt`; snooze восстанавливает номер попытки, поэтому чтение проверяет timestamp. Это проверка при чтении, а не защита записи от запоздалого обновления River. При отсутствии `AttemptedAt` (`recordDeliveryReason` :88) диагностика не пишется. | Потеря привязки к попытке/операции; `completed`-доставка без `delivery_failed` неотличима от успешной. |
| `discarded` | `persistence/current_operations_execution.go:159`; `persistence/pipeline_delivery_diagnostics.go:61–64` | `discarded` без reason проецируется как `reason_unknown`, даже если у операции есть конкретный `safe_error`. | Терминальная потеря доставки выглядит как «неизвестно», а не как сохранённая причина операции. |

В закреплённой версии River v0.49.0 `RecordOutput` заполняет metadata updates
данного выполнения. `jobSetStateIfRunningMany` объединяет их с метаданными
по `id`, не сверяя `attempted_at`; объединение разрешено даже для строки,
которая уже не в `running`. Поэтому проверка даты при чтении может скрыть
устаревший результат, но не способна восстановить им затёртый новый.

## 3. Сверка с `registerWorkers` и реестром контрактов

`registerWorkers` — `backend/internal/app/app.go:394–432`; пулы —
`configuredQueues` (`backend/internal/jobs/river_queues.go:16–34`). Если
`InsertOpts` не задаёт `MaxAttempts`, действует River default 25
(`river.MaxAttemptsDefault`). «Владелец повтора» ниже — тот, кто фактически
решает: вернуть ошибку, snooze, `JobCancel`, или ack после settlement.

### 3.1. Инвентарь, анализ, очистка

| Группа / kind | Worker, регистрация | Пул; бюджет | Владелец повтора/исхода | Writer диагностики | Projector |
|---|---|---|---|---|---|
| `scan_source_v1` | `SourceScanWorker`, `app.go:400` | `source-scan`; River default 25 (`source_scan_enqueue.go:31`) | Worker `fail`/`finishApplied`; repository применяет инвентарь; `ctx.Err()` возвращается River | `diagnoseDelivery`; `logSourceScanStage` (`scan_worker.go:217`); `operation.safe_error` | `currentOperationExecution`; detached list; API |
| `analyze_source_v1` | `SourceAnalysisWorker`, `app.go:402` | `source_analysis`; default 25 (`source_analysis_start.go:352`) | `persistStepFailure`/`settleDelivery`; при `failed` worker возвращает `nil` (ack) | `diagnoseDelivery`; `logSourceAnalysisStep/Computation`; `FailSourceAnalysisStep`/`Settle...` (`source_analysis_steps.go:807`) | `currentOperationExecution`; detached; API |
| `cleanup_source_analysis_artifacts_v1` | `SourceAnalysisArtifactCleanupWorker`, `app.go:403` | `maintenance`; `MaxAttempts: 1` (`source_analysis_artifact_resume.go:87`, `source_analysis_artifact_cleanup.go:192`) | Repository cleanup outcome; нет River-ретрая | `diagnoseDelivery`; outcome `SafeError` (`source_analysis_artifact_cleanup_worker.go:57–75`) | `currentOperationExecution`; API `CleanupResults` |
| `source_analysis_root_wake_v1` | `SourceAnalysisRootWakeWorker`, `app.go:429` | `pipeline-dispatch`; default 25 (`source_analysis_root_wake.go:21`) | `AdmitPending`; wake не владеет шагом | `diagnoseDelivery` | Нет operation safe_error (wake) |
| `incoming_matching_reconcile_v1` | `IncomingMatchingReconcileWorker`, `app.go:428` | `matching-local`; `MaxAttempts: 20` (`incoming_matching_reconcile_outbox.go:160`, `source_matching_handoff.go:51`) | Worker возвращает/`errors.Join(err, release)`; outbox/catch-up ставит заново | `diagnoseDelivery`; `release` error | Сводка доставок без операции; аргумент — `event_id`, не `operation_id` |

### 3.2. Провайдеры и метаданные

| Группа / kind | Worker, регистрация | Пул; бюджет | Владелец повтора/исхода | Writer диагностики | Projector |
|---|---|---|---|---|---|
| `provider_fetch_v1` (MusicBrainz) | `ProviderFetchWorker`, `app.go:405` | `provider-musicbrainz`; default 25 (`provider_fetch.go:92,102`) | `canRetryMusicBrainzLookup` ≤3 фактические попытки только для direct lookup, окно 2 мин (`provider_fetch.go:978–981,932`); `musicBrainzRetryError`/`ProviderRetryDiagnostic`; иначе `failProviderOperation`/`failMusicBrainzLookupIssue` + `ReportFailure` и `nil` | `diagnoseDelivery`; `ReportFailure`; `provideractivity` stage logs | `currentOperationExecution`; `listPipelineDetachedDeliveries`; API |
| `provider_fetch_v1` (AcoustID) | тот же worker, `app.go:405` | `provider-acoustid`; default 25 (`provider_fetch.go:73`) | `executeAcoustIDOperation.fail` → `FailForProviderDelivery` + `ReportFailure` (`acoustid_durable.go:96–117`); `invalid_command` не в allowlist | `diagnoseDelivery`; `ReportFailure`; `slog.WarnContext` | operations list; detached; API |
| `musicbrainz_ttl_fetch_v1` | тот же `ProviderFetchWorker` | `provider-musicbrainz`; default 25 (`musicbrainz_ttl.go:185,249`) | `FailInterruptedMusicBrainzTTL` (`musicbrainz_ttl_cooldown.go:95`); TTL cooldown/settlement | `diagnoseDelivery`; `ReportFailure` | operations list; detached; API |
| `musicbrainz_ttl_sweep_v1` | `MusicBrainzTTLSweepWorker`, `app.go:406` | `pipeline-dispatch`; periodic 1 min, default 25 (`musicbrainz_ttl_worker.go:36–45`) | `Sweep`; periodic job, не операция | `diagnoseDelivery` | Нет operation safe_error |
| `musicbrainz_catalog_entity_v1` | `ProviderCatalogEntityWorker`, `app.go:407` | `provider-musicbrainz`; `MaxAttempts: 5` (`provider_catalog_entity_job.go:30`) | Worker `JobCancel` для invalid/stale (`provider_catalog_entity_worker.go:35–37`) | `diagnoseDelivery` | operations list; detached |
| `musicbrainz_artist_card_v1` | `ProviderArtistCardWorker`, `app.go:408` | `provider-musicbrainz`; `MaxAttempts: 5` (`provider_artist_card_job.go:25`) | Worker/`ProviderFetchService` | `diagnoseDelivery` | operations list; detached |
| `genre_catalog_refresh_v1` | `GenreCatalogWorker`, `app.go:411` | `provider-musicbrainz`; default 25; `Timeout=-1` (`genre_catalog_worker.go:53–55`) | `RefreshDelivery` | `diagnoseDelivery` | operations list; detached |

### 3.3. Сопоставление

| Группа / kind | Worker, регистрация | Пул; бюджет | Владелец повтора/исхода | Writer диагностики | Projector |
|---|---|---|---|---|---|
| `matching_evaluation_v1` | `MatchingEvaluationWorker`, `app.go:412` | `matching-local`; default 25 (`matching_evaluation_job.go:19`) | Run/delivery fence в repository/сервисе | `diagnoseDelivery` | operations list; detached |
| `matching_artist_calculation_v1` | `CurrentArtistCalculationWorker`, `app.go:413` | `matching-local`; default 25 (`matching_artist_calculation_delivery.go:33`) | Acquisition/delivery repository | `diagnoseDelivery` | operations list |
| `matching_fallback_calculation_v1` | `CurrentFallbackCalculationWorker`, `app.go:414` | `matching-local`; default 25 (`matching_fallback_current_delivery.go:41`) | Progress/repository, `ScheduledAt` 5 s (`matching_fallback_current_progress.go:175`) | `diagnoseDelivery` | operations list |
| `matching_apply_v1` | `MatchingApplyWorker`, `app.go:415` | `matching-local`; default 25 (`matching_apply_args.go:22`) | Worker; голый `river.JobSnooze(1s)` (`matching_apply_worker.go:60`) | `diagnoseDelivery` | operations list |
| `matching_local_recheck_due_v1` | `MatchingLocalRecheckDueWorker`, `app.go:416` | `matching-local-recheck`; default 25 (`matching_local_recheck_due.go:107–115`) | Due row + handoff | `diagnoseDelivery` | operations list; detached |
| `matching_local_recheck_fetch_v1` | `MatchingLocalRecheckFetchWorker`, `app.go:417` | `provider-musicbrainz`; `MaxAttempts: 1` (`matchingLocalRecheckHandoffOptions`, `matching_local_recheck_handoff.go:64–72`) | Handoff/settlement; без River-ретрая | `diagnoseDelivery` | operations list; detached |
| `matching_local_recheck_settlement_v1` | `MatchingLocalRecheckSettlementWorker`, `app.go:418` | `matching-local-recheck`; `MaxAttempts: 1` (там же) | Settlement; без River-ретрая | `diagnoseDelivery` | operations list; detached |
| `matching_recheck_moved_finalize_v1` | `MatchingRecheckMovedFinalizeWorker`, `app.go:419` | `maintenance`; default 25 (`publication_matching_recheck_finalize_job.go:29`) | Receipt/finalize recovery | `diagnoseDelivery` | operations list; detached |

### 3.4. Публикация, удаление, инструменты

| Группа / kind | Worker, регистрация | Пул; бюджет | Владелец повтора/исхода | Writer диагностики | Projector |
|---|---|---|---|---|---|
| `publication_auto_album_v1` | `PublicationAutoAlbumWorker`, `app.go:409` | `publication-auto-album`; default 25 (`publication_auto_album_request.go:246`) | Worker `NextRetry` 1–4 с (`publication_auto_album_worker.go:63–76`); transient snooze 6 с; `settle` | `diagnoseDelivery`; `settle` | operations list; detached |
| `automatic_album_position_v1` | `AutomaticAlbumPositionWorker`, `app.go:410` | `publication-auto-album`; default 25 (`publication_album_prerequisites.go:30`) | Worker `Admit...`/`Complete...`; ждёт с `snooze` | `diagnoseDelivery` | Сводка доставок без операции; `apply_operation_id` относится к родителю |
| `publish_track_v1` | `PublicationWorker`, `app.go:420` | `publication-preparation` / `publication`; default 25 (`track_job.go:28,34`) | Executor; `CurrentFirstPublicationRetryError` только preparation; `JobSnooze` пробрасывается (`publication_worker.go:64–79`) | `diagnoseDelivery`; executor `safe_error`; `ReportFailure` при provider-chained ошибках | operations list; detached; API |
| `prepare_publication_assets_v1` | `PublicationAssetWorker`, `app.go:421` | `provider-lrclib` assets; default 25 (`assets_job.go:20`) | Preparer/repository | `diagnoseDelivery` | operations list |
| `automatic_album_first_lyrics_v1` | `AutomaticAlbumFirstLyricsWorker`, `app.go:422` | `provider-lrclib`; default 25 (`publication_first_lyrics_result.go:29`) | Final attempt `ExhaustAutomaticAlbumFirstLyrics`; pending → snooze (`publication_first_lyrics_worker.go:31–46`) | `diagnoseDelivery` | Сводка доставок без операции |
| `automatic_album_first_cover_v1` | `AutomaticAlbumFirstCoverWorker`, `app.go:423` | `library-release-covers`; `MaxAttempts: 5` (`publication_first_cover_dispatch.go:156`) | `NextRetry` 1–4 с (`publication_first_cover_worker.go:44–46`); final-attempt fallback; `acknowledgeChildFailure`; `JobCancel` permanent | `diagnoseDelivery`; `acknowledgeChildFailure` | operations list; detached |
| `prepare_publication_lyrics_v1` | `PublicationLyricsPreparationWorker`, `app.go:424` | `provider-lrclib`; default 25 (`lyrics_preparation_job.go:23`) | Final attempt `FailPublicationLyrics` + `acknowledgeChildFailure` (`publication_lyrics_preparation_worker.go:53–64`) | `diagnoseDelivery`; `FailPublicationLyricsLookup`; `acknowledgeChildFailure` | operations list |
| `delete_library_v1` | `LibraryDeletionWorker`, `app.go:425` | `maintenance`; default 25 (`library_deletion.go:248`) | Service/repository deletion recovery | `diagnoseDelivery` | operations list; API |
| `obsolete_publication_output_cleanup_v1` | `ObsoletePublicationOutputCleanupWorker`, `app.go:426` | `maintenance`; default 25 (`publication_obsolete_output_cleanup.go:123`) | Cleanup runner | `diagnoseDelivery` | operations list |
| `cleanup_publication_sources_v1`, `retry_publication_sources_v1` | `PublicationSourceCleanupWorker` + retry, `app.go:404`, `publication_source_cleanup_workers.go:35` | `maintenance`; default 25 (`publication_source_cleanup_admission.go:41–43`) | Runner `PublicationSourceCleanupRunner`; worker возвращает `nil` для Failed/Cancelled/RecoveryRequired | `diagnoseDelivery`; `Fail...` repository safe_error; `logSourceCleanupOutcome` | operations list; detached; API |
| `publication_source_cleanup_request_v1` | `PublicationSourceCleanupRequestWorker`, `app.go:427` | `pipeline-dispatch`; default 25 (`publication_source_cleanup_request.go:163`) | Transactional admission | `diagnoseDelivery` | operations list |
| `operation_v1` (`install`, `move_tools_root`) | `InstallationWorker` / `MoveWorker`, `app.go:396`; move worker вложен в install | `tools`; default 25 (`maintenance_redelivery.go:23–25`); `Timeout=40m` | Worker/service; `maintenanceDeliveryError`; recovery issue | `diagnoseDelivery`; `maintenanceDeliveryError`; `logMaintenanceStage`; `operation.safe_error` | operations list; API |

### 3.5. Библиотечные ассеты

| Группа / kind | Worker, регистрация | Пул; бюджет | Владелец повтора/исхода | Writer диагностики | Projector |
|---|---|---|---|---|---|
| `library_artist_photo_v1` | `LibraryArtistPhotoWorker`, `app.go:430` | `library-artist-photo`; `MaxAttempts: 5` (`library_artist_photo_jobs.go:32–35`) | Preparer; `ErrLibraryArtistPhotoUnavailable` и `errors.Join` temp (`library_artwork_worker_test.go:110`) | `diagnoseDelivery` | operations list; detached |
| `library_edition_artwork_v1` | `LibraryEditionArtworkWorker`, `app.go:431` | `library-release-covers`; `MaxAttempts: 5` (`release_artwork_jobs.go:29–32`) | Worker `EnsureFront`/`EnsureGallery`; `errors.Join` гасит частичный успех (`library_artwork_worker.go:119–133`) | `diagnoseDelivery` | operations list; detached |

`bootstrap` регистрируется самим пакетом `jobs` для служебной инициализации,
не запускает продуктовую работу и не создаёт строку операции.

### 3.6. Исполнители вне River

`IncomingGroupingPool`/`RunIncomingMatchingHandoff`,
`RunPublicationReconciliationListener`, `RunPublicationCleanupHoldListener`,
`MusicBrainzEnrichmentHandoff`, `RunRiverTerminalListener`/
`ReconcileInterruptedOperations`, `SweepPublicationStaging`,
`OutputReset.RecoverOutputReset`, `RunOperationChangeListener`,
`StartQueueWorkerWakeups` (`background-executor-contracts.md:67–78`) **не**
проходят через `diagnoseDelivery` и не имеют собственного River job/бюджета.
Их диагностируют по журналам процесса и состоянию конкретного обязательства,
а не по `delivery_reason`. Сбой listener не доказывает сбой отдельной доставки.

## 4. SQLSTATE и действие БД: что есть и чего нет

- Распознавание: `deliverySQLState` (`delivery_diagnostics.go:223`) и
  `databaseContention` (:219). Поддержаны bun `pgdriver.Error` и интерфейс
  `SQLState()` (pgx/pgconn).
- Классы: `55P03` lock_not_available, `40001` serialization_failure,
  `40P01` deadlock_detected → `database_contention`; любой другой валидный
  SQLSTATE → `database_error`.
- Безопасное действие: `deliverydiagnostic.DatabaseAction`
  (`deliverydiagnostic/database.go:8–13`) — только
  `lock_publication_binding_owner`, `lock_publication_binding_rows`,
  `lock_publication_artist_owners`, `lock_publication_return_album`.
  `DatabaseActionOf` игнорирует неизвестную метку.
- Куда попадает: `logDeliveryExecution` добавляет `sqlstate` и
  `database_action` в лог; в `deliveryDiagnostic`/SQL projection/API этих полей
  нет.
- `contentionSQLState` не различает `NOWAIT`, ожидание блокировки и
  serialization conflict по смыслу; они разделены кодами, но не действием и не
  длительностью.

## 5. Существующие тесты (что уже зафиксировано)

- `backend/internal/jobs/delivery_diagnostics_test.go`:
  redaction/args/panic; `unknown`→`reason_unknown` (:38), `context.Canceled`→
  `cancelled` (:40), `river.JobCancel`→`cancelled` (:41), голый snooze →
  `reason_unknown` (:42), `55P03`/`40001`/`40P01`→`database_contention`
  (:45–47), `ReportFailure` с неизвестным кодом → `reason_unknown` без retry
  (:154–172), settlement по `AttemptedAt` (:199–230).
- `backend/internal/jobs/delivery_retry_diagnostic_test.go`: типизированный
  `inputs_changed`, `reason_unknown` для untyped, `errors.Join` двух доменных
  причин → `database_contention` (:26–30).
- `backend/internal/deliverydiagnostic/outcome_test.go`: первый `ReportFailure`
  побеждает, статус 800 обнуляется.
- `backend/internal/service/provider_outcome_test.go`: `unknown`/секрет →
  `reason_unknown`, `http_status` 900 → статус 0.
- `backend/internal/persistence/pipeline_delivery_diagnostics_integration_test.go`:
  stale/unsafe → `reason_unknown`; `completed_with_fallback` с
  `delivery_failed` остаётся видимым; `cancelled` не переиспользует старую
  причину; `discarded` с невалидным reason → `reason_unknown`.
- `backend/internal/jobs/delivery_diagnostics_integration_test.go`: snooze-
  событие и `acknowledgeChildFailure` с `HTTPStatusError` 503.
- `backend/internal/service/publication_matching_recheck_integration_test.go:224`
  и другие проверяют `*river.JobSnoozeError`, но не сохранённую причину.

## 6. Рекомендация для D1 (не реализовано)

Не менять продуктовые правила и не вводить новые лимиты.

1. Свести три ручных allowlist-а к одному источнику (генерация Go/SQL/OpenAPI
   или общий список + CI-сверка). Не добавлять `worker_interrupted` в
   failure-enum: это retryable-событие, не причина терминального сбоя.
2. Расширить `deliverydiagnostic.Outcome` безопасными allowlisted полями:
   `Stage`, `Object`, `DatabaseAction`, `SQLState`, `Attempt`, `MaxAttempts`,
   `SecondaryCleanupReason`, `RetryCondition`, `NextStep`. `ReportFailure`
   по-прежнему CAS первого исхода.
3. Для `errors.Join` разделить primary и cleanup: `PrimaryWithCleanup(...)`
   или отдельный cleanup-канал в `Outcome`; классифицировать по primary.
4. Для `JobSnooze` требовать `snoozeDelivery(delay, cause)` или явный reason;
   голые `river.JobSnooze` в рабочих путях заменить. Ожидание ресурса не
   классифицировать как сбой.
5. Для успешного `ack` с неуспешным бизнес-результатом вызывать
   `ReportFailure`/`acknowledgeChildFailure` во всех терминальных ветках
   (`SourceAnalysisWorker`, `PublicationSourceCleanupWorker`), чтобы
   `delivery_failed` и `delivery_reason` появлялись при `completed`.
6. Хранить прерывание отдельно от failure-reason: например
   `delivery_event=interrupted`, `retry=true`, `next_retry_at`; не подменять
   `reason` и не выдавать это за `failed`.
7. Для `discarded` без River output использовать последнюю подтверждённую
   структурированную диагностику операции, если она ещё актуальна. Без неё
   показывать известный этап и факт остановки доставки, не выводя причину
   разбором текста `operation.safe_error`.
8. SQLSTATE хранить в `deliveryDiagnostic`/projection как код + allowlisted
   `DatabaseAction`; текст SQL/параметры не хранить.
9. Гарантировать, что `state=failed` не имеет пустого `safe_error`, и что
   `operation.safe_error` и `delivery_reason` согласованы; неизвестный тип не
   обнуляет уже известный этап/статус/код.
10. Хранить один актуальный исход на операцию независимо от срока жизни
    River job. Терминальную ошибку с успешным `ack` записывать в транзакции,
    фиксирующей доменный исход. Для обычной доставки сверять действующий
    допуск операции и точное выполнение River; номер попытки без времени
    старта недостаточен. Для detached-доставок оставить ограниченную сводку.

## 7. Явные пробелы и что требует отдельной проверки

- Все утверждения здесь — статическая инвентаризация. Сценарии из плана §0
  (40 × `reason_unknown`/`preparing_file`, `.publication-delivery-*` без
  `btime`, 259 `reason_unknown` сверки, 106 matching, 11 `database_error`)
  **не воспроизводились** и не подтверждаются этим документом.
- Не проверено на живом River/PostgreSQL: какое именно событие (`failed`,
  `snoozed`, `completed`, `interrupted`) и какая строка `operation.safe_error`
  видны в API для каждого семейства после рестарта.
- Не проверено соответствие всех `InsertOpts.MaxAttempts`, перечисленных выше,
  фактическим `river_job.max_attempts` в сохранённых срезах; часть бюджетов
  наследует River default 25.
- `delivery_failed` в SQL (`currentDeliveryFailedAcknowledged`) не проверяет
  `AttemptedAt` отдельно от `currentDeliveryOutputMatches`; сценарий
  «completed + устаревший output» требует теста.
- Не проверено, что `readDeliveryDiagnostic` устойчив к отсутствию
  `AttemptedAt` у `completed`-джобы после ручного/внешнего вмешательства.
- Действия БД вне четырёх публикационных lock-сайтов не размечены; решение о
  полном перечне — за D2.
- Локализация RU/EN и UI-строки (`OperationsScreen.tsx`,
  `operationsRowPresentation.ts`, `OperationsPipelinePanel.tsx`,
  `operationsPipelineCopy.ts`) в этом срезе не инвентаризировались.
- Статический вывод `staged_file_witness_linux.go:13–15` не подтверждает
  поведение именно на монтировании живого стенда. Независимые проверки,
  включая Linux bind mount без `STATX_BTIME`, записаны в
  [отчёте о воспроизведениях](plan18-reproductions.md).
