import { type ComponentProps, useState } from "react";
import {
  type IncomingObserver,
  IncomingObservers,
} from "../incoming/IncomingObservers";
import type { AggregateInspectorPresentation } from "../library/AggregatePublicationPreviewView";
import { operationStateLabel } from "../operations/operationsRowPresentation";
import { MatchingReceiptPublicationFrame } from "./MatchingReceiptPublicationFrame";
import { matchingReceiptFileChoiceLabels } from "./matchingReceiptPublicationModel";

type Position = {
  id: string;
  initiallyIncluded?: boolean;
  sources: readonly { id: string; label: string }[];
};

/** Resolved publication intent; hosts still authorize previews and admission. */
export type MatchingReceiptPublicationRequest = {
  included: ReadonlySet<string>;
  sourceIds: Readonly<Record<string, string | null>>;
};

type Frame = ComponentProps<typeof MatchingReceiptPublicationFrame>;

type Inspector =
  | Extract<AggregateInspectorPresentation, { kind: "empty" | "not-prepared" }>
  | (Omit<
      Extract<AggregateInspectorPresentation, { kind: "publication" }>,
      "fileChoice" | "fileLabel"
    > & { operationState?: string });

export type MatchingReceiptPublicationModel = Pick<
  Frame,
  | "counts"
  | "positions"
  | "canPrepare"
  | "canConfirm"
  | "preparing"
  | "outcome"
  | "onPrepare"
  | "onConfirm"
> & {
  inspectPosition: (positionId: string) => Inspector;
  locks: Readonly<
    Record<
      string,
      | {
          inclusion?: boolean;
          source?: boolean;
          /** File from an in-flight operation; display only, never new intent. */
          sourceId?: string | null;
        }
      | undefined
    >
  >;
  discardPreview?: (positionId: string) => void;
  observers?: readonly IncomingObserver[];
};

export type MatchingReceiptPublicationSource = {
  key: string;
  positions: readonly Position[];
  useData: (
    request: MatchingReceiptPublicationRequest,
  ) => MatchingReceiptPublicationModel;
};

type FrameFacts = Pick<Frame, "locale" | "releaseTitle" | "onBack">;

function ReceiptPublicationController({
  source: { positions, useData },
  ...frameFacts
}: { source: MatchingReceiptPublicationSource } & FrameFacts) {
  const [chosen, setChosen] = useState<Readonly<Record<string, string | null>>>(
    {},
  );
  const [inclusion, setInclusion] = useState<Readonly<Record<string, boolean>>>(
    {},
  );
  const included = new Set(
    positions
      .filter(
        ({ id, initiallyIncluded }) =>
          inclusion[id] ?? initiallyIncluded ?? true,
      )
      .map(({ id }) => id),
  );
  const sourceIds = Object.fromEntries(
    positions.map(({ id, sources }) => {
      const requested = chosen[id];
      // Explicitly clearing a choice is not the same as accepting the sole
      // linked file by default. Never pick an implicit source from many.
      return [
        id,
        requested === null || sources.some((source) => source.id === requested)
          ? requested
          : sources.length === 1
            ? sources[0].id
            : null,
      ];
    }),
  );
  const {
    observers,
    inspectPosition,
    positions: rows,
    locks,
    discardPreview,
    ...model
  } = useData({ included, sourceIds });
  const fileCopy = matchingReceiptFileChoiceLabels(frameFacts.locale);

  function inspect(positionId: string): AggregateInspectorPresentation {
    const result = inspectPosition(positionId);
    if (result.kind !== "publication") return result;
    const position = positions.find(({ id }) => id === positionId);
    if (!position) return result;
    const { operationState, details, ...inspector } = result;
    const lock = locks[positionId];
    const selectedId =
      lock?.sourceId === undefined ? sourceIds[positionId] : lock.sourceId;
    const selected = position.sources.find(({ id }) => id === selectedId);
    return {
      ...inspector,
      details: operationState
        ? {
            ...details,
            admittedOperationStatus: operationStateLabel(
              operationState,
              frameFacts.locale,
            ),
          }
        : details,
      fileChoice:
        position.sources.length > 1
          ? {
              ...fileCopy,
              options: position.sources,
              selectedId: selected?.id ?? null,
              disabled: lock?.source,
              onSelect: (id) => {
                if (
                  lock?.source ||
                  (id !== null &&
                    !position.sources.some((source) => source.id === id))
                )
                  return;
                setChosen((current) => ({ ...current, [positionId]: id }));
                discardPreview?.(positionId);
              },
            }
          : undefined,
      fileLabel:
        position.sources.length === 1 && selected
          ? { caption: fileCopy.legend, value: selected.label }
          : undefined,
    };
  }

  return (
    <>
      <IncomingObservers observers={observers} />
      <MatchingReceiptPublicationFrame
        {...model}
        {...frameFacts}
        positions={rows.map((row) => ({
          ...row,
          inclusionLocked: locks[row.id]?.inclusion,
        }))}
        included={included}
        inspectPosition={inspect}
        onToggleInclude={(id) => {
          if (locks[id]?.inclusion) return;
          setInclusion((current) => ({ ...current, [id]: !included.has(id) }));
        }}
      />
    </>
  );
}

export function MatchingReceiptPublicationOutlet({
  source,
  ...frameFacts
}: { source: MatchingReceiptPublicationSource } & FrameFacts) {
  return (
    <ReceiptPublicationController
      key={source.key}
      source={source}
      {...frameFacts}
    />
  );
}
