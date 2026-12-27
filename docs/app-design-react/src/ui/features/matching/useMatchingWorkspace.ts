import { useLayoutEffect, useRef, useState } from "react";
import { incomingGroupsListHref } from "../incoming/incomingGroupsRoute";
import { incomingMessages } from "../incoming/incomingReviewMessages";
import type { MatchingPreviewRow } from "./MatchingPreview";
import type { MatchingScreenViewModel } from "./MatchingScreenView";
import type { ManualSearchSelection } from "./manualSearchContract";
import { matchingBoardMessages } from "./matchingBoardMessages";
import { matchingLinksCopy } from "./matchingLinksCopy";
import type {
  MatchingBoardData,
  MatchingDraftEdit,
  MatchingSaveRequest,
  MatchingSelection,
  MatchingWorkspaceData,
} from "./matchingWorkspaceData";
import {
  type MatchingMessage,
  matchingMessage,
} from "./matchingWorkspaceMessages";

type Props = {
  data: MatchingWorkspaceData;
  releaseId?: string;
  localReleaseId?: string;
  prepareReleaseId?: string;
  createLocalReleaseHref?: string;
  hidden?: boolean;
  onSelect: MatchingSelection;
};

type Preview = {
  key: string;
  request: MatchingSaveRequest;
  assignedRows: MatchingPreviewRow[];
  rejected?: boolean;
};

type Feedback = {
  id: MatchingMessage;
  file?: string;
};

const noEdits: readonly MatchingDraftEdit[] = [];

function editedAssociations(
  board: MatchingBoardData,
  edits: readonly MatchingDraftEdit[],
  memberIds: ReadonlySet<string>,
) {
  const associations = { ...board.associations };
  const tracks = new Set(
    board.release.positions?.map(({ track_id }) => track_id),
  );
  for (const { trackId, sourceId, action } of edits) {
    if (!memberIds.has(sourceId) || !tracks.has(trackId)) continue;
    const sources = associations[trackId] ?? [];
    if (action === "add") {
      if (!sources.includes(sourceId))
        associations[trackId] = [...sources, sourceId];
    } else {
      const remaining = sources.filter((id) => id !== sourceId);
      if (remaining.length) associations[trackId] = remaining;
      else delete associations[trackId];
    }
  }
  return associations;
}

