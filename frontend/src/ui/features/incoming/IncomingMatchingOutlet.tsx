import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { navigateHash } from "../../app/hashLocation";
import { focusView } from "../../components/useViewFocus";
import type { MatchingSavedReceiptModel } from "../matching/MatchingSavedReceiptView";
import {
  MatchingScreenView,
  type MatchingScreenViewModel,
} from "../matching/MatchingScreenView";
import type { ReadMatchingWorkspace } from "../matching/matchingWorkspaceData";
import { useMatchingWorkspace } from "../matching/useMatchingWorkspace";
import type { MountedIncomingModel } from "./IncomingModelSource";
import {
  type IncomingMatchingRoute,
  incomingGroupMatchingHref,
} from "./incomingGroupsRoute";

export type IncomingMatchingSource =
  | MatchingScreenViewModel
  | MountedIncomingModel<MatchingScreenViewModel>;

/** Route-derived request to the live review, which retains server operation locks. */
export type IncomingReviewRequest = {
  groupId: string;
  routeReleaseId?: string;
  selectedReleaseId: string;
  localReleaseId?: string;
  prepareReleaseId?: string;
  visible: boolean;
  readEvaluation: boolean;
  creationHref: string;
  inspection: { memberId: string; trackId: string };
  onInspectSource: (memberId: string) => void;
  onSelectGroup: (groupId: string) => void;
  onSelectEdition: (selection: {
    kind: "local" | "provider";
    id: string;
  }) => void;
};

export type IncomingReviewModel = {
  workspace: Exclude<MatchingScreenViewModel, { kind: "receipt" }>;
  assignLocal?: (memberId: string, trackId: string) => boolean;
  preparedEdition?: { id: string; originHash: string; acknowledge: () => void };
  receipt?: {
    id: string;
    body: MatchingSavedReceiptModel;
    canContinue: boolean;
  };
};

export type IncomingReviewData = {
  releaseSelection?: {
    savedReleaseId: string;
    availableReleaseIds: readonly string[];
  };
  useModel: (request: IncomingReviewRequest) => IncomingReviewModel;
};

export type IncomingReviewReader = (
  request: Pick<IncomingReviewRequest, "groupId" | "readEvaluation">,
) => IncomingReviewData;

