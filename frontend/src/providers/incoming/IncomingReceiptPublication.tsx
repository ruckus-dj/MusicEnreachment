import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useRef, useState } from "react";
import { useOperationFollower } from "../../api/client/useOperationFollower";
import {
  type AggregateDisposition,
  type AggregatePositionDiagnostic,
  type AggregatePositionStatus,
  type AggregatePositionView,
  aggregateDispositions,
} from "../../ui/features/library/AggregatePublicationPreviewView";
import { firstPublicationPreviewMessages } from "../../ui/features/library/firstPublicationPreviewMessages";
import type { PublicationPreviewDetailsState } from "../../ui/features/library/PublicationPreviewDetailsView";
import type { MatchingReceiptPublicationIssue } from "../../ui/features/matching/MatchingReceiptPublicationOutcomeView";
import type {
  MatchingReceiptPublicationModel,
  MatchingReceiptPublicationRequest,
  MatchingReceiptPublicationSource,
} from "../../ui/features/matching/MatchingReceiptPublicationOutlet";
import {
  type PublicationMatchingReceipt,
  type PublicationPreviewController,
  type PublicationPreviewIdentity,
  type PublicationPreviewState,
  type SubmitMatchingReceiptPublication,
  useFirstPublicationPreviewModel,
} from "../library/FirstPublicationPreview";
import { bindIncomingHook } from "./bindIncomingHook";
import {
  type ReceiptPublicationAdmission,
  receiptAdmissionKey,
  receiptPublicationAdmission,
  recordReceiptPublicationReadFailure,
  recordReceiptPublicationSnapshot,
  refreshReceiptPublication,
  submitReceiptPublication,
  useReceiptPublicationAdmissions,
} from "./receiptPublicationAdmissions";

/** One exact linked file of a saved matching position. */
export type IncomingReceiptPublicationSource = {
  /** Track-source identity; the same value as the confirmation receipt. */
  id: string;
  label: string;
  receipt: PublicationMatchingReceipt;
};

/** One saved matching position with the exact files linked to it. */
export type IncomingReceiptPublicationPosition = {
  id: string;
  label: string;
  sources: readonly IncomingReceiptPublicationSource[];
};

type IncomingReceiptPublicationProps = {
  locale: "en" | "ru";
  releaseId: string;
  positions: readonly IncomingReceiptPublicationPosition[];
};

/**
 * An unresolved multi-file position shows the aggregate inspector before its
 * receipt-scoped preview exists. The portable details view owns the empty
 * state; the row and the file choice describe what is missing.
 */
const emptyPreviewDetails: PublicationPreviewDetailsState = {
  error: "",
  loading: false,
  admittedOperationID: "",
  admissionUncertain: false,
  inspection: {
    workflow: "matching_receipt",
    sourceCandidates: [],
    selectedChoice: null,
    needsExplicitChoice: false,
    sourceChoiceDisabled: false,
  },
};

function selectedSource(
  position: IncomingReceiptPublicationPosition,
  sourceIds: MatchingReceiptPublicationRequest["sourceIds"],
) {
  return position.sources.find(
    (source) => source.id === sourceIds[position.id],
  );
}

function matchingReceiptKey(receipt: PublicationMatchingReceipt | undefined) {
  return receipt
    ? `${receipt.kind}:${receipt.requestId}:${receipt.trackSourceId}:${receipt.mediaVariantId}`
    : "";
}

function sameReceipt(
  left: PublicationMatchingReceipt | undefined,
  right: PublicationMatchingReceipt | undefined,
) {
  return (
    matchingReceiptKey(left) !== "" &&
    matchingReceiptKey(left) === matchingReceiptKey(right)
  );
}

/**
 * A state can belong to the previous source choice while the next prepare is
 * in flight. Only a receipt recorded by the controller for the selected file
 * may contribute rows or a confirmation identity.
 */
function stateIsReceipt(
  state: PublicationPreviewState | undefined,
  receipt: PublicationMatchingReceipt | undefined,
) {
  return Boolean(state && receipt && sameReceipt(state.receipt, receipt));
}

function stateReady(state: PublicationPreviewState) {
  return (
    state.canConfirm &&
    Boolean(state.identity) &&
    !state.loading &&
    !state.confirming &&
    !state.admittedOperationID &&
    !state.admissionUncertain &&
    !state.inspection.sourceChoiceDisabled
  );
}

