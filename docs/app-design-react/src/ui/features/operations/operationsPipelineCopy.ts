import type { Locale } from "../../i18n/types";
import operationKindLabels from "./operationKindLabels.json";

type LocalizedText = Record<Locale, string>;

const numberFormats = {
  en: new Intl.NumberFormat("en"),
  ru: new Intl.NumberFormat("ru"),
};
const russianPlurals = new Intl.PluralRules("ru");

function formatNumber(locale: Locale, value: number) {
  return numberFormats[locale].format(value);
}

function russianErrors(count: number) {
  const formatted = formatNumber("ru", count);
  const category = russianPlurals.select(count);
  if (category === "one") return `${formatted} ошибка`;
  if (category === "few") return `${formatted} ошибки`;
  return `${formatted} ошибок`;
}

/**
 * Copy for the compact background pipeline summary on the Operations screen.
 *
 * Counts and timestamps arrive already formatted for the locale. Queue names,
 * operation kinds and stage names stay API contract values unless this module
 * has product copy for them; an unknown value is shown unchanged so a new
 * backend queue remains identifiable.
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
  runInProgress: string;
  noStages: string;
  poolBusy: (busy: number, limit: number) => string;
  poolReady: (ready: number) => string;
  runningCount: (count: number) => string;
  operationId: (id: string) => string;
  waitingLimit: string;
  waitingResponse: string;
  subprocessUsage: (busy: number, limit: number) => string;
  runAttempt: (attempt: number) => string;
  runScanId: (id: string) => string;
  runFinished: (time: string) => string;
  stagePending: (count: number) => string;
  stageErrors: (count: number) => string;
  stageManual: (count: number) => string;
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
    runInProgress: "In progress",
    noStages: "No stage details.",
    poolBusy: (busy, limit) =>
      `${formatNumber("en", busy)} / ${formatNumber("en", limit)} busy`,
    poolReady: (ready) => `${formatNumber("en", ready)} ready`,
    runningCount: (count) => `${formatNumber("en", count)} running`,
    operationId: (id) => `Operation ${id}`,
    waitingLimit: "Waiting for limit",
    waitingResponse: "Waiting for response",
    subprocessUsage: (busy, limit) =>
      `${formatNumber("en", busy)} / ${formatNumber("en", limit)} in use`,
    runAttempt: (attempt) => `Attempt ${formatNumber("en", attempt)}`,
    runScanId: (id) => `Scan ${id}`,
    runFinished: (time) => `Finished ${time}`,
    stagePending: (count) => `${formatNumber("en", count)} pending`,
    stageErrors: (count) =>
      `${formatNumber("en", count)} ${count === 1 ? "error" : "errors"}`,
    stageManual: (count) => `${formatNumber("en", count)} manual`,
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
    runInProgress: "Выполняется",
    noStages: "Нет данных об этапах.",
    poolBusy: (busy, limit) =>
      `${formatNumber("ru", busy)} / ${formatNumber("ru", limit)} занято`,
    poolReady: (ready) => `${formatNumber("ru", ready)} готово`,
    runningCount: (count) => `${formatNumber("ru", count)} выполняется`,
    operationId: (id) => `Операция ${id}`,
    waitingLimit: "Ожидает лимита",
    waitingResponse: "Ожидает ответа",
    subprocessUsage: (busy, limit) =>
      `${formatNumber("ru", busy)} / ${formatNumber("ru", limit)} используется`,
    runAttempt: (attempt) => `Попытка ${formatNumber("ru", attempt)}`,
    runScanId: (id) => `Прогон ${id}`,
    runFinished: (time) => `Завершён ${time}`,
    stagePending: (count) => `${formatNumber("ru", count)} в ожидании`,
    stageErrors: russianErrors,
    stageManual: (count) => `${formatNumber("ru", count)} вручную`,
  },
} as const satisfies Record<Locale, OperationsPipelineCopy>;

const poolLabels: Record<string, LocalizedText> = {
  "source-scan": { en: "Source scan", ru: "Сканирование источников" },
  "pipeline-dispatch": { en: "Dispatchers", ru: "Диспетчеры" },
  source_analysis: { en: "Source analysis", ru: "Анализ источников" },
  "incoming-grouping": { en: "Incoming grouping", ru: "Группировка входящих" },
  "matching-handoff": {
    en: "Matching dispatch",
    ru: "Отправка задач сопоставления",
  },
  "matching-local": {
    en: "Local matching",
    ru: "Локальное сопоставление",
  },
  "matching-local-recheck": {
    en: "Matching recheck",
    ru: "Повторная проверка сопоставления",
  },
  "matching-review": {
    en: "Matching review",
    ru: "Фоновая сверка сопоставления",
  },
  publication: { en: "Publication", ru: "Публикация" },
  "publication-preparation": {
    en: "Publication audio preparation",
    ru: "Подготовка аудиопубликации",
  },
  "publication-assets": {
    en: "Publication assets",
    ru: "Материалы публикации",
  },
  "publication-auto-album": {
    en: "Automatic album publication",
    ru: "Автопубликация альбомов",
  },
  "library-artwork": { en: "Artwork walk", ru: "Обход обложек" },
  "library-artist-photo": {
    en: "Artist photos",
    ru: "Фотографии артистов",
  },
  "library-release-covers": {
    en: "Release covers",
    ru: "Обложки изданий",
  },
  "provider-acoustid": { en: "AcoustID requests", ru: "Запросы AcoustID" },
  "provider-musicbrainz-public": {
    en: "Public MusicBrainz",
    ru: "Публичный MusicBrainz",
  },
  "provider-musicbrainz-self-hosted": {
    en: "Self-hosted MusicBrainz",
    ru: "Собственный MusicBrainz",
  },
  tools: { en: "Tool operations", ru: "Операции с инструментами" },
  maintenance: { en: "Maintenance", ru: "Обслуживание" },
  "genre-catalog": { en: "Genre catalog", ru: "Каталог жанров" },
};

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

const jobKindLabels: Record<string, LocalizedText> = {
  bootstrap: { en: "Startup", ru: "Запуск" },
  operation_v1: { en: "Operation", ru: "Операция" },
  provider_fetch_v1: { en: "Provider request", ru: "Запрос к провайдеру" },
  operation_cleanup_v1: { en: "Service cleanup", ru: "Служебная очистка" },
  source_analysis_pending_dispatch_v1: {
    en: "Analysis dispatch",
    ru: "Диспетчеризация анализа",
  },
  matching_reconcile_dispatch_v1: {
    en: "Matching dispatch",
    ru: "Диспетчеризация сопоставления",
  },
  matching_local_recheck_v1: {
    en: "Local matching recheck",
    ru: "Повторная проверка локального сопоставления",
  },
  matching_artist_review_refresh_v1: {
    en: "Matching review refresh",
    ru: "Обновление сверки сопоставления",
  },
  publication_source_cleanup_dispatch_v1: {
    en: "Source cleanup dispatch",
    ru: "Диспетчеризация очистки исходников",
  },
  publication_reconciliation_dispatch_v1: {
    en: "Publication recovery dispatch",
    ru: "Диспетчеризация восстановления публикаций",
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
  publication_album_discography_v1: {
    en: "Album discography",
    ru: "Дискография альбома",
  },
  publication_auto_album_v1: {
    en: "Automatic album publication",
    ru: "Автопубликация альбома",
  },
  genre_catalog_refresh_v1: {
    en: "Genre catalog refresh",
    ru: "Обновление каталога жанров",
  },
  genre_catalog_refresh_dispatch_v1: {
    en: "Genre catalog dispatch",
    ru: "Диспетчеризация каталога жанров",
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
