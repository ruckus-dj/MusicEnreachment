import type { Locale } from "../../i18n/types";

type FactLabels = Record<string, Record<Locale, string>>;
const label = (en: string, ru: string) => ({ en, ru });

export const deliveryFactLabels = {
  action: {
    create_staging_directory: label(
      "Create temporary output directory",
      "Создание временного выходного каталога",
    ),
    create_writer_marker: label(
      "Create writer marker",
      "Создание маркера записи",
    ),
    initialize_writer_marker: label(
      "Initialize writer marker",
      "Инициализация маркера записи",
    ),
    acquire_writer_marker: label(
      "Acquire writer marker",
      "Захват маркера записи",
    ),
    close_staging: label(
      "Close temporary output directory",
      "Закрытие временного выходного каталога",
    ),
    remove_staging: label(
      "Remove temporary output directory",
      "Удаление временного выходного каталога",
    ),
    close_writer_marker: label(
      "Close writer marker",
      "Закрытие маркера записи",
    ),
    remove_source_file: label("Remove source file", "Удаление исходного файла"),
    read_cover_body: label("Read cover image", "Чтение изображения обложки"),
    write_cover_body: label("Write cover image", "Запись изображения обложки"),
    analyze_source: label("Analyze source", "Анализ источника"),
    prepare_file: label("Prepare file", "Подготовка файла"),
    install_file: label("Install file", "Установка файла"),
    cleanup: label("Clean up", "Очистка"),
    release_claim: label("Release reservation", "Снятие резерва"),
    provider_request: label(
      "Request provider data",
      "Запрос данных у провайдера",
    ),
    decode_response: label("Decode response", "Декодирование ответа"),
    read_response_body: label("Read response body", "Чтение тела ответа"),
    persist_result: label("Save result", "Сохранение результата"),
    acquire_position: label(
      "Reserve album position",
      "Резервирование позиции альбома",
    ),
    reconcile_matching: label("Reconcile matches", "Сверка сопоставлений"),
    install_tool: label("Install tool", "Установка инструмента"),
    move_tools: label("Move tools", "Перенос инструментов"),
  },
  stage: {
    reading_state: label("Reading state", "Чтение состояния"),
    scanning_source: label("Scanning source", "Сканирование источника"),
    analyzing_source: label("Analyzing source", "Анализ источника"),
    preparing_file: label("Preparing file", "Подготовка файла"),
    installing_file: label("Installing file", "Установка файла"),
    cleaning_up: label("Cleaning up", "Очистка"),
    installing_tool: label("Installing tool", "Установка инструмента"),
    moving_tools: label("Moving tools", "Перенос инструментов"),
    matching: label("Matching", "Сопоставление"),
    dispatching: label("Dispatching", "Постановка в очередь"),
    preparing_assets: label("Preparing assets", "Подготовка материалов"),
    reading_cache: label("Reading cache", "Чтение кеша"),
    waiting_http_slot: label("Waiting for an HTTP slot", "Ожидание слота HTTP"),
    waiting_rate_limit: label(
      "Waiting for the rate limit",
      "Ожидание лимита запросов",
    ),
    http_request: label("HTTP request", "HTTP-запрос"),
    processing_response: label("Processing response", "Обработка ответа"),
    saving_result: label("Saving result", "Сохранение результата"),
    deferred_retry: label("Deferred retry", "Отложенный повтор"),
  },
  role: {
    source: label("Source", "Источник"),
    publication_staging: label(
      "Temporary publication directory",
      "Временный каталог публикации",
    ),
    writer_marker: label("Writer marker", "Маркер записи"),
    cover_original: label("Original cover image", "Оригинал обложки"),
    source_file: label("Source file", "Исходный файл"),
    staged_output: label("Temporary output file", "Временный выходной файл"),
    installed_output: label(
      "Installed output file",
      "Установленный выходной файл",
    ),
    provider_response: label("Provider response", "Ответ провайдера"),
    provider_cache: label("Provider cache", "Кеш провайдера"),
    album_position: label("Album position", "Позиция альбома"),
    reconciliation: label("Match reconciliation", "Сверка сопоставлений"),
    analysis_artifact: label("Analysis artifact", "Артефакт анализа"),
    tool: label("Tool", "Инструмент"),
  },
  databaseAction: {
    lock_publication_binding_owner: label(
      "Lock publication binding owner",
      "Блокировка владельца привязки публикации",
    ),
    lock_publication_binding_rows: label(
      "Lock publication bindings",
      "Блокировка привязок публикации",
    ),
    lock_publication_artist_owners: label(
      "Lock publication artist owners",
      "Блокировка владельцев исполнителей публикации",
    ),
    lock_publication_return_album: label(
      "Lock album for return to matching",
      "Блокировка альбома для возврата к сопоставлению",
    ),
    update_automatic_album_position: label(
      "Update automatic publication status for a track",
      "Обновление статуса автоматической публикации трека",
    ),
  },
  impact: {
    failed: label("Failed", "Сбой"),
    waiting: label("Waiting", "Ожидание"),
    deferred: label("Deferred", "Отложено"),
    cancelled: label("Cancelled", "Отменено"),
    fallback: label("Fallback used", "Использован запасной вариант"),
  },
  retryCondition: {
    resource_available: label(
      "Resource becomes available",
      "Ресурс станет доступен",
    ),
    dependency_ready: label(
      "Required work finishes",
      "Завершится необходимая задача",
    ),
    provider_available: label(
      "Provider becomes available",
      "Провайдер станет доступен",
    ),
    inputs_refreshed: label(
      "Inputs are refreshed",
      "Входные данные будут обновлены",
    ),
    not_applicable: label("Not applicable", "Не применимо"),
  },
  nextStep: {
    wait: label("Wait", "Подождите"),
    inspect_logs: label("Check the logs", "Проверьте журнал"),
    check_inputs: label("Check the inputs", "Проверьте входные данные"),
    check_permissions: label("Check permissions", "Проверьте права доступа"),
    use_fallback: label("Use the fallback", "Используйте запасной вариант"),
  },
} satisfies Record<string, FactLabels>;