type ReceiptAdmission = {
  controller: PublicationPreviewController;
  identity: PublicationPreviewIdentity;
  position: IncomingReceiptPublicationPosition;
  receipt: PublicationMatchingReceipt;
};

/**
 * Capture only included, receipt-current CREATE/UPDATE positions. Unchanged
 * positions are never confirmed, and a stale state whose receipt differs from
 * the chosen file is never sent.
 */
function readyAdmissions(
  positions: readonly IncomingReceiptPublicationPosition[],
  included: ReadonlySet<string>,
  controllers: ReadonlyMap<string, PublicationPreviewController>,
  states: Readonly<Record<string, PublicationPreviewState>>,
  sourceIds: MatchingReceiptPublicationRequest["sourceIds"],
): ReceiptAdmission[] {
  const admissions: ReceiptAdmission[] = [];
  for (const position of positions) {
    if (!included.has(position.id)) continue;
    const controller = controllers.get(position.id);
    const source = selectedSource(position, sourceIds);
    const state = states[position.id];
    if (!controller || !source || !state) continue;
    if (!stateIsReceipt(state, source.receipt) || !stateReady(state)) continue;
    if (state.receiptAction !== "create" && state.receiptAction !== "update")
      continue;
    const identity = state.identity;
    if (
      !identity ||
      identity.workflow !== "matching_receipt" ||
      identity.mode !== "ordinary" ||
      !sameReceipt(identity.receipt, source.receipt)
    )
      continue;
    admissions.push({
      controller,
      identity,
      position,
      receipt: source.receipt,
    });
  }
  return admissions;
}

function rowDiagnostic(
  included: boolean,
  controller: PublicationPreviewController | undefined,
  source: IncomingReceiptPublicationSource | undefined,
  state: PublicationPreviewState | undefined,
  current: boolean,
  noSource: string,
): AggregatePositionDiagnostic | undefined {
  if (!included) return undefined;
  if (!controller) return { kind: "no-controller" };
  if (!source) return { kind: "text", text: noSource };
  if (!current) return undefined;
  const text = state?.error || state?.blockers[0];
  return text ? { kind: "text", text } : undefined;
}

function rowStatus(
  included: boolean,
  controller: PublicationPreviewController | undefined,
  source: IncomingReceiptPublicationSource | undefined,
  state: PublicationPreviewState | undefined,
  current: boolean,
): { status: AggregatePositionStatus; counted: AggregateDisposition } {
  if (!included)
    return {
      status: { kind: "disposition", disposition: "skipped" },
      counted: "skipped",
    };
  if (!controller || !source)
    return {
      status: { kind: "disposition", disposition: "blocked" },
      counted: "blocked",
    };
  if (current && state?.loading)
    return { status: { kind: "loading" }, counted: "blocked" };
  if (current && state?.admittedOperationID)
    return { status: { kind: "queued" }, counted: "blocked" };
  if (
    current &&
    state?.blockers.some((blocker) =>
      blocker.startsWith("desired tags are incomplete:"),
    )
  )
    return {
      status: { kind: "disposition", disposition: "unprocessable" },
      counted: "unprocessable",
    };
  if (current && (state?.error || state?.admissionUncertain))
    return {
      status: { kind: "disposition", disposition: "blocked" },
      counted: "blocked",
    };
  if (!current || !state?.inspection.preview)
    return { status: { kind: "not-prepared" }, counted: "blocked" };
  if (state.receiptAction === "unchanged")
    return {
      status: { kind: "disposition", disposition: "unchanged" },
      counted: "unchanged",
    };
  if (stateReady(state) && state.receiptAction === "create")
    return {
      status: { kind: "disposition", disposition: "create" },
      counted: "create",
    };
  if (stateReady(state) && state.receiptAction === "update")
    return {
      status: { kind: "disposition", disposition: "update" },
      counted: "update",
    };
  return {
    status: { kind: "disposition", disposition: "blocked" },
    counted: "blocked",
  };
}

/**
 * One receipt-scoped publication controller. It stays mounted while the file
 * choice changes, so an admitted or uncertain request is never discarded by a
 * choice-driven remount.
 */
