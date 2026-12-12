import type { Locale } from "../../i18n/types";
import type { OperationsListRow } from "./OperationsList";
import operationKinds from "./operationKindLabels.json";
import { operationMessages } from "./operationMessages";
import {
  operationsControllerCopy,
  operationsScreenCopy,
} from "./operationsScreenCopy";
import type {
  OperationCommandKind,
  OperationsFailure,
  OperationsNotice,
  OperationsPendingAction,
  OperationsRowAction,
  OperationsScreenRow,
} from "./operationsScreenModel";
import { formatOperationTimestamp } from "./operationTimestamp";
import { sourceCleanupOperationCopy } from "./sourceCleanupOperationCopy";
import { sourceScanOperationStages } from "./sourceScanOperationStages";

type LocalizedText = Record<Locale, string>;

const kindLabels: Record<string, LocalizedText> = operationKinds.kinds;

const deliveryReasonLabels = new Map<string, LocalizedText>([
  ["cancelled", { en: "Attempt cancelled", ru: "Попытка отменена" }],
  [
    "deadline_exceeded",
    { en: "Attempt timed out", ru: "Время выполнения попытки истекло" },
  ],
  ["database_error", { en: "Database error", ru: "Ошибка базы данных" }],
  [
    "database_contention",
    {
      en: "Another task is changing the same data",
      ru: "Другая задача одновременно меняет эти данные",
    },
  ],
  [
    "filesystem_error",
    { en: "File system error", ru: "Ошибка файловой системы" },
  ],
  ["network_error", { en: "Network error", ru: "Ошибка сети" }],
  [
    "provider_cooldown",
    { en: "Provider asked us to wait", ru: "Провайдер запросил паузу" },
  ],
  [
    "provider_unavailable",
    { en: "Provider unavailable", ru: "Провайдер недоступен" },
  ],
  [
    "admission_deadline",
    { en: "Request could not start in time", ru: "Запрос не успел начаться" },
  ],
  [
    "http_slot_deadline",
    {
      en: "No HTTP slot freed up in time",
      ru: "Слот HTTP не освободился вовремя",
    },
  ],
  [
    "rate_limit_deadline",
    {
      en: "Timed out waiting for the rate limit",
      ru: "Истекло время ожидания лимита частоты",
    },
  ],
  [
    "http_deadline",
    { en: "HTTP request timed out", ru: "Истекло время HTTP-запроса" },
  ],
  [
    "http_status",
    { en: "Provider HTTP error", ru: "Ошибка HTTP у провайдера" },
  ],
  ["inputs_changed", { en: "Inputs changed", ru: "Входные данные изменились" }],
  ["resource_busy", { en: "Resource is busy", ru: "Ресурс занят" }],
  [
    "dependency_pending",
    {
      en: "Required work is not finished",
      ru: "Нужная задача ещё не завершена",
    },
  ],
  [
    "provider_result_missing",
    { en: "No result found", ru: "Результат не найден" },
  ],
  [
    "provider_result_replaced",
    { en: "Provider reports a replacement", ru: "Провайдер сообщил о замене" },
  ],
  [
    "retry_window_expired",
    { en: "Retry window expired", ru: "Истекло окно повторных попыток" },
  ],
  ["invalid_response", { en: "Invalid response", ru: "Некорректный ответ" }],
  ["empty_response", { en: "Empty response", ru: "Пустой ответ" }],
  [
    "worker_panic",
    { en: "Worker stopped unexpectedly", ru: "Воркер аварийно завершился" },
  ],
  [
    "reason_unknown",
    { en: "Reason not established", ru: "Причина не установлена" },
  ],
]);

