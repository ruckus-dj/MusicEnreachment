import { useState } from "react";
import type {
  AggregateDisposition,
  AggregatePositionView,
} from "../../../ui/features/library/AggregatePublicationPreviewView";
import type {
  MatchingReceiptPublicationModel,
  MatchingReceiptPublicationRequest,
} from "../../../ui/features/matching/MatchingReceiptPublicationOutlet";
import type { MatchingWorkspaceLocale } from "../../../ui/features/matching/types";
import type { ReceiptPublicationData } from "./demoReceiptPublicationTypes";
import type { MatchingReceiptPublicationPreview } from "./matchingReceiptPublication";

export function useDemoReceiptPublicationData(
  {
    positions,
    pending,
    failures,
    outcome,
    readRows,
    prepare,
    submit,
  }: ReceiptPublicationData,
  locale: MatchingWorkspaceLocale,
  { included, sourceIds: selections }: MatchingReceiptPublicationRequest,
): MatchingReceiptPublicationModel {
  const [prepared, setPrepared] = useState<
    ReadonlyMap<
      string,
      { sourceId: string; preview: MatchingReceiptPublicationPreview }
    >
  >(() => new Map());
  const preparable = [...included].filter(
    (id) => !pending.has(id) && Boolean(selections[id]),
  );
  const ready = [...prepared].filter(
    ([id, { sourceId, preview }]) =>
      included.has(id) &&
      sourceId === selections[id] &&
      preview.canApply &&
      !pending.has(id),
  );
  const refresh = () => {
    if (!preparable.length) return;
    const previews = preparable.flatMap((id) => {
      const sourceId = selections[id];
      return sourceId
        ? [[id, { sourceId, preview: prepare(id, selections) }] as const]
        : [];
    });
    setPrepared((current) => new Map([...current, ...previews]));
  };
  const confirm = () => {
    if (!submit || !ready.length) return;
    submit(
      selections,
      ready.map(([positionId, { preview }]) => ({ positionId, preview })),
    );
    setPrepared((current) => {
      const next = new Map(current);
      for (const [id] of ready) next.delete(id);
      return next;
    });
  };
  const discardPreview = (id: string) => {
    if (pending.has(id)) return;
    setPrepared((current) => {
      if (!current.has(id)) return current;
      const next = new Map(current);
      next.delete(id);
      return next;
    });
  };
  const previewFor = (id: string) => {
    const current = prepared.get(id);
    return (
      pending.get(id)?.preview ??
      (current?.sourceId === selections[id] ? current?.preview : undefined)
    );
  };
  const rowFor = (id: string) => {
    const preview = previewFor(id);
    return preview && readRows(preview).find((item) => item.trackId === id);
  };
  const counts: Record<AggregateDisposition, number> = {
    create: 0,
    update: 0,
    unchanged: 0,
    skipped: 0,
    unprocessable: 0,
    blocked: 0,
  };
  const rows: AggregatePositionView[] = positions.map(({ id, label }) => {
    const row = rowFor(id);
    const isIncluded = included.has(id);
    const job = pending.get(id);
    const failure = failures.get(id);
    const isPrepared = Boolean(previewFor(id));
    const disposition = !isIncluded
      ? "skipped"
      : job
        ? "blocked"
        : (row?.disposition ?? "blocked");
    if (!job || !isIncluded) counts[disposition] += 1;
    return {
      id,
      label: row?.label ?? label,
      status:
        job && isIncluded
          ? job.running
            ? { kind: "operation", state: "running" }
            : { kind: "queued" }
          : isIncluded && !isPrepared && !failure
            ? { kind: "not-prepared" }
            : { kind: "disposition", disposition },
      diagnostic: job
        ? undefined
        : failure && !isPrepared
          ? { kind: "text", text: failure }
          : row && isPrepared
            ? {
                kind: "text",
                text: isIncluded
                  ? row.diagnostic
                  : locale === "ru"
                    ? "Позиция исключена из этой публикации."
                    : "Position excluded from this publication.",
              }
            : undefined,
    };
  });
  function inspectPosition(
    selectedId: string,
  ): ReturnType<MatchingReceiptPublicationModel["inspectPosition"]> {
    const selectedPosition = positions.find(({ id }) => id === selectedId);
    if (!selectedPosition) return { kind: "empty" };
    const selectedRow = rowFor(selectedId);
    const job = pending.get(selectedId);
    return {
      kind: "publication",
      details: selectedRow
        ? {
            ...selectedRow.details,
            admittedOperationID: job?.jobId ?? "",
          }
        : {
            loading: false,
            error: failures.get(selectedId) ?? "",
            admittedOperationID: "",
            admissionUncertain: false,
            inspection: {
              workflow: "first",
              sourceCandidates: [],
              selectedChoice: null,
              needsExplicitChoice: false,
              sourceChoiceDisabled: true,
            },
          },
      operationState: job?.running ? "running" : undefined,
      onRefresh: refresh,
    };
  }
  const labelFor = (id: string) =>
    rows.find((position) => position.id === id)?.label ?? id;
  return {
    counts,
    positions: rows,
    locks: Object.fromEntries(
      [...pending].map(([id, { preview }]) => [
        id,
        {
          inclusion: true,
          source: true,
          sourceId: readRows(preview)[0]?.sourceId,
        },
      ]),
    ),
    canPrepare: Boolean(preparable.length),
    canConfirm: Boolean(submit && ready.length),
    preparing: false,
    inspectPosition,
    outcome: outcome
      ? {
          attempted: outcome.attempted,
          published: outcome.published,
          issues: outcome.rejected.map(({ trackId, message }) => ({
            id: trackId,
            label: labelFor(trackId),
            kind: "stale",
            detail: message,
          })),
          failures: outcome.failed.map(({ trackId, message }) => ({
            id: trackId,
            label: labelFor(trackId),
            detail: message,
          })),
        }
      : null,
    discardPreview,
    onPrepare: refresh,
    onConfirm: confirm,
  };
}