function useReceiptPositionPreview({
  releaseId,
  position,
  receipt,
  onController,
  onStateChange,
  onSubmitReceipt,
  onRefresh,
}: {
  releaseId: string;
  position: IncomingReceiptPublicationPosition;
  receipt: PublicationMatchingReceipt | undefined;
  onController: (controller: PublicationPreviewController | null) => void;
  onStateChange: (state: PublicationPreviewState) => void;
  onSubmitReceipt: SubmitMatchingReceiptPublication;
  onRefresh: () => void;
}) {
  const [controller, setController] =
    useState<PublicationPreviewController | null>(null);
  const receiptRef = useRef(receipt);
  receiptRef.current = receipt;
  const handleController = useCallback(
    (next: PublicationPreviewController | null) => {
      setController(next);
      onController(next);
    },
    [onController],
  );
  const receiptKey = matchingReceiptKey(receipt);

  // Preview the exact selected file as soon as this position's controller is
  // available and whenever the choice or release changes.
  useEffect(() => {
    const nextReceipt = receiptRef.current;
    if (!releaseId || !controller || !nextReceipt) return;
    // Ignore an effect left over from an older render than the current choice.
    if (matchingReceiptKey(nextReceipt) !== receiptKey) return;
    controller.prepare({
      workflow: "matching_receipt",
      mode: "ordinary",
      receipt: nextReceipt,
    });
  }, [controller, receiptKey, releaseId]);

  useFirstPublicationPreviewModel({
    releaseId,
    positionId: position.id,
    aggregateManaged: true,
    onAdmitted: ignoreAdmission,
    onSubmitReceipt,
    onRefresh,
    onController: handleController,
    onStateChange,
  });
}

const ignoreAdmission = () => {};

type ReceiptPublicationBatch = {
  sequence: number;
  rows: readonly {
    key: string;
    positionId: string;
    label: string;
    receipt: PublicationMatchingReceipt;
    declined?: { kind: "stale" | "preparing"; detail?: string };
  }[];
};

function completedBatch(
  batch: ReceiptPublicationBatch | null,
  attempts: Readonly<Record<string, ReceiptPublicationAdmission>>,
) {
  if (!batch) return undefined;
  let published = 0;
  const failures: { id: string; label: string; detail?: string }[] = [];
  const issues: MatchingReceiptPublicationIssue[] = [];
  for (const row of batch.rows) {
    const label = { id: row.positionId, label: row.label };
    if (row.declined) {
      issues.push({ ...label, ...row.declined });
      continue;
    }
    const attempt = attempts[row.key];
    if (attempt?.kind === "uncertain") {
      issues.push({ ...label, kind: "uncertain" });
      continue;
    }
    if (attempt?.kind !== "admitted") return undefined;
    const snapshot = attempt.snapshot;
    if (snapshot.state === "succeeded") published += 1;
    else if (snapshot.state === "failed")
      failures.push({
        ...label,
        detail: snapshot.safe_error,
      });
    else return undefined;
  }
  return { attempted: batch.rows.length, published, failures, issues };
}

function operationPending(state: string) {
  return state === "queued" || state === "running";
}

type ReceiptRefresh = () => Promise<void>;

function useReceiptPublicationFollower({
  admissionKey,
  attempt,
  registerRefresh,
}: {
  admissionKey: string;
  attempt: Extract<ReceiptPublicationAdmission, { kind: "admitted" }>;
  registerRefresh: (key: string, refresh: ReceiptRefresh) => () => void;
}) {
  const queryClient = useQueryClient();
  const enabled = operationPending(attempt.snapshot.state);
  const { refresh } = useOperationFollower(attempt.operationId, {
    enabled,
    initialSnapshot: attempt.snapshot,
    onSnapshot: (snapshot) =>
      recordReceiptPublicationSnapshot(queryClient, admissionKey, snapshot),
    onSnapshotRead: (snapshot, _source, accepted) => {
      if (!accepted && attempt.readFailed)
        recordReceiptPublicationSnapshot(queryClient, admissionKey, snapshot);
    },
    onError: () =>
      recordReceiptPublicationReadFailure(
        queryClient,
        admissionKey,
        attempt.operationId,
      ),
    refreshOnStreamError: true,
  });
  useEffect(() => {
    if (enabled) return registerRefresh(admissionKey, refresh);
  }, [admissionKey, enabled, refresh, registerRefresh]);
}

