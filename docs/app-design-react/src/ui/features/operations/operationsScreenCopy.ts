import type { OperationsListCopy } from "./OperationsList";

/**
 * Screen copy shared by the application and the demo prototype.
 *
 * The colocated Operations list already receives every row, filter and action
 * through props. This catalog covers only the parts both hosts render the same
 * way: list chrome, status/kind filter labels, row action labels and the
 * pagination range. Transport-specific notices are below.
 */
export interface OperationsScreenCopy extends OperationsListCopy {
  attention: string;
  allStatuses: string;
  failed: string;
  running: string;
  waitingForRetry: string;
  waitingForDependency: string;
  unconfirmedExecution: string;
  noConfirmedDelivery: string;
  waitingToStart: string;
  retryScheduledFor: (time: string) => string;
  blocked: string;
  superseded: string;
  blockingPublication: string;
  newerReconciliation: string;
  relatedOperationId: string;
  reviewTrackPublication: string;
  queued: string;
  allKinds: string;
  kindPublication: string;
  kindAnalysis: string;
  kindRemoval: string;
  kindMatching: string;
  paginationRange: string;
  issueCount: string;
  retry: string;
  retrying: string;
  dismiss: string;
  dismissing: string;
  dismissed: string;
  retried: string;
  abandon: string;
  abandoning: string;
  abandoned: string;
  abandonError: string;
  retryError: string;
  dismissError: string;
}

export const operationsScreenCopy = {
  en: {
    title: "Current operations",
    description: "Work in progress and errors that need attention.",
    refresh: "Refresh",
    refreshing: "Refreshing…",
    loading: "Loading operations…",
    loadError: "Could not load operations.",
    retryLoad: "Retry loading",
    emptyTitle: "No current operations",
    emptyDescription:
      "Work in progress and failed operations will appear here.",
    target: "Target",
    operation: "Operation",
    stateStage: "Status / stage",
    progress: "Progress",
    created: "Created",
    error: "Error",
    actions: "Actions",
    footnote:
      "Queued, waiting, running, and failed operations are shown. Completed operations are hidden.",
    search: "Search operations",
    statusFilter: "Status",
    kindFilter: "Kind",
    details: "Details",
    close: "Close",
    previous: "Previous",
    next: "Next",
    allStatuses: "All",
    attention: "Needs attention",
    failed: "Failed",
    running: "Running",
    waitingForRetry: "Waiting for retry",
    waitingForDependency: "Waiting for provider data",
    unconfirmedExecution: "Execution unconfirmed",
    noConfirmedDelivery: "No active delivery has been confirmed.",
    waitingToStart: "Waiting to start",
    retryScheduledFor: (time: string) => `Retry scheduled for ${time}`,
    blocked: "Blocked",
    superseded: "Superseded",
    blockingPublication: "Blocking publication",
    newerReconciliation: "Newer reconciliation",
    relatedOperationId: "Operation ID",
    reviewTrackPublication: "Open track publication",
    queued: "Queued",
    allKinds: "All kinds",
    kindPublication: "Publication",
    kindAnalysis: "Analysis",
    kindRemoval: "Removal",
    kindMatching: "Matching",
    paginationRange: "{from}–{to} of {total}",
    issueCount: "Unresolved issues: {count}.",
    retry: "Retry",
    retrying: "Retrying…",
    dismiss: "Dismiss",
    dismissing: "Dismissing…",
    dismissed: "Operation dismissed.",
    retried: "Retry accepted. Check the queue for its status.",
    abandon: "Abandon…",
    abandoning: "Loading…",
    abandoned: "Unfinished republications abandoned.",
    abandonError: "Could not abandon unfinished republications.",
    retryError: "Could not retry operation.",
    dismissError: "Could not dismiss operation.",
  },
  ru: {
    title: "Текущие операции",
    description: "Работа в процессе и ошибки, требующие внимания.",
    refresh: "Обновить",
    refreshing: "Обновление…",
    loading: "Загрузка операций…",
    loadError: "Не удалось загрузить операции.",
    retryLoad: "Повторить загрузку",
    emptyTitle: "Нет текущих операций",
    emptyDescription:
      "Здесь появятся операции в процессе и неудачные операции.",
    target: "Объект",
    operation: "Операция",
    stateStage: "Статус / этап",
    progress: "Прогресс",
    created: "Создано",
    error: "Ошибка",
    actions: "Действия",
    footnote:
      "Показаны операции в очереди, ожидающие, выполняемые и неудачные. Завершённые операции скрыты.",
    search: "Поиск операций",
    statusFilter: "Статус",
    kindFilter: "Тип",
    details: "Подробности",
    close: "Закрыть",
    previous: "Назад",
    next: "Вперёд",
    allStatuses: "Все",
    attention: "Требует внимания",
    failed: "Ошибка",
    running: "Выполняется",
    waitingForRetry: "Ожидает повтора",
    waitingForDependency: "Ожидает данных провайдера",
    unconfirmedExecution: "Выполнение не подтверждено",
    noConfirmedDelivery: "Активная попытка не подтверждена.",
    waitingToStart: "Ожидает запуска",
    retryScheduledFor: (time: string) => `Повтор запланирован на ${time}`,
    blocked: "Заблокирована",
    superseded: "Заменена",
    blockingPublication: "Блокирующая публикация",
    newerReconciliation: "Более новая сверка",
    relatedOperationId: "ID операции",
    reviewTrackPublication: "Открыть публикацию трека",
    queued: "В очереди",
    allKinds: "Все типы",
    kindPublication: "Публикация",
    kindAnalysis: "Анализ",
    kindRemoval: "Удаление",
    kindMatching: "Сопоставление",
    paginationRange: "{from}–{to} из {total}",
    issueCount: "Нерешённых ошибок: {count}.",
    retry: "Повторить",
    retrying: "Повтор…",
    dismiss: "Скрыть",
    dismissing: "Скрытие…",
    dismissed: "Операция скрыта.",
    retried: "Повтор принят. Его статус можно посмотреть в очереди.",
    abandon: "Прервать…",
    abandoning: "Загрузка…",
    abandoned: "Незавершённые перепубликации прерваны.",
    abandonError: "Не удалось прервать незавершённые перепубликации.",
    retryError: "Не удалось повторить операцию.",
    dismissError: "Не удалось скрыть операцию.",
  },
} as const satisfies Record<"en" | "ru", OperationsScreenCopy>;

export const operationsControllerCopy = {
  en: {
    ...operationsScreenCopy.en,
    retryHttpError: (status: number) =>
      `Could not retry operation (HTTP ${status}).`,
    dismissHttpError: (status: number) =>
      `Could not dismiss operation (HTTP ${status}).`,
    abandonHttpError: (status: number) =>
      `Could not abandon unfinished republications (HTTP ${status}).`,
    loadHttpError: (status: number) =>
      `Could not load operations (HTTP ${status}).`,
  },
  ru: {
    ...operationsScreenCopy.ru,
    retryHttpError: (status: number) =>
      `Не удалось повторить операцию (HTTP ${status}).`,
    dismissHttpError: (status: number) =>
      `Не удалось скрыть операцию (HTTP ${status}).`,
    abandonHttpError: (status: number) =>
      `Не удалось прервать незавершённые перепубликации (HTTP ${status}).`,
    loadHttpError: (status: number) =>
      `Не удалось загрузить операции (HTTP ${status}).`,
  },
} as const;
