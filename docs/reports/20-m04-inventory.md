# M04. Что зависит от истории выполнения

Срез `49de9f4c`, 23 декабря 2026. Только [п. 1 M04](../plans/done/20-domain-and-matching.md#m04-результаты-не-принадлежат-задачам) и [§2.6](../plans/to-decompose/domain-and-matching.md#26-независимость-данных-от-задач). Статический аудит двух up-миграций (167 таблиц приложения), SQL, Bun, JSON, производителей и потребителей ключей в `backend/internal`. Вторая миграция расширяет допустимые виды fallback, граф FK задаёт [baseline](../../backend/internal/migrations/20261214001400_baseline.tx.up.sql). Пути Go без префикса относятся к `persistence/`. River управляет своей схемой. Ссылки на методы ведут к их определениям на `edc6b02d`, описание относится к историческому срезу.

## Итоги изменений

Для чистой установки действует одна пара baseline. Ниже зафиксированы
исходные связи на `49de9f4c`, включая удалённые затем пути. Имена файлов
и номера строк в реестре относятся к этому срезу.

| После M04 | Владелец данных и условие записи |
|---|---|
| Анализ и группы | Скан принимает только наблюдения пути и версии. Повтор применения проверяет квитанцию корня и поколения. Вариант и версия пути определяют состав группы. Текущая работа защищает запись. |
| Каталог и идентификация | Ответ принадлежит запросу к источнику. Из ключа AcoustID исключены обе производные работы и идентификаторы вычислений. Снимки поиска закреплены за запросами. |
| Сопоставление | Решение, подтверждение ручного выбора и доказательство повторного применения остаются после удаления доставки. Актуальность варианта, входов и полномочий проверяется заново. |
| Публикация | Готовый текст хранится по ключу запроса. Для обложки одного поколения действует единая проекция. При установке сверяются попытка, позиция и квитанция. |
| Очистка | Успех подтверждают только физически удалённые строки. Занятые операции пропускаются. После блокировки проверяются незавершённые цепочки скана, активные доставки River, удержания и обязательства восстановления. |

## Риски исходной схемы

**Расширять физическую очистку пока опасно.** Уже сейчас удаление разрешённой строки поиска уничтожает снимок ответа. Удаление работы анализа затрагивает больше данных, чем удаление операции. Даже с нетронутой историей новая работа может не найти тот же ответ AcoustID.

Обозначения показывают, что потеряется при удалении указанной связи или её цели. **Ч** — чтение или проверка актуальности, **П** — повторное применение, дедупликация или повторное использование, **В** — выполнение и восстановление, **Д** — только диагностика. «Остаётся» означает, что достаточно сохранённого значения без строки истории. RESTRICT блокирует удаление до разрыва связи. В приложении приведены все прямые FK к операции. Ниже разобраны также обратные чтения, каскады и ссылки без FK.

## Фактические пути удаления

- [DismissOperation](../../backend/internal/persistence/setup_manager.go#L2181) физически удаляет failed, исключает delete_library_v1. Проверяет tools claim, execution анализа, очередь удаления артефакта, удержание источника публикации, фазы acquisition, регистрации и квитанции fallback через run, retired_by ручной квитанции, originating cleanup, local apply recheck. Последняя проверка residual_publication_ids не открывает исключение для delete_library. Ноль строк даёт общее сообщение о failed. Отдельно возможен отказ FK.
- [DeleteSucceededBefore](../../backend/internal/persistence/setup_manager.go#L2192) вызывается из app/app.go и service/operations.go с отсечкой 24 ч. Сначала отдельное погашение automatic fallback и устаревших quiesced V2/V3 (включая queued/running/failed при дополнительных условиях), затем ветка с квитанцией, затем общий DELETE succeeded с finished_at строго до границы. Ошибки собираются, последующие шаги продолжаются. Общая ветка исключает allowlist, tools claim, execution и cleanup артефакта, publication source hold/request, любой run, apply request по apply или parent, local recheck, automatic album по apply и provider dependency по request. Набор отличается от dismiss. Например, lookup seal, track_publication_attempt и cleanup owner защищает FK. Одна запрещённая строка может сорвать весь общий DELETE.
- [operation_completion_receipt.go](../../backend/internal/persistence/operation_completion_receipt.go) разрешает **только** refresh_genre_catalog_v1 в ветке с квитанцией. INSERT ON CONFLICT DO NOTHING и DELETE в одной транзакции, два запроса с одинаковым фильтром. Ч/П — operation_completion_receipt хранит ID, kind, stage и времена без FK, REST при отсутствии операции получает терминальное состояние. Воркеры и retry читают operation. Для общей ветки такой гарантии нет. При расширении проверить совпадение удаляемого и записанного множества при конкуренции.
- Дополнительные физические DELETE обходят эти два входа. В — удаление корня и failed analysis в source_repository.go, retirement run в setup_manager.go, отказ от публикации и recheck в publication_root_abandonment.go и publication_matching_recheck_abandon.go, очистка и закрытие retry в publication_source_cleanup_{frontier,retry_settlement,root_abandonment}.go. Там сверяются собственные условия и снимки. Отдельно проверять удаление work и результатов при смене инвентаря.

## Анализ, инвентарь и группы

| Связь и носитель | Последствие и обратный путь |
|---|---|
| source_root.last_applied_operation_id ↔ source_scan_candidate.operation_id, probe_applied_operation_id, sha256_applied_operation_id, prepared_analysis (original_scan_operation_id, вложенные варианты и fingerprint) | П/В. Сам корень остаётся. source_scan_delivery/recovery, source_enumeration_apply различают уже применённый скан по равенству ID. Кандидаты удаляются каскадом. source_scan_prepared и source_scan_publish_analysis проверяют происхождение, включая повторное использование старого результата. |
| source_analysis_work.origin_scan_operation_id, current_location_id, operation.target_work_id, target_source_location_id/root_id, target_installation_id | В/П. Обратные target FK обнуляются при удалении целей. В input_snapshot остаются work_ids, target_work_id, пары work_id/step и retry_failed_operation_id. source_analysis_snapshot, source_analysis_admission и scan_pipeline восстанавливают объём работы. Удаление operation само по себе work не удаляет. |
| source_analysis_step(work_id,step), execution_operation_id/attempt/job, last_operation_id, input_snapshot и success_{sha_variant,probe_variant,metadata_result,fingerprint_result}_id | Ч/П/В. Удаление work каскадно теряет шаги и source_work_variant_identity. Обратные JOIN нужны даже для успешных шагов. last_operation_id используется в source_analysis_delivery_recovery для доказательства успеха, admission, current_operations и scan_pipeline. Исполнение ссылается также на operation_source_work_hold. |
| operation_source_work_hold, operation_tool_read_hold, tools_execution_claim, source_analysis_work_execution, source_analysis_artifact, source_analysis_work_artifact_binding, source_analysis_artifact_cleanup_item | В. Owner и borrower сверяют work, operation, attempt и job. Артефакт удерживает execution и work, удаление execution обнуляет borrower, удаление артефакта каскадно снимает binding. Отложенная очистка имеет собственные ID без прямого FK к operation. Не освобождать инструмент, файл или заём до завершения потребителя. |
| media_variant.applied_operation_id и sha256_applied_operation_id, media_probe_cache.result_id | Ч/П. CHECK связывает наличие ID с целым набором полей. LookupSourceProbe ищет по SHA, версии ffprobe и policy, но требует applied_operation_id. library_source_locations, publication_first_context, publication_source_admission и source_analysis_pending_cache проверяют наличие либо равенство. Строка операции для этого не нужна. |
| media_metadata_result и media_fingerprint_result — applied_operation_id, winning_result_id, id, source_sha256, provenance метаданных | Ч/П. canonical_metadata/fingerprint меняют победителя при сохранении канонической строки. source_analysis_steps сверяет происхождение при повторе. LookupSourceFingerprint читает по SHA, pending cache проверяет ID. track_source.source_metadata_result_id удерживает метаданные. Случайные ID победителя и строки расходятся с идентичностью запроса. |
| source_result_pruning.go, collectWorkResults → deleteOrphans | Ч/П. Последняя ссылка шага удерживает fingerprint, для metadata учитывается ещё track_source. Для варианта проверяются location, оба шага, work identity, probe cache, track_source, publication_source_hold, source_cleanup_completion. Утрата ссылок при удалении work открывает путь удалению результата. deleteUnlocatedTrackSources отдельно снимает назначения при последнем пути, граница M05. |
| incoming_group_member_location.work_id, incoming_match_evaluation_member.work_id, evaluation_location, source_work_variant_identity | Ч/П. incoming_grouping.go допускает подстановку location.id вместо work и временный variant по work/location. incoming_grouping_write сериализует work_id. incoming_match_candidates, incoming_active_membership, matching_delivery_source_fence, track_source_write и incoming_tag_encoding сверяют location, identity, шаги и участников. Смена work может инвалидировать группу, выбор, исправления и применение при тех же байтах. |

## Каталоги и идентификация

| Связь и носитель | Последствие и обратный путь |
|---|---|
| acoustid_request.go, обе сборки identity из SQL и capture | П/Ч. SHA256 от JSON под префиксом acoustid-lookup-v1 включает WorkID напрямую и через ImmutableMemberIdentity, FingerprintRowID и WinningResultID. Проверка полноты также требует ID. Сохранить отпечаток, namespace/algorithm, версии fpcalc и парсера, длительность, SHA при наличии и область источника. Проверить переход от пустого SHA к известному. Старый digest сам по себе не даёт исходных полей. |
| service/acoustid_durable.go → ReadCurrentAcoustIDLookup → provider_response_cache(provider_source_id,cache_key) → service/matching_evaluation.go и incoming_match_candidates.go | Ч/П/В. SQL заново выводит вход через work/root/location/steps, связывает provider_cache_key и configuration_identity с текущими attempt/job/execution_epoch и input_snapshot.work_id. Кеш проверяется по источнику, ключу и payload. В provider_fences остаются capture, request key, revision и источники. Согласованно менять чтение, блокировки ключа, запись и проверку актуальности. Явное обновление и проверка конфигурации остаются отдельными. |
| service/provider_fetch.go, provider_cache.go, provider_matching_snapshot.go, provider_musicbrainz_ttl_cooldown | Ч/П остаются по источнику, параметрам поиска и странице, MBID для lookup, artist-discography и browse с offset/limit. provider_source_entity, field_evidence, raw_source, граф, alias, lookup issue, версии и provider_artist_discography не требуют строки задачи для обычного чтения. В — operation.provider_source_id/cache_key, configuration_identity, provider_execution_epoch/result_epoch, mandatory_artist_search_attempts/last_charged_epoch ограничивают запись и бюджет. |
| artist_discography_checkpoint и provider_artist_discography_lease (owner_kind/owner_id, token), provider_artist_card_delivery.river_job_id, provider_musicbrainz_enrichment.outstanding_deliveries | В. Owner operation либо inline, страницы release_keys/hints нужны для продолжения. Доставка карточек и JSON карты job для обогащения привязаны к River. Потеря между HTTP и фиксацией может вызвать повторный запрос. Итоговый каталог отделён от промежуточного состояния. |
| library_recording_search_result.operation_id, manual_picker_search(request_id,operation_id) → manual_picker_search_result.operation_id | Ч/П. Два каскада от operation, у picker ещё каскад от search к result. library_recording_search.go и manual_picker_search.go читают снимок через JOIN operation, service/library_recording_search.go сначала получает операцию. Исчезают точная страница, payload, привязка запроса и повтор по request_id. Общий изменяемый кеш не гарантирует прежнюю страницу. |
| genre_catalog.refresh_operation_id/refresh_job_id, token | В. genre_catalog.go проверяет operation и river_job.args для активного обновления. Ч остаётся по items, Д — время последней попытки. |

## Сопоставление и ручные решения

| Связь и носитель | Последствие и обратный путь |
|---|---|
| matching_run.operation_id, id, immutable_plan, matching_run_target.target_capture, artist_search_revision.run_id, incoming_matching_generation.current_run_id | Ч/П/В. Родитель автоматического поиска получает тот же UUID, что run. Удаление operation каскадно снимает run и зависимые цели, ревизии, доставки, acquisition и зависимости, current_run_id обнуляется. matching_runtime_recovery.go местами ищет operation прямо по RunID. incoming_match_automatic_history.go читает последний target, parent, child, evaluation и apply. |
| incoming_matching_automatic_admission(fingerprint,original_run_id,original_operation_id), incoming_matching_reconcile_event(source_operation_id,source_attempt,registered_job_id,delivery_epoch,highest_delivery_attempt) | П/В. matching_automatic_admission.go возвращает AlreadyAdmitted по fingerprint даже без доступной операции. Уникальность источника события и маркеры доставки нужны против дублей. Потеря связи может оставить погашенный запрос без результата. |
| matching_delivery, matching_run.current/active_river_job_id, active_river_attempt, execution_epoch, active_execution_epoch | В. Сверка очереди, args.operation_id, recovery_version, consumed_at, attempt и claimed_execution_epoch перед заменой потерянной доставки в matching_runtime_recovery.go. |
| matching_acquisition.intent, matching_acquisition_phase.input/output/response_provenance, matching_provider_dependency(parent_run_id,request_id,accepted_artist_response) | Ч/П/В. request_id — дочерняя operation. Уникальный индекс artist_search_initial_owner читает initial_provider_inputs[0].operation_id для V2. matching_artist_response.go сверяет search delivery по operation_id и attempt, service/matching_acquisition*.go переносит request IDs, cache keys и digest ответов между волнами. Без подтверждений нельзя доказать состав ответа, даже если кеш ещё есть. |
| matching_fallback_request_registration.canonical_input, matching_fallback_search_receipt.request_input/payload, matching_fallback_stage_fact.fact | П/В. run_id и request_id ведут к run, operation и паре в provider_dependency. Квитанция связывает execution_epoch, provider_attempt, river_job_id с данными, факты включают ссылки на доказательства. matching_fallback_receipt.go и matching_fallback_request_registration.go проверяют вход, этап, ключ и ответ. Каскад от run теряет доказательства повторного применения. |
| incoming_match_evaluation.target_run_id, target_capture и digest, provider_fences, evaluation_evidence, current_artist_input/current_fallback_input, canonical_dependencies | Ч/П. Вне FK остаётся снимок. incoming_match_candidates.go проверяет ревизию, поколение, состав и источники, matching_artist_search_review, publication_auto_album_request и current_artwork_issues связывают target с run. incoming_match_canonical_dependency и authority группы сами по себе не заменяют снимок. |
| matching_apply_request(parent_run_id,apply_operation_id) ← matching_apply_receipt ← publication_automatic_album.receipt_operation_id | П/В. RESTRICT в обе стороны от request к родителям. Повтор применения и допуск публикации требуют свидетельства для группы. Связи track_source переживают удаление истории сами по себе. |
| manual_matching_admission(run_id,lookup_operation_id,original_members), manual_matching_lookup_seal(request_id,lookup_operation_id,cache_key,canonical_dependencies), manual_matching_receipt(response,retired_by_operation_id) | Ч/П. При удалении run каскадно теряются admission и seal. Lookup и операция погашения защищены RESTRICT. matching_publisher и service/matching_manual_acquisition сверяют lookup_operation_id в JSON. matching_manual_recordings отдельно ищет активную загрузку по operation и River. Сохранять выбор, исходный состав, версию карточки, ответ и факт погашения. |
| local_matching_receipt, incoming_group_unlink_receipt, incoming_group_return_automatic_receipt, musicbrainz_manual_entity_receipt и musicbrainz_manual_release_receipt | П остаётся по ключу команды или сущности и response/intent. Не приравнивать пользовательский request_id к provider dependency. Альбом удерживает local/manual receipt через FK. |
| matching_local_recheck.local_apply_operation_id, incumbent_snapshot, matching_local_recheck_source.work_id, matching_local_recheck_handoff.retrieval, matching_local_recheck_publication.operation_id/predecessor_snapshot | Ч/П/В. matching_local_recheck_admission.go загружает operation, outage_run_id, local_apply_operation_id и work_id в снимках, проверяет cleanup. Дочерние строки каскадны от recheck. Для возврата к предшественнику нужны поколение, claim и снимок до завершения переустановки. |

## Публикация, обложки и тексты

| Связь и носитель | Последствие и обратный путь |
|---|---|
| publication_automatic_album.apply_operation_id, scope, local_layout, album_delivery | П/В. GENERATED local_operation_id ведёт к operation при local_layout, receipt_operation_id к matching_apply_receipt при отсутствии local_layout и ручных квитанций. Иные ветви удерживают manual/local request. Дочерние publication_automatic_album_position, publication_automatic_album_legacy_position, publication_automatic_album_cover_demand, publication_automatic_album_lyrics_demand каскадны, job/delivery и planner_wake_generation нужны до расчёта всех позиций. |
| automatic_publication_outcome(apply_operation_id,position_id,publication_operation_id) | Д. publication_album_outcomes.go выводит последние итоги без JOIN operation. ID участвует в upsert и сортировке, ссылка на задачу может устареть. |
| track_publication_attempt.operation_id, frozen_inputs, prepared_lyrics, prepared_candidate, namespace_manifest и снимки запуска | П/В. publication_inputs.go требует work_id и probe_result_id, service/library_first_publication_preview.go переносит WorkID, publication_prepared_candidate.go включает operation_id в данные подтверждения. publication_source_admission.go проверяет work и metadata. publication_source_lifecycle(identity_kind='work',identity_id) хранит ревизию конкурирующих изменений наряду с location. |
| publication_execution_claim, publication_source_hold, publication_install_endpoint, publication_ordinary_install_permit и publication_prepared_install_permit | В/П. Проверять attempt, River job/attempt, boot, claim, epoch, generation, predecessor, install_scope и candidate/result receipt до фиксации либо восстановления файловой операции. Hold удерживает work, вариант, путь и назначение. Endpoint и разрешения установки связаны с попыткой, включая проверки без прямого FK к operation. |
| publication_result_receipt(operation_id,application_attempt,position_id,output_epoch,generation) | Ч/П. Строка переживает DELETE. readScanPipelinePublicationResultTx требует JOIN operation, succeeded, ту же attempt и отсутствие scan_pipeline_operation_end. Без истории скан теряет доказанное время публикации. track_publication, position_source_authority, publication_namespace_claim/reservation и reconciliation_request/dirty_scope используют позицию, версию или поколение. |
| publication_attempt_cover_input → track_publication.cover_embedding.receipt_operation_id | Ч/П. Снимок каскаден от попытки. CHECK и new_publication_cover_projection.go требуют ID в проекции, сверяют release, revision, mode, generation, SHA и производную с квитанцией при записи. Чтение сохранённой проекции не требует JOIN operation. Проверить также publication_source_republish_result.go и JSON кандидата. |
| release_publication_cover.acquisition_owner, library_artwork_delivery.river_job_id/job_args, cover_art_archive_resume.generation, cover_art_original_request_{budget,progress,used_token} | В/П. Владелец загрузки, токены бюджета и прогресс ограничивают повтор. Выбор selected/pending, library_artist_photo, cover_art_archive_release/image и publication_cover_derivative остаются по релизу, изображению и параметрам преобразования. |
| publication_lyrics_lookup.operation_id, lookup, source_tags | Ч/П/В. service/library_publication_lyrics_preparation.go строит ключ из версии, release, position, поколения, authority revision, association, SHA и lookup. Готовое читается по ключу, но валидатор требует непустой operation_id, уникальный индекс фиксирует его. Failed заменяется сравнением старого ID. publication_lyrics_lookup_recovery.go соединяет активную запись с operation и River. |
| publication_first_lyrics_result, publication_manual_lyrics_receipt, track_publication.initial_lyrics | Ч/П остаются по позиции, входу или поколению. Первый результат хранит окончательный исход, включая отсутствие синхронного текста. В — AutomaticAlbumFirstLyricsArgs передаёт apply_operation_id, delivery, position_id, lookup_key, отдельно от ExactLookupKey в integrations/lrclib. |

## Восстановление и наблюдение

| Связь и носитель | Последствие и обратный путь |
|---|---|
| scan_pipeline_run(scan_operation_id,scan_attempt,result), scan_pipeline_folder, scan_pipeline_analysis(work_id,operation_id), scan_pipeline_match_request | В/Ч. Каскад от scan удаляет run и эти три ветви. scan_pipeline_analysis_workload.go сверяет execution и operation. Не считать завершение родителя доказательством завершения потомков. |
| scan_pipeline_match_admission, scan_pipeline_match_followup, scan_pipeline_match_review, scan_pipeline_recheck_completion, scan_pipeline_album, scan_pipeline_publication, scan_pipeline_publication_request, scan_pipeline_operation_end | Ч/В/П. run_id, parent_run_id, apply_operation_id, parent_operation_id и operation_id связывают цепь без сплошных FK. scan_pipeline_workload, scan_pipeline_publication_workload и scan_pipeline_current_errors читают состояния, замену работ, job и границы явного retry. Иначе теряются принадлежность результата попытке и текущие ошибки. |
| publication_source_cleanup_request.originating_operation_id → publication_source_cleanup_hold_wait(origin_id,hold_operation_id,work_id) | В. Каскад снимает ожидания освобождения источников. publication_source_cleanup_{admission,analysis_resume,eligibility} повторно проверяют шаги, work identity и удержания. |
| source_cleanup_item(operation_id,source_snapshot,mutation_claim_uuid), source_cleanup_owner(work_id,operation_id,attempt,job,owner_uuid), source_cleanup_completion.work_id | В/П. Владелец и claim защищают физическое действие. Факт обработки остаётся без FK к work, но source_cleanup_completion.go сверяет JOIN work и identity, путь, размер, время и вариант. Утрата связи мешает отличить обработанный источник от нового. |
| source_cleanup_recovery_state, source_cleanup_recovery_item, source_cleanup_explicit_retry, source_cleanup_explicit_retry_item, source_cleanup_explicit_retry_resolution, source_cleanup_root_abandonment | В/П. original/recovery/returned_recovery_operation_id, frontier_revision, owner, исходные и consumed attempt/job/claim, binding, proof и evidence связывают набор элементов с повтором. publication_source_cleanup_frontier.go и retry_settlement проверяют точный состав, включая returned boot и River attempt. Потеря может повторить удаление либо оставить его незавершённым. |
| output_reset_journal(token,directory_manifest,cleanup_outcomes), obsolete_publication_output_cleanup.operation_id, publication_root_abandonment.evidence | В/П. output_reset.go сериализует removed_candidate_operation_ids. Epoch, namespace claims, generation и полные JSON снимки операций сверяются при отказе от старого корня. Нельзя стирать до подтверждённого завершения внешнего действия. |
| publication_workspace(operation_id,application_attempt,river_job_id,river_attempt,claim_uuid) | В. publication_workspace_cleanup.go — код, отдельной таблицы cleanup нет. readEligible смотрит reset, оба permit, retryable prepared attempt, operation и claim. Исчезновение владельца может преждевременно разрешить уборку. |
| operation.input_snapshot, river_job.args, jobs/river_change_wakes.go, publication/*job.go, jobs/install_publication.go и move_publication.go | В. Доставка по operation_id либо составным ключам выше. Не переносить job, attempt и execution_epoch в предметные ключи. Для delete_library_v1 остаток residual_publication_ids принадлежит незавершённому удалению. |
| operation_delivery_diagnostic.facts, operation progress/safe_error, jobs/delivery_diagnostics.go | Д для завершённой истории. Каскад теряет факты попытки и детализацию ошибки. Текущие retry и восстановление должны завершить чтение состояния до удаления. |

## Проверки для последующих изменений

1. На синтетике раздельно проверить удаление operation, замену work при неизменных байтах и повторное открытие. Сравнить результаты поиска, ручные решения, назначения, обложку, тексты и поколение. Считать HTTP по каждому источнику, включая отрицательные ответы. Изменённые параметры и версии проверять отдельно.
2. Двумя транзакциями совместить очистку с поздним ответом старой попытки, захватом новой, созданием квитанции и чтением результата. Проверить независимость соседних операций и отказ устаревшей записи.
3. Остановить сценарий между установкой и квитанцией, между удалением источника и фиксацией, при ожидающей доставке и незакрытом reset. Проверить восстановление без второго внешнего действия. Это сценарии приёмки, здесь они не запускались.

## Приложение. Все прямые ссылки на operation в исходной схеме

Цель одиночной ссылки — id, составной — (id, attempt, river_job_id). Таблица построена по DDL исходного коммита до параллельных изменений M04.

| Таблица | Поля | ON DELETE | Потеря |
|---|---|---|---|
| `library_recording_search_result` | `operation_id` | CASCADE | Ч/П |
| `manual_matching_admission` | `lookup_operation_id` | RESTRICT | Ч/П |
| `manual_matching_lookup_seal` | `lookup_operation_id` | RESTRICT | Ч/П |
| `manual_matching_receipt` | `retired_by_operation_id` | RESTRICT | Ч/П |
| `manual_picker_search` | `operation_id` | CASCADE | Ч/П |
| `matching_apply_request` | `apply_operation_id` | RESTRICT | Ч/П/В |
| `matching_fallback_request_registration` | `request_id` | RESTRICT | Ч/П/В |
| `matching_fallback_search_receipt` | `request_id` | RESTRICT | Ч/П/В |
| `matching_local_recheck` | `local_apply_operation_id` | RESTRICT | Ч/П/В |
| `matching_local_recheck_publication` | `operation_id` | RESTRICT | Ч/П/В |
| `matching_provider_dependency` | `request_id` | RESTRICT | Ч/П/В |
| `matching_run` | `operation_id` | CASCADE | Ч/П/В |
| `obsolete_publication_output_cleanup` | `operation_id` | RESTRICT | В |
| `operation_delivery_diagnostic` | `operation_id` | CASCADE | Д |
| `operation_source_work_hold` | `operation_id` | RESTRICT | В |
| `operation_tool_read_hold` | `operation_id` | RESTRICT | В |
| `publication_automatic_album` | `local_operation_id` | RESTRICT | В/П |
| `publication_execution_claim` | `operation_id, application_attempt, river_job_id` | RESTRICT DEFERRABLE INITIALLY IMMEDIATE | В |
| `publication_source_cleanup_request` | `originating_operation_id` | RESTRICT | В |
| `publication_source_hold` | `operation_id, application_attempt, river_job_id` | RESTRICT | В |
| `scan_pipeline_run` | `scan_operation_id` | CASCADE | Ч/П/В |
| `source_analysis_step` | `execution_operation_id, execution_operation_attempt, execution_job_id` | NO ACTION DEFERRABLE INITIALLY DEFERRED | Ч/П/В |
| `source_analysis_work_execution` | `operation_id` | RESTRICT | В |
| `source_cleanup_explicit_retry` | `original_operation_id, original_application_attempt, original_river_job_id` | RESTRICT | В/П |
| `source_cleanup_explicit_retry` | `recovery_operation_id` | RESTRICT | В/П |
| `source_cleanup_explicit_retry_resolution` | `recovery_operation_id` | RESTRICT | В/П |
| `source_cleanup_item` | `operation_id` | RESTRICT | В/П |
| `source_cleanup_owner` | `operation_id, application_attempt, river_job_id` | RESTRICT | В/П |
| `source_cleanup_recovery_state` | `original_operation_id` | RESTRICT | В/П |
| `source_scan_candidate` | `operation_id` | CASCADE | В/П |
| `tools_execution_claim` | `operation_id` | RESTRICT | В |
| `track_publication_attempt` | `operation_id` | RESTRICT | В/П |