export const deliveryDurationLabels = {
  http_exchange: label("HTTP exchange duration", "Длительность HTTP-обмена"),
  response_body: label(
    "Response body read duration",
    "Длительность чтения тела ответа",
  ),
} satisfies FactLabels;

export const deliveryDiagnosticCopy = {
  en: {
    httpError: (status: number) => `Provider returned HTTP ${status}`,
    stagingAccess:
      "Could not create the temporary output directory: permission denied.",
    writerAccess: "Could not create the writer marker: permission denied.",
    checkOutputPermissions:
      "Check write permissions for the output directory before retrying.",
    openSettings: "Open output settings",
    action: "Last confirmed action",
    stage: "Stage",
    role: "Affected object",
    databaseAction: "Database action",
    impact: "Effect on this execution",
    retryCondition: "Condition for another attempt",
    nextStep: "Recorded guidance",
    osCode: "OS code",
    reference: "Diagnostic ID",
    inspectLogs: "Check the logs.",
    findReference: "Search the logs for this ID.",
    disclosure: "Execution details",
    deliveryReason: "Delivery reason",
    cleanup: "Additional cleanup failure",
    child: "Required provider operation",
    operationId: "Provider operation ID",
    riverJobId: "River job ID",
    operationAttempt: "Operation attempt",
    riverAttempt: "River attempt",
    artistSearch: "MusicBrainz artist-search requests reserved",
    mandatoryArtistTimeout: "Required MusicBrainz artist search timed out.",
  },
  ru: {
    httpError: (status: number) => `Провайдер вернул HTTP ${status}`,
    stagingAccess:
      "Не удалось создать временный выходной каталог: нет прав на запись.",
    writerAccess: "Не удалось создать маркер записи: нет прав на запись.",
    checkOutputPermissions:
      "Перед повтором проверьте права на запись в выходной каталог.",
    openSettings: "Открыть настройки выходного каталога",
    action: "Последнее подтверждённое действие",
    stage: "Этап",
    role: "Затронутый объект",
    databaseAction: "Действие в БД",
    impact: "Последствие для этой попытки",
    retryCondition: "Условие новой попытки",
    nextStep: "Рекомендация",
    osCode: "Код ОС",
    reference: "ID диагностики",
    inspectLogs: "Проверьте журнал.",
    findReference: "Найдите этот ID в журнале.",
    disclosure: "Подробности выполнения",
    deliveryReason: "Причина сбоя доставки",
    cleanup: "Дополнительная ошибка очистки",
    child: "Необходимая операция провайдера",
    operationId: "ID операции провайдера",
    riverJobId: "ID задания River",
    operationAttempt: "Попытка операции",
    riverAttempt: "Попытка River",
    artistSearch: "Зарезервировано запросов поиска исполнителя в MusicBrainz",
    mandatoryArtistTimeout:
      "Истекло время обязательного поиска исполнителя в MusicBrainz.",
  },
};
