import type { DeliveryDiagnostic, DeliveryFailure } from "./deliveryDiagnostic";

/**
 * Host-neutral snapshot of background pipeline capacity, shared subprocess
 * use and scan runs.
 *
 * The API uses snake_case transport fields; hosts map them to these camelCase
 * domain fields before binding the Operations screen. Pool names, operation
 * kinds, stage names and identifiers remain contract values: the view
 * shows only supported queues and translates known operation kinds.
 */

export type OperationsPipelineStatus = "loading" | "ready" | "error";

const providerStates = [
  "reading_cache",
  "waiting_http_slot",
  "waiting_rate_limit",
  "http_request",
  "processing_response",
  "saving_result",
  "deferred_retry",
] as const;

export type OperationsPipelineProviderState = (typeof providerStates)[number];

export function parseOperationsPipelineProviderState(
  value: string | undefined,
): OperationsPipelineProviderState | undefined {
  return providerStates.find((state) => state === value);
}

export interface OperationsPipelineRunningOperation {
  /** Operation or job kind reported by the pipeline snapshot. */
  kind: string;
  /** Present when the running operation is identifiable to the operator. */
  operationId?: string;
  /** Present only when the current step of the provider delivery is known. */
  providerState?: OperationsPipelineProviderState;
  executionStage?: string;
}

export interface OperationsPipelineDetachedDelivery {
  id: number;
  kind: string;
  /** Confirmed worker delivery count, not the legacy attempt estimate. */
  riverAttempt?: number;
  deliveryReason: string;
  deliveryHTTPStatus?: number;
  deliveryDiagnostic?: DeliveryDiagnostic;
  /** Committed retry schedule or terminal time, depending on its list. */
  at: string;
}

export interface OperationsPipelinePool {
  /** Queue name from the API, for example `source-scan`. */
  name: string;
  busy: number;
  limit: number;
  /** Tasks currently available to start. */
  ready: number;
  running: OperationsPipelineRunningOperation[];
}

export interface OperationsPipelineSubprocesses {
  busy: number;
  limit: number;
}

export interface OperationsPipelineStageWorkload {
  active: number;
  ready: number;
  waitingDependency: number;
  delayed: number;
  blocked: number;
  failed: number;
  /** Some workload is unclassified; zero buckets are not confirmed empty. */
  partial?: boolean;
}

export type OperationsPipelineStageWorkloadBucket = Exclude<
  keyof OperationsPipelineStageWorkload,
  "partial"
>;

/** Committed schedule and identity of the earliest known retry in a stage. */
export interface OperationsPipelineStageRetry extends DeliveryFailure {
  scheduledAt: string;
  /** Distinct affected positions, not jobs; absent when unknown. */
  positions?: number;
  partial?: boolean;
  /** Exact decimal identifier; never convert it to a number. */
  riverJobId: string;
  jobKind: string;
  operationId?: string;
  riverAttempt?: number;
}

export interface OperationsPipelineStage {
  /** Stage name from the API, for example `analysis` or `publication`. */
  name: string;
  pending: number;
  /** Recorded stage errors, not the current unresolved count. */
  errors: number;
  /** Current unresolved stage errors, absent when unknown. */
  currentErrors?: number;
  /** Recorded manual decisions, not the current unresolved count. */
  manual: number;
  /** Current manual decisions, when measured separately from the recorded outcome. */
  currentManual?: number;
  /** Current stage counts may overlap; absent when the workload is unknown. */
  workload?: OperationsPipelineStageWorkload;
  retry?: OperationsPipelineStageRetry;
  artworkFailures?: readonly OperationsPipelineArtworkFailure[];
  artworkFailuresTruncated?: boolean;
  lyricsFailureReleaseIds?: readonly string[];
  lyricsFailuresTruncated?: boolean;
  /** Historical position details, not a census of current manual decisions. */
  manualFailures?: readonly OperationsPipelineManualFailure[];
  manualFailuresTruncated?: boolean;
}

export interface OperationsPipelineManualFailure {
  reason:
    | "automatic_album_manual_source_required"
    | "automatic_album_manual_lyrics_required";
  positionId: string;
}

export interface OperationsPipelineArtworkFailure {
  reason: "automatic_album_cover_unavailable";
  releaseId: string;
}

export interface OperationsPipelineRun {
  scanId: string;
  attempt: number;
  /** User-facing source target when the API resolved one. */
  target?: string;
  /** RFC3339 time when automatic work for this attempt was confirmed complete. */
  automaticCompletedAt?: string;
  /** RFC3339 time of the last confirmed new output generation for this attempt. */
  lastOutputGeneratedAt?: string;
  stages: OperationsPipelineStage[];
}

export type AutomaticPublicationIssue = {
  id: string;
  releaseId: string;
  positionId: string;
  label?: string;
  kind: "blocked" | "cover";
  reason?: string;
  retryCover?: () => Promise<boolean>;
};

export interface OperationsPipelineSnapshot {
  status: OperationsPipelineStatus;
  pools?: readonly OperationsPipelinePool[];
  subprocesses?: OperationsPipelineSubprocesses;
  runs?: readonly OperationsPipelineRun[];
  publicationIssues?: readonly AutomaticPublicationIssue[];
  scheduledRetries?: readonly OperationsPipelineDetachedDelivery[];
  recentDeliveryFailures?: readonly OperationsPipelineDetachedDelivery[];
}