export function useMatchingWorkspace({
  data,
  releaseId,
  localReleaseId,
  prepareReleaseId,
  createLocalReleaseHref,
  hidden = false,
  onSelect,
}: Props): MatchingScreenViewModel {
  const { locale, group, targets } = data;
  const [sourceDeselected, deselectSource] = useState(false);
  const [inspectedId, inspectPosition] = useState<string>();
  const [inspectedSourceId, inspectSource] = useState<string>();
  const [editsByTarget, setEditsByTarget] = useState<
    ReadonlyMap<string, readonly MatchingDraftEdit[]>
  >(() => new Map());
  const [feedback, setFeedback] = useState<Feedback>();
  const [pendingPreview, setPreview] = useState<Preview>();
  const [previewOpenSequence, setPreviewOpenSequence] = useState(0);
  const [dismissedReceiptId, dismissReceipt] = useState("");
  const [focusReceiptId, focusReceipt] = useState("");
  const rememberedTargets = useRef(new Map<string, string>());
  const lastActiveTarget = useRef<string>(undefined);
  const localMode = Boolean(localReleaseId);
  const providerTarget = (id?: string) =>
    targets.find(
      (target) =>
        target.mode === "provider" && target.hasTrackList && target.id === id,
    );
  const routeTarget = localMode ? undefined : providerTarget(releaseId);
  const rememberedTarget =
    !localMode && group
      ? providerTarget(rememberedTargets.current.get(group.id))
      : undefined;
  const target = localMode
    ? targets.find(
        (target) => target.mode === "local" && target.id === localReleaseId,
      )
    : releaseId
      ? routeTarget
      : (rememberedTarget ?? group?.defaultTarget);
  const groupId = group?.id;
  const targetKey = JSON.stringify([
    groupId,
    target?.mode,
    target?.provider,
    target?.id,
  ]);

  useLayoutEffect(() => {
    if (!hidden && groupId && routeTarget)
      rememberedTargets.current.set(groupId, routeTarget.id);
  }, [groupId, hidden, routeTarget]);

  useLayoutEffect(() => {
    if (hidden || lastActiveTarget.current === targetKey) return;
    lastActiveTarget.current = targetKey;
    deselectSource(false);
    inspectPosition(undefined);
    inspectSource(undefined);
    setPreview(undefined);
    focusReceipt("");
    dismissReceipt("");
  }, [hidden, targetKey]);

  const backHref = incomingGroupsListHref(group ? [group.id] : []);
  const backLabel = matchingMessage(locale, "backToIncoming");
  const matchingTitle = (name: string) =>
    `${incomingMessages[locale].tabMatching} · ${name}`;
  const receipt =
    hidden || prepareReleaseId
      ? undefined
      : data.readReceipt(
          localMode || releaseId || rememberedTarget
            ? (target ?? null)
            : undefined,
        );
  if (receipt && dismissedReceiptId !== receipt.id) {
    return {
      kind: "receipt",
      locale,
      heading: {
        backHref,
        backLabel,
        title: matchingTitle(receipt.groupTitle),
      },
      body: {
        ...receipt,
        key: `${targetKey}:${receipt.id}`,
        locale,
        focusIntent: focusReceiptId === receipt.id ? focusReceiptId : "",
        publicationDisabled: !receipt.links.length,
        onContinue: group?.sources.length
          ? () => dismissReceipt(receipt.id)
          : undefined,
      },
    };
  }
  if (!group) {
    return {
      kind: "missing",
      locale,
      hidden,
      heading: {
        backHref,
        backLabel,
        title: matchingMessage(locale, "groupNotFound"),
      },
    };
  }

  function choose(selection: ManualSearchSelection, force = false) {
    const candidate = targets.find(
      (item) =>
        selection.provider === item.provider &&
        selection.id === item.id &&
        (item.hasTrackList || force),
    );
    if (!candidate) return false;
    const { mode } = candidate;
    if (
      !force &&
      !prepareReleaseId &&
      candidate.id === target?.id &&
      candidate.mode === target.mode &&
      candidate.provider === target.provider &&
      (mode === "local"
        ? !releaseId && (!localReleaseId || localReleaseId === candidate.id)
        : !localMode && (!releaseId || releaseId === candidate.id))
    )
      return true;
    deselectSource(false);
    inspectPosition(undefined);
    inspectSource(undefined);
    setPreview(undefined);
    setFeedback({ id: "candidateChanged" });
    if (groupId && mode === "provider")
      rememberedTargets.current.set(groupId, candidate.id);
    onSelect({ id: candidate.id, provider: candidate.provider, mode });
    return true;
  }

  const boardCopy = matchingBoardMessages[locale];
  const incomingCopy = incomingMessages[locale];
  const allSources = new Map(group.sources.map((file) => [file.id, file]));
  const inspectedFile =
    (inspectedSourceId ? allSources.get(inspectedSourceId) : undefined) ??
    group.sources[0];
  const inspectFile = (id: string) => {
    if (!allSources.has(id)) return;
    deselectSource(false);
    inspectSource(id);
  };
  const common = {
    kind: "workspace" as const,
    locale,
    hidden,
    compilation: group.compilation ?? false,
    navigation: data.navigation,
    heading: {
      backHref,
      backLabel: matchingMessage(locale, "incomingLink"),
      sourceDirectoryLabel: matchingMessage(locale, "sourceDirectory"),
      sourcePath: group.sourcePath,
      shortTitle: group.title,
      title: matchingTitle(group.title),
      hint: matchingMessage(
        locale,
        localMode || target?.mode === "local"
          ? "localTrackListHint"
          : "providerTrackListHint",
      ),
    },
    feedback: {
      text: feedback
        ? matchingMessage(
            locale,
            feedback.id,
            feedback.file ? { file: feedback.file } : {},
          )
        : "",
      visible: Boolean(feedback),
    },
    createLocalReleaseHref,
    search: {
      searchData: data,
      selectedItem: target
        ? {
            id: target.id,
            provider: target.provider,
          }
        : null,
      onSelect: choose,
    },
    preparation: {
      key: group.id,
      releaseId: prepareReleaseId,
      selectionKey: targetKey,
      disabled: hidden || !data.preparationEnabled,
      prepare: data.prepare,
      onPrepared: (id: string) => {
        const prepared = targets.find(
          (item) => item.mode === "provider" && item.id === id,
        );
        if (prepared) choose(prepared, true);
      },
    },
    sourceReview: {
      heading: incomingCopy.sourceFilesHeading,
      emptyText: incomingCopy.noFilesInGroup,
      sources: group.sources,
      onSelect: inspectFile,
    },
  };
  const inspector = {
    ariaLabel: matchingMessage(locale, "ariaTrackInspector"),
    title: matchingMessage(locale, "inspectorTitle", { track: group.title }),
    evidence: null,
    emptyText: matchingMessage(locale, "noEvidenceFile"),
    source: inspectedFile,
  };
  const board = target ? data.readBoard(target) : null;
  if (!target || !board) {
    return {
      ...common,
      status:
        target || localReleaseId || releaseId
          ? { error: matchingMessage(locale, "targetNotFound") }
          : undefined,
      board: null,
      emptyBoard: {
        positions: {
          heading: boardCopy.positionsHeading(group.title),
          instruction: matchingMessage(locale, "targetNotFound"),
        },
        sources: {
          heading: boardCopy.sourcesHeading(group.sources.length),
          instruction: boardCopy.sourcesInstructions,
          members: group.sources,
          emptyText: boardCopy.allAssigned,
        },
      },
      inspector,
      footer: null,
      preview: null,
    };
  }

  const edits = editsByTarget.get(targetKey) ?? noEdits;
  const activeFileIds = new Set(
    group.sources.filter((file) => file.available).map((file) => file.id),
  );
  const associations = editedAssociations(
    board,
    edits,
    new Set(allSources.keys()),
  );
  const positions = board.release.positions ?? [];
  const positionById = new Map(
    positions.map((position) => [position.track_id, position]),
  );
  const inspected = inspectedId ? positionById.get(inspectedId) : undefined;
  const detail =
    target.mode === "local"
      ? matchingMessage(locale, "localOrder")
      : target.detail.filter(Boolean).join(" · ");

  function inspectPair(sourceId: string, trackId: string) {
    if (!allSources.has(sourceId) || !positionById.has(trackId)) return;
    inspectFile(sourceId);
    inspectPosition(trackId);
  }
  const assignedTracks = Object.keys(associations).length;
  const used = new Set(Object.values(associations).flat());
  const free = [...activeFileIds].filter((id) => !used.has(id)).length;
  const review = board.review;
  const weak =
    review?.pairs.filter((pair) => pair.score < review.threshold) ?? [];
  const openPairs = weak.filter(
    (pair) =>
      activeFileIds.has(pair.sourceId) &&
      positionById.has(pair.trackId) &&
      !associations[pair.trackId]?.includes(pair.sourceId),
  );
  const currentPair = weak.find(
    (pair) =>
      pair.sourceId === inspectedFile?.id &&
      pair.trackId === inspected?.track_id,
  );
  function previewPosition(trackId: string, sourceId: string) {
    const pair = weak.find(
      (item) => item.sourceId === sourceId && item.trackId === trackId,
    );
    const label = board?.positionLabels[trackId];
    return pair
      ? [
          label,
          matchingMessage(locale, "manualPair", { score: pair.score }),
        ].join(" · ")
      : label;
  }
  const assignedRows = positions.flatMap(({ track_id }) =>
    (associations[track_id] ?? []).flatMap((id) => {
      const file = allSources.get(id);
      return file?.available
        ? [
            {
              key: id,
              source: file.label,
              position: previewPosition(track_id, id),
            },
          ]
        : [];
    }),
  );
  const preview =
    pendingPreview?.key === targetKey ? pendingPreview : undefined;
  const previewAssignedRows =
    preview?.assignedRows.filter((row) => activeFileIds.has(row.key)) ?? [];
  const previewAssignedIds = new Set(previewAssignedRows.map((row) => row.key));
  const previewRows = [
    ...previewAssignedRows,
    ...group.sources
      .filter(({ id }) => !previewAssignedIds.has(id))
      .map(({ id, label }) => ({ key: id, source: label })),
  ];
  const stale = preview?.request.revision !== data.revision;
  const linkCopy = matchingLinksCopy[locale];

  function edit(change: MatchingDraftEdit) {
    setEditsByTarget((previous) =>
      new Map(previous).set(targetKey, [
        ...(previous.get(targetKey) ?? noEdits),
        change,
      ]),
    );
    setPreview(undefined);
  }

  return {
    ...common,
    pairReview:
      review && (review.reason || openPairs.length)
        ? {
            reason: review.reason && matchingMessage(locale, review.reason),
            explanation:
              review.reason &&
              matchingMessage(
                locale,
                review.reason === "changed"
                  ? "changedDetail"
                  : "unconfirmedDetail",
              ),
            threshold: review.threshold,
            pairs: openPairs.map((pair) => ({
              ...pair,
              file: allSources.get(pair.sourceId)?.label ?? pair.sourceId,
              position: board.positionLabels[pair.trackId],
            })),
          }
        : undefined,
    selectedEdition: {
      title: board.release.title,
      detail: target.detail.filter(Boolean).join(" · "),
    },
    summary: {
      assigned: matchingMessage(locale, "assignedCount", {
        assigned: assignedTracks,
        total: positions.length,
      }),
      free: matchingMessage(locale, "freeCount", { count: free }),
      detail,
    },
    board: {
      locale,
      groupId: group.id,
      release: board.release,
      members: group.sources.map(({ id }) => id),
      sources: group.sources,
      associations,
      selectedSourceId: sourceDeselected ? null : (inspectedFile?.id ?? null),
      inspectedTrackId: inspected?.track_id,
      pairScore:
        review && currentPair && !sourceDeselected
          ? matchingMessage(locale, "weakPair", {
              score: currentPair.score,
              threshold: review.threshold,
            })
          : undefined,
      onSelectedSourceChange: (id) => {
        if (id) inspectFile(id);
        else deselectSource(true);
      },
      onInspectSource: inspectFile,
      onAssign: (sourceId, trackId) => {
        const file = allSources.get(sourceId);
        if (!file?.available) {
          setFeedback({ id: "unavailable" });
          return;
        }
        if (associations[trackId]?.includes(sourceId)) {
          inspectPair(sourceId, trackId);
          setFeedback({ id: "alreadyAssigned", file: file.label });
          return;
        }
        const valid = positionById.has(trackId);
        if (valid) {
          edit({ trackId, sourceId, action: "add" });
          inspectPair(sourceId, trackId);
        } else setPreview(undefined);
        setFeedback({ id: valid ? "assigned" : "addFailed", file: file.label });
      },
      onUnassign: (sourceId, trackId) => {
        edit({ trackId, sourceId, action: "remove" });
      },
      onInspectPosition: (trackId) => {
        if (positionById.has(trackId)) inspectPosition(trackId);
      },
      onInspectPair: inspectPair,
    },
    inspector: {
      ...inspector,
      title: matchingMessage(locale, "inspectorTitle", {
        track: inspected?.title ?? group.title,
      }),
      context: inspected?.title,
      evidence:
        inspected && inspectedFile?.rawTags
          ? {
              fileName: inspectedFile.fileName ?? inspectedFile.label,
              position: inspected,
              rawTags: inspectedFile.rawTags,
            }
          : null,
    },
    footer: preview
      ? null
      : {
          assignedLabel: linkCopy.assignedFiles(
            new Set(assignedRows.map(({ key }) => key)).size,
          ),
          summary: matchingMessage(locale, "unassignedSummary", {
            empty: positions.length - assignedTracks,
            files: free,
          }),
          previewLabel: linkCopy.preview,
          previewDisabled: !assignedRows.length,
          onPreview: () => {
            setPreview({
              key: targetKey,
              assignedRows,
              request: {
                groupId: group.id,
                target,
                revision: data.revision,
                trackIds: positions.map(({ track_id }) => track_id),
                edits,
                associations: Object.fromEntries(
                  Object.entries(associations).map(([id, sources]) => [
                    id,
                    sources.filter((source) => activeFileIds.has(source)),
                  ]),
                ),
              },
            });
            setPreviewOpenSequence((sequence) => sequence + 1);
          },
        },
    preview: preview
      ? {
          revision: String(previewOpenSequence),
          heading: linkCopy.preview,
          releaseTitle: board.release.title,
          summary: [
            linkCopy.assignedFiles(previewAssignedIds.size),
            linkCopy.remainingFiles(
              group.sources.length - previewAssignedIds.size,
            ),
          ].join(" · "),
          rows: previewRows,
          notice: stale
            ? matchingMessage(locale, "stalePreview")
            : preview.rejected
              ? matchingMessage(locale, "rejected")
              : undefined,
          primary: {
            label: linkCopy.save,
            disabled: stale || preview.rejected || !previewAssignedIds.size,
            onPress: () => {
              if (stale || preview.rejected) return;
              const result = data.saveLinks(preview.request);
              if (!result) {
                setPreview({ ...preview, rejected: true });
                return;
              }
              setPreview(undefined);
              focusReceipt(result.receiptId);
              setEditsByTarget((previous) => {
                const next = new Map(previous);
                for (const candidate of [...targets, target]) {
                  const key = JSON.stringify([
                    group.id,
                    candidate.mode,
                    candidate.provider,
                    candidate.id,
                  ]);
                  const edits = next.get(key);
                  if (!edits) continue;
                  const remaining = edits.filter(
                    ({ sourceId }) => !previewAssignedIds.has(sourceId),
                  );
                  if (remaining.length) next.set(key, remaining);
                  else next.delete(key);
                }
                return next;
              });
            },
          },
          secondary: {
            label: matchingMessage(locale, "returnToObject"),
            onPress: () => setPreview(undefined),
          },
        }
      : null,
    onEscape: () => deselectSource(true),
  };
}