export function deliveryReasonLabel(
  {
    deliveryReason,
    deliveryHTTPStatus,
  }: Pick<OperationsScreenRow, "deliveryReason" | "deliveryHTTPStatus">,
  locale: Locale,
) {
  if (
    deliveryReason === "http_status" &&
    deliveryHTTPStatus != null &&
    Number.isInteger(deliveryHTTPStatus) &&
    deliveryHTTPStatus >= 100 &&
    deliveryHTTPStatus <= 599
  ) {
    return locale === "ru"
      ? `Провайдер вернул HTTP ${deliveryHTTPStatus}`
      : `Provider returned HTTP ${deliveryHTTPStatus}`;
  }
  return (deliveryReasonLabels.get(deliveryReason ?? "") ??
    deliveryReasonLabels.get("reason_unknown"))?.[locale];
}

const stageLabels: Record<string, LocalizedText> = {
  ...sourceCleanupOperationCopy.stages,
  ...sourceScanOperationStages,
  failed: { en: "Failed", ru: "Ошибка" },
  automatic_album_cover_unavailable: {
    en: "Cover preparation failed",
    ru: "Не удалось подготовить обложку",
  },
  succeeded: { en: "Completed", ru: "Завершена" },
  resolve: { en: "Preparing download", ru: "Подготовка загрузки" },
  download: { en: "Downloading files", ru: "Загрузка файлов" },
  extract: { en: "Unpacking files", ru: "Распаковка файлов" },
  materialize: { en: "Preparing files", ru: "Подготовка файлов" },
  files_materialized: { en: "Files prepared", ru: "Файлы подготовлены" },
  copy: { en: "Copying", ru: "Копирование" },
  verify: { en: "Verifying", ru: "Проверка" },
  commit_targets: { en: "Updating paths", ru: "Обновление путей" },
  prepare_restore: {
    en: "Preparing recovery",
    ru: "Подготовка восстановления",
  },
  switch: { en: "Switching folders", ru: "Переключение папок" },
  rollback_pending: { en: "Waiting to restore", ru: "Ожидание восстановления" },
  move: { en: "Moving tools folder", ru: "Перемещение папки инструментов" },
  probing: { en: "Inspecting audio", ru: "Анализ аудио" },
  fingerprinting: {
    en: "Calculating audio fingerprint",
    ru: "Расчёт аудиоотпечатка",
  },
  hashing: { en: "Calculating checksum", ru: "Расчёт контрольной суммы" },
  fetching_provider: {
    en: "Requesting MusicBrainz",
    ru: "Запрос к MusicBrainz",
  },
  fetching_acoustid: { en: "Requesting AcoustID", ru: "Запрос к AcoustID" },
  fetching_lyrics: { en: "Searching LRCLIB", ru: "Поиск текста в LRCLIB" },
  lyrics_ready: { en: "Lookup result saved", ru: "Результат поиска сохранён" },
  lyrics_preparation_failed: {
    en: "Lyrics lookup failed",
    ru: "Не удалось выполнить поиск текста",
  },
  provider_cache_reused: {
    en: "Using saved data",
    ru: "Использованы сохранённые данные",
  },
  provider_fallback_result_reused: {
    en: "Using saved fallback results",
    ru: "Использованы сохранённые результаты поиска",
  },
  provider_fallback_lookup_reused: {
    en: "Using saved fallback lookup",
    ru: "Использованы сохранённые результаты поиска",
  },
  provider_result_reused: {
    en: "Using saved results",
    ru: "Использованы сохранённые результаты",
  },
  provider_response_saved: { en: "Results saved", ru: "Результаты сохранены" },
  provider_fetch_failed: {
    en: "Request failed",
    ru: "Не удалось выполнить запрос",
  },
  provider_temporarily_unavailable: {
    en: "MusicBrainz temporarily unavailable",
    ru: "MusicBrainz временно недоступен",
  },
  waiting_provider: {
    en: "Waiting for catalog responses",
    ru: "Ожидание ответов каталога",
  },
  manual_lookup: { en: "Manual lookup", ru: "Ручной поиск" },
  refreshing: { en: "Refreshing catalog", ru: "Обновление каталога" },
  reconciling: { en: "Reconciling publication", ru: "Сверка публикации" },
  waiting: { en: "Waiting", ru: "Ожидание" },
  completed: { en: "Completed", ru: "Завершено" },
  review_required: { en: "Review required", ru: "Требуется проверка" },
  applied: { en: "Applied", ru: "Применено" },
  pending_seal: { en: "Preparing results", ru: "Подготовка результатов" },
  review_pending: { en: "Waiting for review", ru: "Ожидание проверки" },
  manual_review: { en: "Waiting for review", ru: "Ожидание проверки" },
  source_republish_recovery_required: {
    en: "Publication recovery required",
    ru: "Требуется восстановление публикации",
  },
  cleanup_recovery_required: {
    en: "Source cleanup recovery required",
    ru: "Требуется восстановление очистки исходных файлов",
  },
  cleanup_retry_running: {
    en: "Retrying source cleanup",
    ru: "Повторная очистка исходных файлов",
  },
  cleanup_retry_recovery_required: {
    en: "Source cleanup recovery required",
    ru: "Требуется восстановление очистки исходных файлов",
  },
  preparing: { en: "Preparing publication", ru: "Подготовка публикации" },
  running: { en: "Running", ru: "Выполняется" },
  rolled_back: {
    en: "Restored previous folder",
    ru: "Восстановлена прежняя папка",
  },
  switched: { en: "Folder switched", ru: "Папка переключена" },
  source_changed: { en: "Source changed", ru: "Источник изменился" },
  removal_scope_stale: {
    en: operationMessages.en.staleScope,
    ru: operationMessages.ru.staleScope,
  },
  removal_path_conflict: {
    en: operationMessages.en.removalStateConflict,
    ru: operationMessages.ru.removalStateConflict,
  },
  removal_incomplete: {
    en: operationMessages.en.removalStateRetry,
    ru: operationMessages.ru.removalStateRetry,
  },
};