export function incomingReceiptPublicationSource(
  props: IncomingReceiptPublicationProps,
): MatchingReceiptPublicationSource {
  const receipt = props.positions.find(
    (position) => position.sources.length > 0,
  )?.sources[0]?.receipt;
  return {
    key: `${receipt?.kind}:${receipt?.requestId}:${props.releaseId}`,
    positions: props.positions,
    useData(request) {
      return useIncomingReceiptPublication(props, request);
    },
  };
}

function useIncomingReceiptPublication(
  { locale, releaseId, positions }: IncomingReceiptPublicationProps,
  { included, sourceIds }: MatchingReceiptPublicationRequest,
): MatchingReceiptPublicationModel {
  const queryClient = useQueryClient();
  const attemptStates = useReceiptPublicationAdmissions();
  const receipt = positions.find((position) => position.sources.length > 0)
    ?.sources[0]?.receipt;
  const batchKey = [
    "incoming-receipt-publication-batch",
    receipt?.kind,
    receipt?.requestId,
    releaseId,
  ] as const;
  const batch = useQuery<ReceiptPublicationBatch | null>({
    queryKey: batchKey,
    queryFn: () => null,
    initialData: null,
    enabled: false,
    gcTime: Number.POSITIVE_INFINITY,
  }).data;
  const [controllers, setControllers] = useState<
    ReadonlyMap<string, PublicationPreviewController>
  >(() => new Map());
  const [states, setStates] = useState<
    Readonly<Record<string, PublicationPreviewState>>
  >({});
  const operationRefreshes = useRef(new Map<string, ReceiptRefresh>());
  const registerRefresh = useCallback(
    (key: string, refresh: ReceiptRefresh) => {
      operationRefreshes.current.set(key, refresh);
      return () => {
        if (operationRefreshes.current.get(key) === refresh)
          operationRefreshes.current.delete(key);
      };
    },
    [],
  );
  const callbackCache = useRef(
    new Map<
      string,
      {
        onController: (controller: PublicationPreviewController | null) => void;
        onStateChange: (state: PublicationPreviewState) => void;
      }
    >(),
  );

  const copy = firstPublicationPreviewMessages[locale];
  const keys = new Map(
    positions.flatMap((position) => {
      const receipt = position.sources[0]?.receipt;
      return receipt
        ? [
            [
              position.id,
              receiptAdmissionKey(releaseId, position.id, receipt),
            ] as const,
          ]
        : [];
    }),
  );
  const admissionFor = (id: string) => attemptStates[keys.get(id) ?? ""];
  const frozenReceipts = new Map(
    batch?.rows.map(({ key, receipt }) => [key, receipt]),
  );
  const submittingBatch = batch?.rows.some(
    (row) => attemptStates[row.key]?.kind === "pending",
  );

  function callbacksFor(positionID: string) {
    let callbacks = callbackCache.current.get(positionID);
    if (!callbacks) {
      callbacks = {
        onController: (controller) => {
          setControllers((current) => {
            const existing = current.get(positionID);
            if (controller ? existing === controller : !existing)
              return current;
            const next = new Map(current);
            if (controller) next.set(positionID, controller);
            else next.delete(positionID);
            return next;
          });
        },
        onStateChange: (state) => {
          setStates((current) =>
            current[positionID] === state
              ? current
              : { ...current, [positionID]: state },
          );
        },
      };
      callbackCache.current.set(positionID, callbacks);
    }
    return callbacks;
  }

  function preparePosition(position: IncomingReceiptPublicationPosition) {
    const controller = controllers.get(position.id);
    const source = selectedSource(position, sourceIds);
    if (!controller || !source || admissionFor(position.id)) return;
    controller.prepare({
      workflow: "matching_receipt",
      mode: "ordinary",
      receipt: source.receipt,
    });
  }

  function prepareScope() {
    for (const position of positions)
      if (included.has(position.id)) preparePosition(position);
  }

  const counts = aggregateDispositions.reduce(
    (result, disposition) => {
      result[disposition] = 0;
      return result;
    },
    {} as Record<AggregateDisposition, number>,
  );
  const positionViews: AggregatePositionView[] = positions.map((position) => {
    const isIncluded = included.has(position.id);
    const source = selectedSource(position, sourceIds);
    const controller = controllers.get(position.id);
    const state = states[position.id];
    const current = stateIsReceipt(state, source?.receipt);
    const attempt = admissionFor(position.id);
    if (attempt && isIncluded) {
      const operationState =
        attempt.kind === "admitted" ? attempt.snapshot.state : undefined;
      const status: AggregatePositionStatus =
        attempt.kind === "admitted" &&
        (!operationState || operationState === "queued")
          ? { kind: "queued" }
          : operationState
            ? { kind: "operation", state: operationState }
            : {
                kind: "operation",
                label:
                  attempt.kind === "pending"
                    ? copy.admissionPending
                    : copy.receiptAdmissionUncertain,
              };
      return { id: position.id, label: position.label, status };
    }
    const { status, counted } = rowStatus(
      isIncluded,
      controller,
      source,
      state,
      current,
    );
    counts[counted] += 1;
    return {
      id: position.id,
      label: position.label,
      status,
      diagnostic: rowDiagnostic(
        isIncluded,
        controller,
        source,
        state,
        current,
        copy.noSource,
      ),
    };
  });
  const preparing = positions.some((position) => {
    if (!included.has(position.id)) return false;
    const source = selectedSource(position, sourceIds);
    const state = states[position.id];
    return Boolean(
      source && stateIsReceipt(state, source.receipt) && state?.loading,
    );
  });
  const canPrepare =
    !preparing &&
    positions.some(
      (position) =>
        included.has(position.id) &&
        controllers.has(position.id) &&
        !admissionFor(position.id) &&
        !states[position.id]?.inspection.sourceChoiceDisabled &&
        Boolean(selectedSource(position, sourceIds)),
    );
  // Capture the exact identities rendered as ready; a click must not re-derive
  // them after the controller has already started or lost a preview.
  const admissions = readyAdmissions(
    positions,
    new Set([...included].filter((id) => !admissionFor(id))),
    controllers,
    states,
    sourceIds,
  );

  function inspectPosition(
    positionId: string,
  ): ReturnType<MatchingReceiptPublicationModel["inspectPosition"]> {
    const selectedPosition = positions.find(({ id }) => id === positionId);
    if (!selectedPosition) return { kind: "empty" };
    const selectedController = controllers.get(positionId);
    if (!selectedController) return { kind: "not-prepared" };
    const selectedState = states[positionId];
    const chosenSource = selectedSource(selectedPosition, sourceIds);
    const selectedCurrent = stateIsReceipt(
      selectedState,
      chosenSource?.receipt,
    );
    const selectedAdmission = admissionFor(positionId);
    const details =
      selectedCurrent && selectedState ? selectedState : emptyPreviewDetails;
    return {
      kind: "publication",
      details: selectedAdmission
        ? {
            ...details,
            error:
              selectedAdmission.kind !== "admitted"
                ? ""
                : selectedAdmission.readFailed
                  ? copy.refreshFailed
                  : (selectedAdmission.snapshot.safe_error ?? ""),
            admissionUncertain: selectedAdmission.kind === "uncertain",
            admissionUncertainStatus: copy.receiptAdmissionUncertain,
            admittedOperationID:
              selectedAdmission.kind === "admitted"
                ? selectedAdmission.operationId
                : "",
            loading: false,
            inspection: { ...details.inspection, sourceChoiceDisabled: true },
          }
        : details,
      operationState:
        selectedAdmission?.kind === "admitted" &&
        selectedAdmission.snapshot.state !== "queued"
          ? selectedAdmission.snapshot.state
          : undefined,
      onSourceChoice: (choice) => {
        if (selectedCurrent && !selectedAdmission)
          selectedController.selectSource(choice);
      },
      onRefresh:
        selectedAdmission?.kind === "admitted"
          ? () => {
              const key = keys.get(selectedPosition.id);
              if (!key) return;
              // Use the follower's sequenced reader while it is attached.
              if (operationPending(selectedAdmission.snapshot.state)) {
                void operationRefreshes.current.get(key)?.();
              } else {
                void refreshReceiptPublication(
                  queryClient,
                  key,
                  selectedAdmission.operationId,
                );
              }
            }
          : selectedAdmission
            ? undefined
            : () => preparePosition(selectedPosition),
    };
  }

  function confirm() {
    if (submittingBatch) return;
    const upcoming = admissions.filter(
      ({ position, receipt }) =>
        !receiptPublicationAdmission(
          queryClient,
          receiptAdmissionKey(releaseId, position.id, receipt),
        ),
    );
    if (!upcoming.length) return;
    // Freeze the requested positions before the controllers begin any writes.
    queryClient.setQueryData<ReceiptPublicationBatch | null>(
      batchKey,
      (previous) => {
        const rows = new Map(previous?.rows.map((row) => [row.key, row]));
        for (const { position, receipt } of upcoming) {
          const key = receiptAdmissionKey(releaseId, position.id, receipt);
          rows.set(key, {
            key,
            positionId: position.id,
            label: position.label,
            receipt,
          });
        }
        return {
          sequence: (previous?.sequence ?? 0) + 1,
          rows: [...rows.values()],
        };
      },
    );
    for (const { controller, identity } of upcoming)
      controller.confirm(identity);
  }

  function submit(positionId: string): SubmitMatchingReceiptPublication {
    return async (receipt, body) => {
      const previous = queryClient.getQueryData<ReceiptPublicationBatch | null>(
        batchKey,
      );
      const response = await submitReceiptPublication(
        queryClient,
        releaseId,
        positionId,
        receipt,
        body,
      );
      // Rejected or preparation-only plans did not enter the publication queue.
      // Record the result only against the exact batch that submitted the row.
      const declined =
        response?.status === 409
          ? { kind: "stale" as const, detail: response.data.detail }
          : response?.status === 202 && response.data.preparation
            ? {
                kind: ["ready", "succeeded"].includes(
                  response.data.preparation.state,
                )
                  ? ("stale" as const)
                  : ("preparing" as const),
              }
            : undefined;
      if (declined && previous) {
        queryClient.setQueryData<ReceiptPublicationBatch | null>(
          batchKey,
          (active) =>
            active?.sequence === previous.sequence
              ? {
                  ...active,
                  rows: active.rows.map((row) =>
                    row.positionId === positionId &&
                    sameReceipt(row.receipt, receipt)
                      ? { ...row, declined }
                      : row,
                  ),
                }
              : active,
        );
      }
      return response;
    };
  }

  const outcome = completedBatch(batch ?? null, attemptStates);
  return {
    counts,
    positions: positionViews,
    locks: Object.fromEntries(
      positions.map(({ id, sources }) => {
        const state = states[id];
        const locked = Boolean(admissionFor(id));
        const key = keys.get(id);
        const frozen = locked && key ? frozenReceipts.get(key) : undefined;
        return [
          id,
          {
            inclusion:
              locked ||
              Boolean(
                state?.confirming ||
                  state?.admittedOperationID ||
                  state?.admissionUncertain,
              ),
            source: locked || Boolean(state?.inspection.sourceChoiceDisabled),
            sourceId: frozen
              ? sources.find((source) => sameReceipt(source.receipt, frozen))
                  ?.id
              : undefined,
          },
        ];
      }),
    ),
    canPrepare,
    canConfirm: admissions.length > 0 && !submittingBatch,
    preparing,
    inspectPosition,
    outcome: outcome ?? null,
    onPrepare: prepareScope,
    onConfirm: confirm,
    observers: [
      ...positions.map((position) => {
        const callbacks = callbacksFor(position.id);
        const receipt = admissionFor(position.id)
          ? undefined
          : selectedSource(position, sourceIds)?.receipt;
        return {
          key: `preview:${position.id}`,
          useObserver: bindIncomingHook(useReceiptPositionPreview, {
            releaseId,
            position,
            receipt,
            ...callbacks,
            onSubmitReceipt: submit(position.id),
            onRefresh: () => preparePosition(position),
          }),
        };
      }),
      ...[...keys.values()].flatMap((key) => {
        const attempt = attemptStates[key];
        if (attempt?.kind !== "admitted") return [];
        return [
          {
            key: `operation:${key}:${attempt.operationId}`,
            useObserver: bindIncomingHook(useReceiptPublicationFollower, {
              admissionKey: key,
              attempt,
              registerRefresh,
            }),
          },
        ];
      }),
    ],
  };
}
