import type { OperationsScreenRow } from "../../../ui/features/operations/operationsScreenModel";

// Controlled scenarios from plan18-reproductions.md, not diagnoses of live failures.
export const publicationPermissionFailure = {
  deliveryReason: "permission_denied",
  deliveryDiagnostic: {
    action: "create_writer_marker",
    stage: "preparing_file",
    role: "writer_marker",
    impact: "failed",
    nextStep: "check_permissions",
    osCode: 13,
    referenceId: "d1_124f6ad549cb1a87488ebcfae58b7030",
    cleanup: { reason: "database_contention", sqlState: "55P03" },
  },
} satisfies Partial<OperationsScreenRow>;

export const mandatoryArtistSearchRetry = {
  id: "064329d2-e593-4aea-adf7-b562b2b9676d",
  targetLabel: "Kultur Shock (USA)",
  kind: "provider_artist_search",
  createdAt: Date.parse("2026-11-30T19:42:00Z"),
  displayState: "waiting_retry",
  retryScheduledAt: "2026-11-30T19:44:00Z",
  operationAttempt: 1,
  riverAttempt: 2,
  mandatoryArtistSearch: { reservedAttempts: 1, maxAttempts: 3 },
  deliveryReason: "http_deadline",
  deliveryDiagnostic: {
    action: "provider_request",
    stage: "http_request",
    role: "provider_response",
    referenceId: "d1_524b6ad549cb1a87488ebcfae58b7030",
  },
} satisfies Omit<OperationsScreenRow, "state">;