const targetLabels: Record<string, LocalizedText> = {
  install: { en: "Tool", ru: "Инструмент" },
  activate: { en: "Tool", ru: "Инструмент" },
  delete: { en: "Tool", ru: "Инструмент" },
  move_tools_root: { en: "Tools folder", ru: "Папка инструментов" },
  scan_source: { en: "Source", ru: "Источник" },
  analyze_source: { en: "Source", ru: "Источник" },
  cleanup_source_analysis_artifacts: sourceCleanupOperationCopy.target,
  provider_release_lookup: { en: "MusicBrainz", ru: "MusicBrainz" },
  provider_recording_lookup: { en: "MusicBrainz", ru: "MusicBrainz" },
  provider_release_search: { en: "MusicBrainz", ru: "MusicBrainz" },
  provider_recording_search: { en: "MusicBrainz", ru: "MusicBrainz" },
  provider_artist_search: { en: "MusicBrainz", ru: "MusicBrainz" },
  provider_artist_release_browse: { en: "MusicBrainz", ru: "MusicBrainz" },
  provider_acoustid_lookup: { en: "AcoustID", ru: "AcoustID" },
  matching_evaluation_v1: { en: "Library recordings", ru: "Записи библиотеки" },
  matching_apply_v1: { en: "Library recordings", ru: "Записи библиотеки" },
  publish_track_v1: { en: "Track", ru: "Трек" },
  prepare_publication_lyrics_v1: { en: "LRCLIB", ru: "LRCLIB" },
  cleanup_publication_sources_v1: {
    en: "Published source files",
    ru: "Исходные файлы публикации",
  },
  retry_publication_sources_v1: {
    en: "Published source files",
    ru: "Исходные файлы публикации",
  },
  obsolete_publication_output_cleanup_v1: {
    en: "Publication files",
    ru: "Файлы публикации",
  },
  refresh_genre_catalog_v1: { en: "Genre catalog", ru: "Каталог жанров" },
};