export function IncomingReviewRouteOutlet({
  route,
  visible,
  readEvaluation,
  useReviewModel,
}: {
  route: IncomingMatchingRoute;
  visible: boolean;
  readEvaluation: boolean;
  useReviewModel: IncomingReviewReader;
}) {
  const { groupId, releaseId, localReleaseId, prepareReleaseId } = route;
  const headingRef = useRef<HTMLHeadingElement>(null);
  const [pickedRelease, pickRelease] = useState<{
    groupId: string;
    id: string;
  }>();
  const [selection, setSelection] = useState<{
    groupId: string;
    memberId: string;
    trackId: string;
  }>();
  const inspection =
    selection?.groupId === groupId ? selection : { memberId: "", trackId: "" };
  const inspect = (memberId: string, trackId: string) =>
    setSelection({ groupId, memberId, trackId });
  const [dismissedReceiptId, dismissReceipt] = useState("");
  const { releaseSelection, useModel } = useReviewModel({
    groupId,
    readEvaluation,
  });
  const routedRelease =
    visible &&
    releaseId &&
    releaseSelection?.availableReleaseIds.includes(releaseId)
      ? releaseId
      : undefined;
  const selectedReleaseId =
    routedRelease ??
    (pickedRelease?.groupId === groupId
      ? pickedRelease.id
      : (releaseSelection?.savedReleaseId ?? ""));
  const hasSelectionFacts = Boolean(releaseSelection);
  useLayoutEffect(() => {
    pickRelease((current) => {
      if (current?.groupId === groupId && current.id === selectedReleaseId)
        return current;
      if (!hasSelectionFacts) return undefined;
      return { groupId, id: selectedReleaseId };
    });
  }, [groupId, hasSelectionFacts, selectedReleaseId]);
  const { workspace, receipt, assignLocal, preparedEdition } = useModel({
    groupId,
    routeReleaseId: releaseId,
    selectedReleaseId,
    localReleaseId,
    prepareReleaseId,
    visible,
    readEvaluation,
    inspection,
    onInspectSource: (memberId) => inspect(memberId, ""),
    creationHref: incomingGroupMatchingHref(groupId, releaseId, {
      localReleaseId,
      prepareReleaseId,
      creatingLocalRelease: true,
    }),
    onSelectGroup: (id) => navigateHash(incomingGroupMatchingHref(id)),
    onSelectEdition: ({ kind, id }) => {
      pickRelease({ groupId, id: kind === "provider" ? id : "" });
      navigateHash(
        kind === "local"
          ? incomingGroupMatchingHref(groupId, undefined, {
              localReleaseId: id,
            })
          : incomingGroupMatchingHref(groupId, id),
      );
    },
  });
  useEffect(() => {
    if (!visible || !groupId) return;
    focusView(headingRef.current, {
      scroll: { block: "start", inline: "nearest" },
      scrollFirst: true,
      preventScroll: true,
    });
  }, [groupId, visible]);
  useEffect(() => {
    if (
      !visible ||
      !preparedEdition ||
      window.location.hash !== preparedEdition.originHash
    )
      return;
    preparedEdition.acknowledge();
    pickRelease({ groupId, id: preparedEdition.id });
    navigateHash(incomingGroupMatchingHref(groupId, preparedEdition.id));
  }, [groupId, preparedEdition, visible]);
  let model: MatchingScreenViewModel = workspace;
  if (visible && receipt && receipt.id !== dismissedReceiptId) {
    model = {
      kind: "receipt",
      locale: workspace.locale,
      heading: workspace.heading,
      body: {
        ...receipt.body,
        onContinue: receipt.canContinue
          ? () => dismissReceipt(receipt.id)
          : undefined,
      },
    };
  } else if (model.kind === "workspace" && model.board) {
    const board = model.board;
    const assignments = board.assignments ?? {};
    model = {
      ...model,
      board: {
        ...board,
        onAssign: assignLocal
          ? (memberId, trackId) => {
              if (assignLocal(memberId, trackId)) inspect(memberId, trackId);
            }
          : board.onAssign,
        onUnassign: assignLocal
          ? (memberId) => {
              if (assignLocal(memberId, "")) inspect(memberId, "");
            }
          : board.onUnassign,
        onInspectPosition: (trackId) => {
          const assigned = board.members.filter(
            (id) => assignments[id] === trackId,
          );
          inspect(
            assigned.includes(inspection.memberId)
              ? inspection.memberId
              : assigned.length === 1
                ? assigned[0]
                : inspection.memberId,
            trackId,
          );
        },
        onInspectSource: (memberId) =>
          inspect(memberId, assignments[memberId] ?? ""),
        onInspectPair: inspect,
      },
    };
  }
  return (
    <MatchingScreenView
      model={{
        ...model,
        hidden: !visible,
        heading: { ...model.heading, headingRef },
      }}
    />
  );
}

function MountedMatchingView({
  useModel,
}: MountedIncomingModel<MatchingScreenViewModel>) {
  return <MatchingScreenView model={useModel()} />;
}

export function IncomingMatchingRouteOutlet({
  route,
  hidden,
  useMatchingData,
}: {
  route: IncomingMatchingRoute;
  hidden: boolean;
  useMatchingData: ReadMatchingWorkspace;
}) {
  const { groupId, releaseId, localReleaseId, prepareReleaseId } = route;
  const data = useMatchingData({ groupId });
  const model = useMatchingWorkspace({
    data,
    releaseId,
    localReleaseId,
    prepareReleaseId,
    createLocalReleaseHref: incomingGroupMatchingHref(groupId, releaseId, {
      localReleaseId,
      prepareReleaseId,
      creatingLocalRelease: true,
    }),
    onSelect: ({ id, provider }) => {
      navigateHash(
        provider === "Local"
          ? incomingGroupMatchingHref(groupId, undefined, {
              localReleaseId: id,
            })
          : incomingGroupMatchingHref(groupId, id),
      );
    },
    hidden,
  });
  return <MatchingScreenView model={model} />;
}

/** Leave the matching controller unmounted until a selection exists. */
export function IncomingMatchingOutlet({
  source,
}: {
  source?: IncomingMatchingSource | null;
}) {
  if (!source) return null;
  if ("useModel" in source)
    return <MountedMatchingView key={source.key} useModel={source.useModel} />;
  return <MatchingScreenView model={source} />;
}
