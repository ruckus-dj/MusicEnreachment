import type { Locale } from "../../i18n/types";
import operationKindLabels from "./operationKindLabels.json";
import type {
  OperationsPipelineProviderState,
  OperationsPipelineStageWorkloadBucket,
} from "./pipelineSnapshot";

type LocalizedText = Record<Locale, string>;

const numberFormats = {
  en: new Intl.NumberFormat("en"),
  ru: new Intl.NumberFormat("ru"),
};

function formatNumber(locale: Locale, value: number) {
  return numberFormats[locale].format(value);
}

/**
 * Copy for the compact background pipeline summary on the Operations screen.
 *
 * Counts and timestamps arrive already formatted for the locale. Queue names,
 * operation kinds and stage names stay API contract values unless this module
 * has product copy for them; only explicitly supported queues are shown.
 */
interface OperationsPipelineCopy {
  title: string;
  description: string;
  loading: string;
  loadError: string;
  poolsHeading: string;
  poolsEmpty: string;
  subprocessesHeading: string;
  subprocessesHelp: string;
  runsHeading: string;
  runsEmpty: string;
  runUnconfirmed: string;
  noStages: string;
  poolBusy: (busy: number, limit: number) => string;
  poolReady: (ready: number) => string;
  runningCount: (count: number) => string;
  operationId: (id: string) => string;
  scheduledRetries: (count: number) => string;
  recentDeliveryFailures: (count: number) => string;
  backgroundTask: string;
  providerState: Record<OperationsPipelineProviderState, string>;
  subprocessUsage: (busy: number, limit: number) => string;
  runAttempt: (attempt: number) => string;
  riverAttempt: (attempt: number) => string;
  runScanId: (id: string) => string;
  runAutomaticCompleted: string;
  runLastOutputGenerated: string;
  stageRecordedPending: (count: number) => string;
  stageWorkloadUnknown: string;
  stageWorkloadPartial: string;
  stageWorkload: Record<OperationsPipelineStageWorkloadBucket, string>;
  stageRetry: {
    waiting: string;
    positions: (count: number) => string;
    knownPositions: (count: number) => string;
    positionsUnknown: string;
    next: string;
    earliestKnown: string;
    scheduleUnknown: string;
    details: (id: string) => string;
    jobId: string;
    jobKind: string;
    riverAttempt: string;
    operationId: string;
    reason: string;
  };
  stageRecordedErrors: (count: number) => string;
  stageUnresolvedErrors: (count: number) => string;
  stageUnresolvedErrorsUnknown: string;
  stageManualDecisions: (count: number) => string;
  stageManualDecisionsUnknown: string;
  stageHistoricalManual: (count: number) => string;
  artworkUnavailable: string;
  openRelease: (id: string) => string;
  artworkNextStep: string;
  artworkFailuresTruncated: string;
  lyricsUnavailable: string;
  lyricsNextStep: string;
  lyricsFailuresTruncated: string;
  manualFailureHistory: string;
  manualSourceRecorded: string;
  manualLyricsRecorded: string;
  manualFailureTrack: (id: string) => string;
  manualFailuresTruncated: string;
}

