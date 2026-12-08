import { useEffect, useRef, useState } from "react";
import {
  type AggregateDisposition,
  type AggregatePositionDiagnostic,
  type AggregatePositionView,
  aggregateDispositions,
} from "../../ui/features/library/AggregatePublicationPreviewView";
import type { ReleasePublicationPreviewModel } from "../../ui/features/library/ReleasePublicationPreviewDialog";
import type {
  PublicationPreviewController,
  PublicationPreviewIdentity,
  PublicationPreviewState,
} from "./FirstPublicationPreview";

type AggregateMode = "ordinary" | "forced";

type AggregatePosition = {
  id: string;
  label: string;
  /** The position already has a CURRENT publication. */
  current: boolean;
};

/**
 * Exact release-scoped prepared snapshot. A prepared set is reused only for
 * the same selected position IDs, mode and release authority; any of those
 * changes makes the next confirmation require a fresh prepare.
 */
type ReleasePublicationPreparedFor = {
  mode: AggregateMode;
  signature: string;
  authority: string;
  /**
   * Frozen per-position preview identity keys captured from this aggregate's
   * own prepare or in-dialog replan. Confirmation requires every live identity
   * to still match; an unrelated controller snapshot invalidates the set.
   * `null` means the identities have not settled yet.
   */
  identities: Readonly<Record<string, string>> | null;
};

/**
 * Host-owned aggregate preview state. It stays mounted while the release
 * overview is retained, so closing and reopening the selection dialog keeps
 * the mode and the prepared snapshot.
 */
type ReleasePublicationPreviewState = {
  mode: AggregateMode;
  preparedFor: ReleasePublicationPreparedFor | null;
  onModeChange: (mode: AggregateMode) => void;
  onPrepared: (preparedFor: ReleasePublicationPreparedFor) => void;
  onInvalidatePrepared: () => void;
};

/** Stable signature of one exact selected position set. */
function releasePublicationSelectionSignature(positionIDs: Iterable<string>) {
  return [...positionIDs].sort().join("\u0000");
}

const initialPreviewState = (): Omit<
  ReleasePublicationPreviewState,
  "onModeChange" | "onPrepared" | "onInvalidatePrepared"
> => ({
  mode: "ordinary",
  preparedFor: null,
});

/** One aggregate preview state per release, preserved across dialog mounts. */
export function useReleasePublicationPreviewState(
  releaseId: string,
): ReleasePublicationPreviewState {
  const [state, setState] = useState(initialPreviewState);
  const [stateReleaseID, setStateReleaseID] = useState(releaseId);
  if (stateReleaseID !== releaseId) {
    setStateReleaseID(releaseId);
    setState(initialPreviewState());
  }
  return {
    ...state,
    onModeChange: (mode) =>
      setState((current) => ({ ...current, mode, preparedFor: null })),
    onPrepared: (preparedFor) =>
      setState((current) => ({ ...current, preparedFor })),
    onInvalidatePrepared: () =>
      setState((current) =>
        current.preparedFor ? { ...current, preparedFor: null } : current,
      ),
  };
}

/** One stable key for the exact frozen preview identity of a position. */
function identityKey(identity: PublicationPreviewIdentity | undefined) {
  if (!identity) return "";
  return [
    identity.digest,
    identity.epoch,
    identity.generation ?? "",
    identity.workflow,
    identity.mode,
    identity.sourceChoice,
    identity.refreshToken ?? "",
    identity.receipt
      ? `${identity.receipt.kind}:${identity.receipt.requestId}:${identity.receipt.trackSourceId}:${identity.receipt.mediaVariantId}`
      : "",
  ].join("|");
}

function dispositionFor(
  position: AggregatePosition,
  state: PublicationPreviewState | undefined,
  controllerAvailable: boolean,
  mode: AggregateMode,
): AggregateDisposition {
  if (!controllerAvailable || !state || state.loading) return "blocked";
  if (
    state.blockers.some((blocker) =>
      blocker.startsWith("desired tags are incomplete:"),
    )
  )
    return "unprocessable";
  if (state.confirmationCapabilityStatus === "unchanged") return "unchanged";
  const expectedWorkflow = position.current ? "retained_same_path" : "first";
  // Forced replacing only applies to an existing CURRENT publication; a first
  // publication is always planned as ordinary.
  const expectedMode = position.current ? mode : "ordinary";
  if (
    state.canConfirm &&
    state.identity?.workflow === expectedWorkflow &&
    state.identity.mode === expectedMode &&
    !state.confirming &&
    !state.admittedOperationID &&
    !state.admissionUncertain
  )
    return position.current ? "update" : "create";
  return "blocked";
}