function operationKindLabel(kind: string, locale: Locale): string {
  const copy = operationMessages[locale];
  switch (kind) {
    case "analyze_source_file":
      return copy.analyzeSource;
    case "match_incoming_files":
      return copy.matchIncoming;
    case "remove_artist":
      return copy.removeArtist;
    case "remove_library":
      return copy.removeLibrary;
    case "remove_publications":
      return copy.removePublications;
    default:
      return kindLabels[kind]?.[locale] ?? operationKinds.fallback[locale];
  }
}

function operationTargetLabel(
  {
    kind,
    targetLabel,
    tool,
  }: Pick<OperationsScreenRow, "kind" | "targetLabel" | "tool">,
  locale: Locale,
): string {
  if (targetLabel) return targetLabel;
  if (kind === "install" && tool) {
    const name = tool.kind === "ffmpeg" ? "FFmpeg" : "fpcalc";
    return `${name}, ${locale === "ru" ? "версия" : "version"} ${tool.release}`;
  }
  if (
    kind === "remove_artist" ||
    kind === "remove_library" ||
    kind === "remove_publications"
  )
    return operationMessages[locale].unknownTarget;
  return operationTargetFallback(kind, locale);
}

export function operationTargetFallback(kind: string, locale: Locale): string {
  return (
    targetLabels[kind]?.[locale] ??
    (locale === "ru" ? "Объект операции" : "Operation target")
  );
}

export function operationStateLabel(state: string, locale: Locale): string {
  if (state === "queued" || state === "running" || state === "failed")
    return operationsScreenCopy[locale][state];
  if (state === "succeeded") return locale === "ru" ? "Завершена" : "Completed";
  return locale === "ru" ? "Статус операции" : "Operation status";
}

export function operationStageLabel(
  stage: string,
  locale: Locale,
): string | undefined {
  const retrying = stage.startsWith("retry:");
  const code = retrying ? stage.slice("retry:".length) : stage;
  const label = stageLabels[code]?.[locale];
  if (!label || !retrying) return label;
  return locale === "ru"
    ? `Повтор: ${label.toLocaleLowerCase(locale)}`
    : `Retry: ${label}`;
}

function measuredProgressLabel(row: OperationsScreenRow, locale: Locale) {
  if (!row.progress) return undefined;
  const { completed, total } = row.progress;
  if (
    !Number.isFinite(completed) ||
    total == null ||
    !Number.isFinite(total) ||
    total <= 0
  )
    return undefined;
  const downloading =
    row.kind === "install" &&
    row.state === "running" &&
    (row.stage === "download" || row.stage === "retry:download");
  if (!downloading && !(row.kind === "move_tools_root" && row.stage === "copy"))
    return undefined;
  const percent = Math.floor(
    (Math.max(0, Math.min(completed, total)) / total) * 100,
  );
  return new Intl.NumberFormat(locale, {
    style: "percent",
    maximumFractionDigits: 0,
  }).format(percent / 100);
}

const pendingLabels = {
  retry: "retrying",
  dismiss: "dismissing",
  abandon: "abandoning",
} as const;

function operationRetrySchedule(
  row: Pick<OperationsScreenRow, "state" | "retryScheduledAt">,
  locale: Locale,
) {
  if (!hasOperationRetry(row)) return undefined;
  return operationsScreenCopy[locale].retryScheduledFor(
    formatOperationTimestamp(row.retryScheduledAt, locale),
  );
}

function hasOperationRetry(
  row: Pick<OperationsScreenRow, "state" | "retryScheduledAt">,
) {
  return (
    row.retryScheduledAt != null &&
    (row.state === "running" || row.state === "queued")
  );
}

function operationPresentationState(
  row: Pick<OperationsScreenRow, "state" | "displayState" | "retryScheduledAt">,
) {
  return (
    row.displayState ?? (hasOperationRetry(row) ? "waiting_retry" : row.state)
  );
}