export const operationsPipelineCopy = {
  en: {
    title: "Background pipeline",
    description: "Live status of queues, shared subprocesses and scan runs.",
    loading: "Loading pipeline state…",
    loadError: "Could not load pipeline state.",
    poolsHeading: "Queues",
    poolsEmpty: "No queues to report.",
    subprocessesHeading: "Heavy subprocesses",
    subprocessesHelp: "Shared limit for ffmpeg, ffprobe and fpcalc.",
    runsHeading: "Scan runs",
    runsEmpty: "No scan runs to report.",
    runUnconfirmed: "Automatic completion not confirmed",
    noStages: "No stage details.",
    poolBusy: (busy, limit) =>
      busy > limit
        ? `${formatNumber("en", busy)} claimed · limit ${formatNumber("en", limit)}`
        : `${formatNumber("en", busy)} / ${formatNumber("en", limit)} busy`,
    poolReady: (ready) => `${formatNumber("en", ready)} ready`,
    runningCount: (count) => `${formatNumber("en", count)} running`,
    operationId: (id) => `Operation ${id}`,
    scheduledRetries: (count) =>
      `Scheduled retries (${formatNumber("en", count)})`,
    recentDeliveryFailures: (count) =>
      `Recent background failures (${formatNumber("en", count)})`,
    backgroundTask: "Background task",
    providerState: {
      reading_cache: "Reading cache",
      waiting_http_slot: "Waiting for an HTTP slot",
      waiting_rate_limit: "Waiting for rate limit",
      http_request: "HTTP request in progress",
      processing_response: "Processing response",
      saving_result: "Saving result",
      deferred_retry: "Retry scheduled",
    },
    subprocessUsage: (busy, limit) =>
      `${formatNumber("en", busy)} / ${formatNumber("en", limit)} in use`,
    runAttempt: (attempt) => `Attempt ${formatNumber("en", attempt)}`,
    riverAttempt: (attempt) => `River attempt ${formatNumber("en", attempt)}`,
    runScanId: (id) => `Scan ${id}`,
    runAutomaticCompleted: "Automatic processing finished",
    runLastOutputGenerated: "Last confirmed new file generation",
    stageRecordedPending: (count) =>
      `Recorded pending: ${formatNumber("en", count)}`,
    stageWorkloadUnknown: "Current workload unknown",
    stageWorkloadPartial: "Partial counts",
    stageWorkload: {
      active: "{count} active",
      ready: "{count} ready",
      waitingDependency: "{count} waiting for dependencies",
      delayed: "{count} delayed",
      blocked: "{count} blocked",
      failed: "{count} failed",
    },
    stageRetry: {
      waiting: "Waiting for retry",
      positions: (count) => `Affected positions: ${formatNumber("en", count)}`,
      knownPositions: (count) =>
        `Known affected positions: ${formatNumber("en", count)}`,
      positionsUnknown: "Affected position count unknown",
      next: "Next retry:",
      earliestKnown: "Earliest known retry:",
      scheduleUnknown: "Retry time unavailable",
      details: (id) => `Details for River job ${id}`,
      jobId: "River job ID",
      jobKind: "Task type",
      riverAttempt: "River attempt",
      operationId: "Operation ID",
      reason: "Retry reason",
    },
    stageRecordedErrors: (count) =>
      `Recorded errors: ${formatNumber("en", count)}`,
    stageUnresolvedErrors: (count) =>
      `Unresolved errors: ${formatNumber("en", count)}`,
    stageUnresolvedErrorsUnknown: "Unresolved error count unknown",
    stageManualDecisions: (count) =>
      `Manual decisions needed: ${formatNumber("en", count)}`,
    stageManualDecisionsUnknown: "Manual decision count unknown",
    stageHistoricalManual: (count) =>
      `Recorded manual decisions: ${formatNumber("en", count)}`,
    artworkUnavailable:
      "Automatic publication could not prepare the album cover.",
    openRelease: (id) => `Open release ${id}`,
    artworkNextStep: "Update its artwork, then publish manually.",
    artworkFailuresTruncated: "Additional releases had cover failures.",
    lyricsUnavailable:
      "Automatic publication could not load synced lyrics from LRCLIB.",
    lyricsNextStep:
      "Open the release, review the affected tracks’ lyrics, then publish manually.",
    lyricsFailuresTruncated: "Additional releases had lyrics failures.",
    manualFailureHistory: "Recorded manual decisions (not current status)",
    manualSourceRecorded: "A usable source or audio stream had to be selected.",
    manualLyricsRecorded: "The lyrics needed review.",
    manualFailureTrack: (id) => `Track ${id}`,
    manualFailuresTruncated: "More tracks were recorded.",
  },
  ru: {
    title: "Фоновая обработка",
    description:
      "Текущее состояние очередей, общих подпроцессов и прогонов сканирования.",
    loading: "Загрузка состояния фоновой обработки…",
    loadError: "Не удалось загрузить состояние фоновой обработки.",
    poolsHeading: "Очереди",
    poolsEmpty: "Очередей для отображения нет.",
    subprocessesHeading: "Тяжёлые подпроцессы",
    subprocessesHelp: "Общий лимит для ffmpeg, ffprobe и fpcalc.",
    runsHeading: "Прогоны сканирования",
    runsEmpty: "Прогонов сканирования для отображения нет.",
    runUnconfirmed: "Завершение автоматической обработки не подтверждено",
    noStages: "Нет данных об этапах.",
    poolBusy: (busy, limit) =>
      busy > limit
        ? `${formatNumber("ru", busy)} взято в работу · лимит ${formatNumber("ru", limit)}`
        : `${formatNumber("ru", busy)} / ${formatNumber("ru", limit)} занято`,
    poolReady: (ready) => `${formatNumber("ru", ready)} готово`,
    runningCount: (count) => `${formatNumber("ru", count)} выполняется`,
    operationId: (id) => `Операция ${id}`,
    scheduledRetries: (count) =>
      `Запланированные повторы (${formatNumber("ru", count)})`,
    recentDeliveryFailures: (count) =>
      `Недавние фоновые сбои (${formatNumber("ru", count)})`,
    backgroundTask: "Фоновая задача",
    providerState: {
      reading_cache: "Чтение кеша",
      waiting_http_slot: "Ожидание слота HTTP",
      waiting_rate_limit: "Ожидание из-за лимита частоты",
      http_request: "Выполняется HTTP-запрос",
      processing_response: "Обработка ответа",
      saving_result: "Сохранение результата",
      deferred_retry: "Повтор запланирован",
    },
    subprocessUsage: (busy, limit) =>
      `${formatNumber("ru", busy)} / ${formatNumber("ru", limit)} используется`,
    runAttempt: (attempt) => `Попытка ${formatNumber("ru", attempt)}`,
    riverAttempt: (attempt) => `Попытка River ${formatNumber("ru", attempt)}`,
    runScanId: (id) => `Прогон ${id}`,
    runAutomaticCompleted: "Автоматическая обработка завершена",
    runLastOutputGenerated:
      "Последняя подтверждённая запись нового поколения файлов",
    stageRecordedPending: (count) =>
      `В ожидании по журналу: ${formatNumber("ru", count)}`,
    stageWorkloadUnknown: "Текущая нагрузка неизвестна",
    stageWorkloadPartial: "Неполные данные",
    stageWorkload: {
      active: "{count} в работе",
      ready: "{count} готово к запуску",
      waitingDependency: "{count} в ожидании зависимостей",
      delayed: "{count} отложено",
      blocked: "{count} заблокировано",
      failed: "{count} со сбоем",
    },
    stageRetry: {
      waiting: "Ожидает повтора",
      positions: (count) => `Затронуто позиций: ${formatNumber("ru", count)}`,
      knownPositions: (count) =>
        `Известно затронутых позиций: ${formatNumber("ru", count)}`,
      positionsUnknown: "Число затронутых позиций неизвестно",
      next: "Следующий повтор:",
      earliestKnown: "Самый ранний из известных повторов:",
      scheduleUnknown: "Время повтора неизвестно",
      details: (id) => `Подробности задачи River ${id}`,
      jobId: "ID задачи River",
      jobKind: "Тип задачи",
      riverAttempt: "Попытка River",
      operationId: "ID операции",
      reason: "Причина повтора",
    },
    stageRecordedErrors: (count) =>
      `Ошибок по журналу: ${formatNumber("ru", count)}`,
    stageUnresolvedErrors: (count) =>
      `Нерешённых ошибок: ${formatNumber("ru", count)}`,
    stageUnresolvedErrorsUnknown: "Число нерешённых ошибок неизвестно",
    stageManualDecisions: (count) =>
      `Требуется ручных решений: ${formatNumber("ru", count)}`,
    stageManualDecisionsUnknown: "Число ручных решений неизвестно",
    stageHistoricalManual: (count) =>
      `Ручных решений по журналу: ${formatNumber("ru", count)}`,
    artworkUnavailable:
      "Не удалось подготовить обложку альбома для автоматической публикации.",
    openRelease: (id) => `Открыть релиз ${id}`,
    artworkNextStep: "Обновите обложку и опубликуйте релиз вручную.",
    artworkFailuresTruncated:
      "Не удалось подготовить обложки и для других релизов.",
    lyricsUnavailable:
      "Не удалось загрузить синхронные тексты из LRCLIB для автоматической публикации.",
    lyricsNextStep:
      "Откройте релиз, проверьте тексты нужных треков и опубликуйте их вручную.",
    lyricsFailuresTruncated:
      "Не удалось загрузить тексты и для других релизов.",
    manualFailureHistory: "Ручные решения по журналу (не текущий статус)",
    manualSourceRecorded:
      "Требовалось выбрать пригодный исходник или аудиодорожку.",
    manualLyricsRecorded: "Требовалось проверить текст трека.",
    manualFailureTrack: (id) => `Трек ${id}`,
    manualFailuresTruncated: "В журнале есть и другие треки.",
  },
} as const satisfies Record<Locale, OperationsPipelineCopy>;