function diagnosticFor(
  state: PublicationPreviewState | undefined,
  controllerAvailable: boolean,
  disposition: AggregateDisposition,
  prepared: boolean,
): AggregatePositionDiagnostic | undefined {
  const text =
    state?.error ||
    state?.blockers[0] ||
    state?.confirmationCapabilityReasonCodes?.[0];
  if (text) return { kind: "text", text };
  if (!controllerAvailable) return { kind: "no-controller" };
  if (!prepared || disposition === "blocked") return { kind: "not-prepared" };
  return undefined;
}

type AggregatePublicationPreviewProps = {
  positions: AggregatePosition[];
  /** Release-scoped table selection; only these positions are previewed. */
  selectedIds: ReadonlySet<string>;
  preview: ReleasePublicationPreviewState;
  /** Exact release authority the prepared identities belong to. */
  authority: string;
  controllers: ReadonlyMap<string, PublicationPreviewController>;
  states: Readonly<Record<string, PublicationPreviewState | undefined>>;
};

/** Mount with the release publication dialog, not the release workspace. */
export function useAggregatePublicationPreviewModel({
  positions,
  selectedIds,
  preview,
  authority,
  controllers,
  states,
}: AggregatePublicationPreviewProps): ReleasePublicationPreviewModel {
  const { mode, preparedFor } = preview;
  const prepareStarted = useRef(false);
  const prepareBaseline = useRef(
    new Map<string, { identity: string; state?: PublicationPreviewState }>(),
  );
  const observedLoading = useRef(new Set<string>());
  const pendingIdentityUpdates = useRef(new Set<string>());
  const selected = positions.filter((position) => selectedIds.has(position.id));
  const signature = releasePublicationSelectionSignature(
    selected.map((position) => position.id),
  );
  const liveIdentityKeys = new Map(
    selected.map((position) => [
      position.id,
      identityKey(states[position.id]?.identity),
    ]),
  );
  const preparedBase =
    preparedFor?.mode === mode &&
    preparedFor.signature === signature &&
    preparedFor.authority === authority;
  const preparedIdentities = preparedFor?.identities ?? null;
  const preparedCurrent =
    preparedBase &&
    preparedIdentities !== null &&
    selected.every(
      (position) =>
        preparedIdentities[position.id] !== undefined &&
        preparedIdentities[position.id] === liveIdentityKeys.get(position.id),
    );
  const selectedStates = selected.map((position) => states[position.id]);
  const allControllersAvailable = selected.every((position) =>
    controllers.has(position.id),
  );
  const dispositions = new Map(
    selected.map((position) => [
      position.id,
      dispositionFor(
        position,
        states[position.id],
        controllers.has(position.id),
        mode,
      ),
    ]),
  );
  const counts = aggregateDispositions.reduce(
    (result, disposition) => {
      result[disposition] = 0;
      return result;
    },
    {} as Record<AggregateDisposition, number>,
  );
  if (preparedCurrent)
    for (const disposition of dispositions.values()) counts[disposition] += 1;
  const hasBlockingPositions =
    preparedCurrent &&
    [...dispositions.values()].some(
      (disposition) =>
        disposition === "blocked" || disposition === "unprocessable",
    );
  const readyCount = counts.create + counts.update;
  const preparing = selectedStates.some((state) => state?.loading);
  const applying = selectedStates.some(
    (state) =>
      Boolean(state?.confirming) ||
      Boolean(state?.admittedOperationID) ||
      Boolean(state?.admissionUncertain),
  );
  const canConfirm =
    preparedCurrent && readyCount > 0 && !hasBlockingPositions && !preparing;

  useEffect(() => {
    if (!preparedFor) return;
    if (
      preparedFor.mode !== mode ||
      preparedFor.signature !== signature ||
      preparedFor.authority !== authority
    ) {
      preview.onInvalidatePrepared();
      return;
    }
    for (const position of selected)
      if (states[position.id]?.loading)
        observedLoading.current.add(position.id);
    if (selected.some((position) => states[position.id]?.loading)) return;
    const live = new Map(
      selected.map((position) => [
        position.id,
        identityKey(states[position.id]?.identity),
      ]),
    );
    if (!preparedFor.identities) {
      // Only a prepare started from this dialog may capture identities.
      if (!prepareStarted.current) {
        preview.onInvalidatePrepared();
        return;
      }
      const settled = selected.every((position) => {
        const state = states[position.id];
        if (!state?.loading && observedLoading.current.has(position.id))
          return true;
        // The controller published a new snapshot, including a failed or
        // blocked prepare with no identity. This is exact completion rather
        // than a render-timing guess, so an identical repeat digest settles.
        const baseline = prepareBaseline.current.get(position.id);
        const key = live.get(position.id) ?? "";
        return (
          state !== baseline?.state ||
          (key !== "" && key !== (baseline?.identity ?? ""))
        );
      });
      if (!settled) return;
      prepareStarted.current = false;
      prepareBaseline.current = new Map();
      observedLoading.current = new Set();
      preview.onPrepared({
        ...preparedFor,
        identities: Object.fromEntries(live),
      });
      return;
    }
    const changed = selected.filter((position) => {
      const key = live.get(position.id) ?? "";
      return key !== "" && key !== preparedFor.identities?.[position.id];
    });
    if (!changed.length) {
      for (const positionID of pendingIdentityUpdates.current)
        if (!states[positionID]?.loading)
          pendingIdentityUpdates.current.delete(positionID);
      return;
    }
    // A source/refresh replan initiated in this dialog replaces the frozen
    // identity. Any other snapshot change invalidates the prepared set.
    if (
      !changed.every((position) =>
        pendingIdentityUpdates.current.has(position.id),
      )
    ) {
      preview.onInvalidatePrepared();
      return;
    }
    const identities = { ...preparedFor.identities };
    for (const position of changed) {
      identities[position.id] = live.get(position.id) ?? "";
      pendingIdentityUpdates.current.delete(position.id);
    }
    preview.onPrepared({ ...preparedFor, identities });
  }, [authority, mode, preparedFor, preview, selected, signature, states]);

  const positionViews: AggregatePositionView[] = selected.map((position) => {
    const state = states[position.id];
    const disposition = dispositions.get(position.id) ?? "blocked";
    return {
      id: position.id,
      label: position.label,
      status: state?.loading
        ? { kind: "loading" }
        : !preparedCurrent
          ? { kind: "not-prepared" }
          : { kind: "disposition", disposition },
      diagnostic: diagnosticFor(
        state,
        controllers.has(position.id),
        disposition,
        preparedCurrent,
      ),
    };
  });
  function inspectPosition(
    positionId: string,
  ): ReturnType<ReleasePublicationPreviewModel["inspectPosition"]> {
    const state = states[positionId];
    if (!state) return { kind: "not-prepared" };
    const controller = controllers.get(positionId);
    return {
      kind: "publication",
      details: state,
      onSourceChoice: (choice) => {
        pendingIdentityUpdates.current.add(positionId);
        controller?.selectSource(choice);
      },
      onRefresh: () => {
        pendingIdentityUpdates.current.add(positionId);
        controller?.refresh();
      },
    };
  }

  function prepare() {
    if (!selected.length || !allControllersAvailable || preparing || applying)
      return;
    const selectedControllers: PublicationPreviewController[] = [];
    for (const position of selected) {
      const controller = controllers.get(position.id);
      if (!controller) return;
      selectedControllers.push(controller);
    }
    prepareStarted.current = true;
    prepareBaseline.current = new Map(
      selected.map((position) => [
        position.id,
        {
          identity: liveIdentityKeys.get(position.id) ?? "",
          state: states[position.id],
        },
      ]),
    );
    observedLoading.current = new Set();
    pendingIdentityUpdates.current = new Set();
    preview.onPrepared({ mode, signature, authority, identities: null });
    for (const controller of selectedControllers) controller.prepare(mode);
  }

  function confirm() {
    if (!canConfirm || !preparedFor?.identities) return;
    const admissions: {
      controller: PublicationPreviewController;
      identity: PublicationPreviewIdentity;
    }[] = [];
    for (const position of selected) {
      const disposition = dispositions.get(position.id);
      if (disposition !== "create" && disposition !== "update") continue;
      const controller = controllers.get(position.id);
      const state = states[position.id];
      // Revalidate the exact frozen identity immediately before admission; a
      // pending, admitted or uncertain position never enters the batch.
      if (
        !controller ||
        !state?.canConfirm ||
        !state.identity ||
        state.confirming ||
        state.admittedOperationID ||
        state.admissionUncertain ||
        preparedFor.identities[position.id] !== identityKey(state.identity)
      )
        return;
      admissions.push({ controller, identity: state.identity });
    }
    for (const { controller, identity } of admissions)
      controller.confirm(identity);
  }

  return {
    mode,
    counts: preparedCurrent ? counts : undefined,
    positions: positionViews,
    canPrepare: selected.length > 0 && allControllersAvailable && !applying,
    canConfirm,
    preparing,
    inspectPosition,
    onModeChange: preview.onModeChange,
    onPrepare: prepare,
    onConfirm: confirm,
  };
}