function operationDisplayLabel(state: string, locale: Locale) {
  const copy = operationsScreenCopy[locale];
  switch (state) {
    case "waiting_retry":
      return copy.waitingForRetry;
    case "waiting_dependency":
      return copy.waitingForDependency;
    case "unconfirmed":
      return copy.unconfirmedExecution;
    default:
      return operationStateLabel(state, locale);
  }
}

function operationDisplayDetail(
  row: Pick<OperationsScreenRow, "displayState" | "stage">,
  state: string,
  locale: Locale,
) {
  const copy = operationsScreenCopy[locale];
  if (state === "unconfirmed") return copy.noConfirmedDelivery;
  if (row.displayState === "queued") return copy.waitingToStart;
  if (state === "waiting_retry" || state === "waiting_dependency") return;
  if (row.stage && !(state === "running" && row.stage === "queued")) {
    return operationStageLabel(row.stage, locale);
  }
}

export function presentOperationRow(
  row: OperationsScreenRow,
  locale: Locale,
  pending?: OperationsPendingAction,
  requestAbandon?: (
    rowId: string,
    action: Extract<OperationsRowAction, { kind: "abandon" }>,
  ) => void,
): OperationsListRow {
  const copy = operationsScreenCopy[locale];
  const retrySchedule = operationRetrySchedule(row, locale);
  const displayState = operationPresentationState(row);
  const state = operationDisplayLabel(displayState, locale);
  const stage =
    displayState === "waiting_retry" ||
    (displayState === "unconfirmed" && row.deliveryReason)
      ? deliveryReasonLabel(row, locale)
      : operationDisplayDetail(row, displayState, locale);
  const failed = row.state === "failed";
  const failureText =
    row.kind === "prepare_publication_cover"
      ? locale === "ru"
        ? "Откройте релиз и проверьте обложку. При необходимости обновите её и запустите публикацию вручную."
        : "Open the release and check its cover. If needed, update it and publish manually."
      : [row.safeError, row.providerFailure].filter(Boolean).join(" ") ||
        deliveryReasonLabel(row, locale);
  return {
    id: row.id,
    target: operationTargetLabel(row, locale),
    targetHref: row.targetHref,
    targetDetail: row.targetDetail,
    operation: operationKindLabel(row.kind, locale),
    state,
    stateTone: failed
      ? "error"
      : displayState === "running" || displayState === "queued"
        ? "info"
        : "neutral",
    stage: row.kind === "install" && state === stage ? undefined : stage,
    retrySchedule,
    progress:
      displayState === "running"
        ? measuredProgressLabel(row, locale)
        : undefined,
    created: formatOperationTimestamp(row.createdAt, locale),
    error: failed ? failureText : undefined,
    actions: failed
      ? row.actions?.map((action) => {
          if (action.kind === "reviewRemoval") {
            return {
              id: "review",
              label: operationMessages[locale].returnAndConfirm,
              href: action.href,
            };
          }
          const isPending =
            pending?.rowId === row.id && pending.action === action.kind;
          return {
            id: action.kind,
            label: copy[isPending ? pendingLabels[action.kind] : action.kind],
            onPress:
              action.kind === "abandon"
                ? () => requestAbandon?.(row.id, action)
                : action.onPress,
            isDestructive: action.kind === "abandon" || action.destructive,
            isPending,
            isDisabled: Boolean(pending) && !isPending,
          };
        })
      : undefined,
  };
}

export function presentOperationsNotice(
  notice: OperationsNotice,
  locale: Locale,
) {
  return notice.kind === "detail"
    ? notice.text
    : operationsScreenCopy[locale][notice.kind];
}

export function presentOperationsFailure(
  { safeDetail, httpStatus }: OperationsFailure,
  action: OperationCommandKind | "load",
  locale: Locale,
): string {
  const copy = operationsControllerCopy[locale];
  return (
    safeDetail ??
    (httpStatus === undefined
      ? copy[`${action}Error`]
      : copy[`${action}HttpError`](httpStatus))
  );
}