export function operationsPipelineStageWorkloadLabel(
  locale: Locale,
  bucket: OperationsPipelineStageWorkloadBucket,
  count: number,
) {
  return operationsPipelineCopy[locale].stageWorkload[bucket].replace(
    "{count}",
    formatNumber(locale, count),
  );
}

const poolLabels: Record<string, LocalizedText> = {
  "source-scan": { en: "Source scan", ru: "Сканирование источников" },
  source_analysis: { en: "Source analysis", ru: "Анализ источников" },
  "incoming-grouping": { en: "Incoming grouping", ru: "Группировка входящих" },
  "matching-local": { en: "Local matching", ru: "Локальное сопоставление" },
  "publication-preparation": {
    en: "Publication audio preparation",
    ru: "Подготовка аудиопубликации",
  },
  publication: { en: "Publication", ru: "Публикация" },
  "provider-musicbrainz": {
    en: "MusicBrainz requests",
    ru: "Запросы MusicBrainz",
  },
  "provider-acoustid": { en: "AcoustID requests", ru: "Запросы AcoustID" },
  "provider-lrclib": { en: "LRCLIB requests", ru: "Запросы LRCLIB" },
  "provider-apple-music": {
    en: "Apple Music requests",
    ru: "Запросы Apple Music",
  },
  "provider-cover-art-archive": {
    en: "Cover Art Archive requests",
    ru: "Запросы Cover Art Archive",
  },
  "provider-wikimedia": { en: "Wikimedia requests", ru: "Запросы Wikimedia" },
};

