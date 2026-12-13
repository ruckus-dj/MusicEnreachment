import type { DeliveryFailure } from "./deliveryDiagnostic";

/** A committed removal can resolve before the host's background refresh. */
export type OperationsCommand = () =>
  | void
  | "removed"
  | Promise<void>
  | Promise<"removed" | undefined>;

export type OperationCommandKind = "retry" | "dismiss" | "abandon";

export type OperationsRowAction =
  | {
      kind: Exclude<OperationCommandKind, "abandon">;
      onPress: OperationsCommand;
      destructive?: boolean;
    }
  | {
      kind: "abandon";
      readPreview: () =>
        | OperationsAbandonPreview
        | undefined
        | Promise<OperationsAbandonPreview | undefined>;
    }
  | { kind: "reviewRemoval"; href: string };

export type OperationsAbandonResult =
  | { kind: "removed" | "stale" }
  | { kind: "error"; failure: OperationsFailure };

/** Accepted facts and a command bound to the exact reviewed revision. */
export interface OperationsAbandonPreview {
  positions: MatchingRecheckAbandonPosition[];
  confirm: () => OperationsAbandonResult | Promise<OperationsAbandonResult>;
}

export interface OperationsPendingAction {
  rowId: string;
  action: OperationCommandKind;
}

export type OperationsDisplayState =
  | "failed"
  | "running"
  | "queued"
  | "waiting_retry"
  | "waiting_dependency"
  | "unconfirmed"
  | "succeeded";

export interface OperationAttemptMetadata {
  operationAttempt?: number;
  riverAttempt?: number;
  mandatoryArtistSearch?: { reservedAttempts: number; maxAttempts: number };
}

export interface ProviderFailureDiagnostic
  extends OperationAttemptMetadata,
    DeliveryFailure {
  operationId: string;
  riverJobId?: string;
}

export interface OperationsScreenRow
  extends OperationAttemptMetadata,
    DeliveryFailure {
  id: string;
  kind: string;
  state: string;
  displayState?: OperationsDisplayState;
  stage?: string;
  retryScheduledAt?: string | number | null;
  providerFailureDiagnostic?: ProviderFailureDiagnostic;
  targetLabel?: string;
  targetHref?: string;
  targetDetail?: string;
  tool?: { kind: "ffmpeg" | "fpcalc"; release: string };
  createdAt?: string | number | null;
  progress?: { completed: number; total?: number | null };
  /** Safe, user-facing detail from the host, never raw diagnostics. */
  safeError?: string;
  providerFailure?: string;
  actions?: OperationsRowAction[];
}

export interface OperationsFailure {
  /** Safe, user-facing detail, if available. */
  safeDetail?: string;
  httpStatus?: number;
}

export type OperationsReadStatus =
  | { kind: "ready" | "loading" }
  | ({ kind: "error" } & OperationsFailure);

export type OperationsActionFailure = OperationsPendingAction &
  OperationsFailure;

export type OperationsNotice =
  | { kind: "dismissed" | "abandoned" | "retried" }
  | { kind: "detail"; text: string };

import type { MatchingRecheckAbandonPosition } from "./MatchingRecheckAbandonDialog";
