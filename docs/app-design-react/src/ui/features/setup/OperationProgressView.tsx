import { useRef } from "react";
import { AppButton } from "../../components/AppButton";
import {
  operationStageLabel,
  operationTargetFallback,
} from "../operations/operationsRowPresentation";
import { SetupFeedbackView } from "./SetupFeedbackView";
import type { SetupToolKind } from "./SetupToolCardsView";
import {
  type SetupFeedback,
  setupFeedbackText,
  setupMessages,
} from "./setupMessages";
import {
  type SetupAlertFocusKey,
  useSetupAlertFocus,
} from "./useSetupAlertFocus";

type OperationProgressLocale = "en" | "ru";

const messages = {
  en: {
    download: "Tool download",
    loadingStatus: " — loading status…",
    retryStatus: "Retry status read",
    loadingOperationStatus: "Loading operation status…",
    retryDownload: "Retry download",
    retryToolList: "Retry tool list refresh",
    loadingTools: "Loading tools…",
    retryingDownload: "Retrying download…",
  },
  ru: {
    download: "Загрузка инструмента",
    loadingStatus: " — загрузка состояния…",
    retryStatus: "Повторить загрузку состояния",
    loadingOperationStatus: "Загрузка состояния операции…",
    retryDownload: "Повторить загрузку",
    retryToolList: "Повторить загрузку списка инструментов",
    loadingTools: "Загрузка инструментов…",
    retryingDownload: "Повторная загрузка…",
  },
} as const;

/**
 * Progress bar for a running tool operation. A determinate bar is used only
 * while the snapshot reports a truthful total; every other running stage uses
 * an indeterminate bar so the UI never implies measured progress.
 */
type OperationProgressBar =
  | {
      kind: "determinate";
      /** Accessible name, already localized. */
      label: string;
      /** Completed amount, in the same unit as max. */
      value: number;
      /** Known total for the active stage. */
      max: number;
      /** Visible percentage, already localized. */
      text: string;
    }
  | {
      kind: "indeterminate";
      /** Accessible name, already localized. */
      label: string;
    };

/** Controller-formatted operation line; the view owns the separator layout. */
type OperationProgressStatus = {
  /** Target or settled outcome; already localized. */
  text: string;
  /** Current stage label, omitted when the snapshot has no stage. */
  stage?: string;
  /** Stage progress, omitted outside a running operation. */
  progress?: OperationProgressBar;
  /** Non-blocking snapshot diagnostic; never the terminal failure. */
  warning?: string;
};

type ToolOperationTarget = {
  kind: string;
  tool?: { kind: SetupToolKind; release: string };
};

type ToolOperationSnapshot = ToolOperationTarget & {
  state: string;
  stage: string;
  bytesCompleted: number;
  bytesTotal?: number;
  safeError?: string;
};

function installTarget(
  { kind, tool }: ToolOperationTarget,
  locale: OperationProgressLocale,
) {
  return tool
    ? `${setupMessages[locale][tool.kind]} ${tool.release}`
    : operationTargetFallback(kind, locale);
}

export function completedInstallText(
  target: ToolOperationTarget,
  locale: OperationProgressLocale,
) {
  return `${installTarget(target, locale)} — ${setupMessages[locale].downloadInstalled}`;
}

function installStatus(
  snapshot: ToolOperationSnapshot,
  locale: OperationProgressLocale,
): OperationProgressStatus {
  const { state, stage, bytesTotal, bytesCompleted, safeError } = snapshot;
  const text =
    state === "succeeded"
      ? completedInstallText(snapshot, locale)
      : installTarget(snapshot, locale);
  const stageLabel = operationStageLabel(
    state === "queued"
      ? "waiting"
      : state === "failed"
        ? "failed"
        : state === "running"
          ? stage
          : "",
    locale,
  );
  let progress: OperationProgressBar | undefined;
  if (state === "running") {
    const label = `${text} — ${stageLabel ?? (locale === "ru" ? "Ход выполнения" : "Progress")}`;
    if (
      (stage === "download" || stage === "retry:download") &&
      bytesTotal != null &&
      bytesTotal > 0
    ) {
      const value = Math.max(0, Math.min(bytesCompleted, bytesTotal));
      progress = {
        kind: "determinate",
        label,
        value,
        max: bytesTotal,
        text: new Intl.NumberFormat(locale, {
          style: "percent",
          maximumFractionDigits: 0,
        }).format(Math.floor((value / bytesTotal) * 100) / 100),
      };
    } else {
      progress = { kind: "indeterminate", label };
    }
  }
  return {
    text,
    stage: stageLabel,
    progress,
    warning: state !== "failed" ? safeError || undefined : undefined,
  };
}