export function isOperationsPipelinePool(name: string) {
  return Object.hasOwn(poolLabels, name);
}

const stageLabels: Record<string, LocalizedText> = {
  scan: { en: "Scan", ru: "Сканирование" },
  analysis: { en: "Analysis", ru: "Анализ" },
  grouping: { en: "Grouping", ru: "Группировка" },
  matching: { en: "Matching", ru: "Сопоставление" },
  publication: { en: "Publication", ru: "Публикация" },
  dispatch: { en: "Dispatch", ru: "Диспетчеризация" },
  assets: { en: "Preparation", ru: "Подготовка" },
  artwork: { en: "Artwork", ru: "Обложки" },
};

const operationKinds: Record<string, LocalizedText> = operationKindLabels.kinds;

const executionStages: Record<string, LocalizedText> = {
  reading_state: {
    en: "Reading current state",
    ru: "Чтение актуального состояния",
  },
  scanning_source: {
    en: "Scanning source folders",
    ru: "Обход папок источника",
  },
  analyzing_source: {
    en: "Analyzing source file",
    ru: "Анализ исходного файла",
  },
  preparing_file: { en: "Preparing file", ru: "Подготовка файла" },
  installing_file: { en: "Installing file", ru: "Установка файла" },
  cleaning_up: { en: "Cleaning up", ru: "Очистка файлов" },
  installing_tool: { en: "Installing tool", ru: "Установка инструмента" },
  moving_tools: { en: "Moving tools", ru: "Перенос инструментов" },
  matching: { en: "Matching", ru: "Сопоставление" },
  dispatching: {
    en: "Checking work readiness",
    ru: "Проверка готовности задач",
  },
  preparing_assets: {
    en: "Preparing cover or lyrics",
    ru: "Подготовка обложки или текста",
  },
};