export type OperationProgressViewProps = {
  locale: OperationProgressLocale;
  snapshot?: ToolOperationSnapshot;
  /** Omit until the first snapshot arrives; the view then shows loading copy. */
  status?: OperationProgressStatus;
  /** Terminal failure text that ends the download. */
  failure?: string;
  /** Snapshot read failure; offers reading the operation state again. */
  statusRead?: {
    message: string | SetupFeedback;
    focusKey?: SetupAlertFocusKey;
    pending: boolean;
    onRetry: () => void;
  };
  /** Tool inventory refresh failure after a successful download. */
  toolsRefresh?: {
    message: string | SetupFeedback;
    focusKey?: SetupAlertFocusKey;
    pending: boolean;
    onRetry: () => void;
  };
  /** Retry controls; the controller disables them while it is busy. */
  retryDownload?: { disabled: boolean; onPress: () => void };
  retryToolList?: { disabled: boolean; onPress: () => void };
  /** In-flight step; the controller owns which retry is running. */
  pending?: "status" | "download" | "tools";
};

const cardClass = "wrap-anywhere bg-[var(--accent-soft)] p-2 my-2";

function statusText(
  status: OperationProgressStatus | undefined,
  copy: (typeof messages)[OperationProgressLocale],
) {
  if (!status) return `${copy.download}${copy.loadingStatus}`;
  return [
    status.text,
    status.stage,
    status.progress?.kind === "determinate" ? status.progress.text : undefined,
    status.warning,
  ]
    .filter(Boolean)
    .join(" · ");
}

/**
 * One managed-tool operation card. The controller owns the follower and
 * retries; the view renders and focuses feedback in the established order.
 */
export function OperationProgressView({
  locale,
  snapshot,
  status,
  failure,
  statusRead,
  toolsRefresh,
  retryDownload,
  retryToolList,
  pending,
}: OperationProgressViewProps) {
  const copy = messages[locale];
  const feedbackText = (message?: string | SetupFeedback) =>
    typeof message === "string" || !message
      ? message
      : setupFeedbackText(message, locale);
  if (snapshot) {
    status = installStatus(snapshot, locale);
    failure = snapshot.state === "failed" ? snapshot.safeError : undefined;
  }
  const statusAlert = useRef<HTMLParagraphElement>(null);
  const toolsAlert = useRef<HTMLParagraphElement>(null);
  useSetupAlertFocus(statusAlert, statusRead?.focusKey);
  useSetupAlertFocus(toolsAlert, toolsRefresh?.focusKey);
  return (
    <div className={cardClass}>
      <p role="status">{statusText(status, copy)}</p>
      {status?.progress && (
        <progress
          className="mt-1 block w-full"
          aria-label={status.progress.label}
          {...(status.progress.kind === "determinate"
            ? { max: status.progress.max, value: status.progress.value }
            : {})}
        />
      )}
      <SetupFeedbackView error={failure} />
      {statusRead && (
        <AppButton isDisabled={statusRead.pending} onPress={statusRead.onRetry}>
          {copy.retryStatus}
        </AppButton>
      )}
      <SetupFeedbackView
        pending={pending === "status" ? copy.loadingOperationStatus : null}
      />
      {retryDownload && (
        <AppButton
          isDisabled={retryDownload.disabled}
          onPress={retryDownload.onPress}
        >
          {copy.retryDownload}
        </AppButton>
      )}
      {retryToolList && (
        <AppButton
          isDisabled={retryToolList.disabled}
          onPress={retryToolList.onPress}
        >
          {copy.retryToolList}
        </AppButton>
      )}
      <SetupFeedbackView
        pending={
          pending === "tools"
            ? copy.loadingTools
            : pending === "download"
              ? copy.retryingDownload
              : null
        }
      />
      <SetupFeedbackView
        error={feedbackText(toolsRefresh?.message)}
        errorRef={toolsAlert}
      />
      <SetupFeedbackView
        error={feedbackText(statusRead?.message)}
        errorRef={statusAlert}
      />
    </div>
  );
}