export function operationsPipelineExecutionStageLabel(
  locale: Locale,
  stage: string,
) {
  return executionStages[stage]?.[locale];
}

const jobKindLabels: Record<string, LocalizedText> = {
  bootstrap: { en: "Startup", ru: "Запуск" },
  operation_v1: { en: "Operation", ru: "Операция" },
  provider_fetch_v1: { en: "Provider request", ru: "Запрос к провайдеру" },
  operation_cleanup_v1: { en: "Service cleanup", ru: "Служебная очистка" },
  incoming_matching_reconcile_v1: {
    en: "Reconcile incoming matches",
    ru: "Сверка входящих сопоставлений",
  },
  matching_local_recheck_due_v1: {
    en: "Provisional Local match recheck",
    ru: "Проверка временного сопоставления Local",
  },
  matching_recheck_moved_finalize_v1: {
    en: "Finalize a match replacement",
    ru: "Завершение замены сопоставления",
  },
  library_artwork_dispatch_v1: {
    en: "Artwork dispatch",
    ru: "Диспетчеризация обложек",
  },
  library_artist_artwork_v1: {
    en: "Artist artwork",
    ru: "Обложки артиста",
  },
  library_artist_photo_v1: {
    en: "Artist photo",
    ru: "Фотография артиста",
  },
  library_edition_artwork_v1: {
    en: "Edition artwork",
    ru: "Обложка издания",
  },
  prepare_publication_assets_v1: {
    en: "Publication preparation",
    ru: "Подготовка публикации",
  },
  automatic_album_first_lyrics_v1: {
    en: "First-publication lyrics",
    ru: "Текст для первой публикации",
  },
  automatic_album_first_cover_v1: {
    en: "First-publication cover",
    ru: "Обложка для первой публикации",
  },
  automatic_album_position_v1: {
    en: "Queue a ready track for publication",
    ru: "Постановка готового трека в очередь публикации",
  },
  source_analysis_root_wake_v1: {
    en: "Admit pending source analysis",
    ru: "Запуск ожидающего анализа источников",
  },
  publication_source_cleanup_request_v1: {
    en: "Check source cleanup eligibility",
    ru: "Проверка условий очистки исходников",
  },
  publication_auto_album_v1: {
    en: "Automatic album publication",
    ru: "Автопубликация альбома",
  },
  genre_catalog_refresh_v1: {
    en: "Genre catalog refresh",
    ru: "Обновление каталога жанров",
  },
};

export function operationsPipelinePoolLabel(locale: Locale, name: string) {
  return poolLabels[name]?.[locale] ?? name;
}

export function operationsPipelineStageLabel(locale: Locale, name: string) {
  return stageLabels[name]?.[locale] ?? name;
}

export function operationsPipelineOperationKindLabel(
  locale: Locale,
  kind: string,
) {
  const unversioned = kind.replace(/_v\d+$/, "");
  return (
    jobKindLabels[kind]?.[locale] ??
    operationKinds[kind]?.[locale] ??
    operationKinds[unversioned]?.[locale] ??
    poolLabels[kind]?.[locale] ??
    kind
  );
}
