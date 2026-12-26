import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  apiResponseError,
  errorMessage as sharedErrorMessage,
} from "../../api/client/errors";
import { createUUID } from "../../api/client/uuid";
import {
  confirmIncomingGroupManualMatching,
  getGetIncomingGroupMatchingQueryKey,
  getGetIncomingGroupsQueryKey,
  getGetSourceLocationQueryKey,
  getIncomingGroupMatching,
  getIncomingGroupMatchingSelectedEditionRecordings,
  getIncomingGroups,
  getSourceLocation,
  prepareIncomingGroupMatchingSelectedEditionRecordings,
  previewIncomingGroupManualMatching,
  returnIncomingGroupMatchingToAutomatic,
} from "../../api/generated/client";
import type {
  MatchingManualAssignmentBody,
  MatchingManualConfirmBody,
  MatchingManualPreview,
  MatchingReturnAutomaticBody,
  MatchingReview,
  MatchingReviewRelease,
  SourceLocationDetailResponse,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type { IncomingCreationResult } from "../../ui/features/incoming/IncomingCreationOutlet";
import type { IncomingListModel } from "../../ui/features/incoming/IncomingListModel";
import type {
  IncomingReviewData,
  IncomingReviewModel,
  IncomingReviewRequest,
} from "../../ui/features/incoming/IncomingMatchingOutlet";
import type { IncomingWorkspaceData } from "../../ui/features/incoming/IncomingWorkspaceView";
import {
  incomingGroupMatchingHref,
  incomingGroupsListHref,
} from "../../ui/features/incoming/incomingGroupsRoute";
import {
  type IncomingFeedback,
  type IncomingMessageKey,
  type IncomingMessages,
  incomingFeedbackText,
  incomingMessages,
} from "../../ui/features/incoming/incomingReviewMessages";
import { localMatchingMessages } from "../../ui/features/incoming/localMatchingMessages";
import { GroupRevisionConflict } from "../../ui/features/local-release/localReleaseFormModel";
import { localReleaseMessages } from "../../ui/features/local-release/localReleaseMessages";
import { queryFromTags } from "../../ui/features/matching/MatchingReviewSearchView";
import type {
  MatchingScreenViewAction,
  MatchingScreenViewBoard,
  MatchingScreenViewCandidateRow,
  MatchingScreenViewPreview,
} from "../../ui/features/matching/MatchingScreenView";
import { matchingBoardMessages } from "../../ui/features/matching/matchingBoardMessages";
import { matchingLinksCopy } from "../../ui/features/matching/matchingLinksCopy";
import { matchingMessage } from "../../ui/features/matching/matchingWorkspaceMessages";
import {
  compareSourceFiles,
  sourceOrderKey,
} from "../../ui/features/matching/sourceFileOrder";
import {
  emptyTrackTagOverride,
  type TrackTagOverrideDraft,
} from "../../ui/features/matching/TrackTagOverrides";
import type { MatchingWorkspacePosition } from "../../ui/features/matching/types";
import {
  createGroupReleaseOwner,
  prepareGroupRelease,
} from "../local-release/createGroupRelease";
import { useIncomingCreationEditorData } from "../local-release/IncomingLocalReleaseCreation";
import {
  apiMatchingSources,
  isMatchingCompilation,
  matchingSourceDetails,
  matchingSourceLocation,
} from "./apiMatchingSources";
import { bindIncomingHook } from "./bindIncomingHook";
import {
  findIncomingConfirmReceipt,
  nextIncomingConfirmOrder,
  saveIncomingConfirmReceipt,
  useIncomingConfirmReceipts,
} from "./confirmReceipts";
import { incomingSavedReceiptModel } from "./IncomingSavedMatchingResult";
import {
  incomingGroupNames,
  incomingGroupNameText,
} from "./incomingGroupNames";
import { incomingGroupCountQueryKey } from "./incomingGroupsQueryKeys";
import { useLocalMatching } from "./LocalReleaseEditor";
import { useManualReleasePicker } from "./ManualReleasePicker";
import { useManualSearchPicker } from "./ManualSearchPicker";
import { matchingBoardScoresFromCandidates } from "./MatchingBoard";
import { useIncomingPublicationQueue } from "./publicationQueue";
import {
  applyAssignmentDraft,
  savedAutomaticAssignments,
} from "./savedAutomaticAssignments";
import { useIncomingGroupsPanel } from "./useIncomingGroupsPanel";

type ProposalFile = {
  file_member_id: string;
  raw_tags?: Record<string, string[] | null>;
  diagnostics?: { code: string; values?: string[] | null }[];
};
type ReviewProposal = {
  selected_release?: MatchingReviewRelease | null;
  files?: ProposalFile[];
};
type Draft = Record<string, string>;
type ManualAssignmentWithOverrides = MatchingManualAssignmentBody & {
  title_override?: string;
  artist_overrides?: string[] | null;
};
type PreviewState = { intent: string; response: MatchingManualPreview };
type ConfirmIntent = {
  groupId: string;
  generation: number;
  intent: string;
  order: number;
  body: MatchingManualConfirmBody;
};
type AuthorityIntent = {
  groupId: string;
  generation: number;
  intent: string;
  action: "automatic";
  body: MatchingReturnAutomaticBody;
};

type IncomingError = Error & {
  incomingMessageKey?: IncomingMessageKey;
  incomingHttpStatus?: number;
};

// The server uses this Problem Details type only when an authorized selected
// edition is still missing its accepted direct recording cards. Keep matching
// on the type, not on the human-readable detail.
const selectedEditionRecordingDataRequiredType =
  "urn:melotrove:matching:selected-edition-recording-data-required";
// Recording-card hydration is asynchronous in the provider worker. Poll a
// bounded number of times, then keep the exact prepare action available.
const recordingRecoveryPollIntervalMs = 500;
const recordingRecoveryPollAttempts = 60;

function waitForRecordingRecovery(ms: number) {
  return new Promise<void>((resolve) => {
    setTimeout(resolve, ms);
  });
}

function isSelectedEditionRecordingDataRequired(response: {
  data: unknown;
  status: number;
}) {
  return (
    response.status === 409 &&
    typeof response.data === "object" &&
    response.data !== null &&
    "type" in response.data &&
    response.data.type === selectedEditionRecordingDataRequiredType
  );
}

function errorText(
  reason: unknown,
  fallback: IncomingMessageKey,
): IncomingFeedback {
  const error = reason instanceof Error ? (reason as IncomingError) : undefined;
  if (error?.incomingMessageKey) {
    return {
      key: error.incomingMessageKey,
      status: error.incomingHttpStatus,
    };
  }
  return {
    key: fallback,
    raw: sharedErrorMessage(reason, "") || undefined,
  };
}

function responseError(
  response: { data: { detail?: string }; status: number },
  fallback: IncomingMessageKey,
) {
  const detail = response.data.detail;
  if (detail) return apiResponseError(response);
  const error = new Error() as IncomingError;
  error.incomingMessageKey = fallback;
  error.incomingHttpStatus = response.status;
  return error;
}

function parsedProposal(review: MatchingReview | undefined): ReviewProposal {
  if (!review?.proposal || typeof review.proposal !== "object") return {};
  return review.proposal as ReviewProposal;
}

function layoutLabel(
  release: MatchingReviewRelease,
  releases: MatchingReviewRelease[],
  copy: IncomingMessages,
) {
  const sameTitle = releases.filter((item) => item.title === release.title);
  const duplicateTitle = sameTitle.length > 1;
  const ordinal = sameTitle.indexOf(release);
  return `${release.title}${release.tracklist_complete ? "" : ` · ${copy.incompleteRelease}`}${duplicateTitle ? ` · ${copy.releaseOrdinal(ordinal + 1)}` : ""}`;
}

function positionLabel(
  position: MatchingWorkspacePosition,
  copy: IncomingMessages,
) {
  const number = position.displayed_number || `${position.position + 1}`;
  return copy.discTrack(position.medium + 1, number, position.title);
}

function previewRows(
  preview: MatchingManualPreview,
  copy: IncomingMessages,
  fileLabel: (memberId: string, index: number) => string,
) {
  const members = preview.members ?? [];
  const positions = preview.selected_release.positions ?? [];
  const memberIds = new Set(members.map((member) => member.file_member_id));
  const rows: { key: string; source: string; position?: string }[] =
    members.map((member, index) => {
      const assignment = member.assignment;
      // Confirmable assignment coordinates are already one-based. Only use
      // the layout for display metadata, not for the assignment coordinates.
      const matched = assignment
        ? positions.find(
            (item) => item.track_id === assignment.provider_track_id,
          )
        : undefined;
      return {
        key: member.file_member_id,
        source:
          member.locations?.find(Boolean) ??
          fileLabel(member.file_member_id, index),
        ...(assignment
          ? {
              position: copy.discTrack(
                assignment.medium,
                matched?.displayed_number || String(assignment.position),
                matched?.title || copy.unknown,
              ),
            }
          : {}),
      };
    });
  const omitted = [...new Set(preview.omitted_member_ids ?? [])].filter(
    (memberId) => !memberIds.has(memberId),
  );
  omitted.forEach((memberId, index) => {
    rows.push({
      key: `omitted:${memberId}`,
      source: fileLabel(memberId, members.length + index),
    });
  });
  return rows;
}

function candidateRows(
  candidates: NonNullable<MatchingReview["candidates"]>,
  releases: readonly MatchingReviewRelease[],
  memberIds: readonly string[],
  copy: IncomingMessages,
  fileLabel: (memberId: string, index: number) => string,
): MatchingScreenViewCandidateRow[] {
  const rows: MatchingScreenViewCandidateRow[] = [];
  for (const candidate of candidates) {
    const fileName = fileLabel(
      candidate.file_member_id,
      memberIds.indexOf(candidate.file_member_id),
    );
    const releaseTitle =
      releases.find(
        (item) =>
          item.release_id === candidate.release_id ||
          item.provider_release_id === candidate.release_id,
      )?.title ?? copy.releaseOutsideLayout;
    const releaseConfidence = Number.isFinite(candidate.release_confidence)
      ? candidate.release_confidence
      : copy.unknown;
    if (candidate.positions?.length) {
      for (const position of candidate.positions) {
        rows.push({
          key: `${candidate.file_member_id}:${candidate.release_id}:${position.track_id}`,
          fileName,
          releaseTitle,
          evidence: `${copy.releaseConfidence} ${releaseConfidence} · ${copy.positions} ${position.displayed_number || position.position + 1} — ${position.assignment_confidence ?? copy.unknown}`,
        });
      }
    } else {
      rows.push({
        key: `${candidate.file_member_id}-${candidate.release_id}`,
        fileName,
        releaseTitle,
        evidence: `${copy.releaseConfidence} ${releaseConfidence}`,
      });
    }
  }
  return rows;
}

function useIncomingGroupsSnapshot() {
  return useQuery({
    queryKey: getGetIncomingGroupsQueryKey(),
    queryFn: async ({ signal }) => {
      const result = await getIncomingGroups({ signal, cache: "no-store" });
      if (result.status !== 200) throw responseError(result, "loadGroupsError");
      return result.data;
    },
  });
}

export function useProductionIncomingModel(): IncomingWorkspaceData {
  const { locale } = useI18n();
  const groupsQuery = useIncomingGroupsSnapshot();
  const groups = groupsQuery.data?.groups ?? [];
  const [owner] = useState(createGroupReleaseOwner);
  const groupNames = useMemo(
    () =>
      incomingGroupNames(
        groupsQuery.data?.groups ?? [],
        groupsQuery.data?.files ?? null,
      ),
    [groupsQuery.data],
  );
  const groupsPanel = useIncomingGroupsPanel({
    snapshot: groupsQuery.data,
    groupNames,
    locale,
  });
  const list: IncomingListModel = {
    locale,
    refresh: () => void groupsQuery.refetch(),
    loading: groupsQuery.isLoading,
    error: groupsQuery.isError
      ? incomingFeedbackText(
          locale,
          errorText(groupsQuery.error, "groupsLoadError"),
        )
      : undefined,
    matchingCount: groups.length,
    groups: groupsPanel,
  };
  return {
    list,
    usePublicationData: useIncomingPublicationQueue,
    useReviewModel: useLiveReviewData.bind(null, {
      groupsQuery,
      groupNames,
      locale,
      groupsPanel,
    }),
    creationData: {
      locale,
      useCreationData: useLiveCreationData.bind(null, {
        groupsQuery,
        groupNames,
        locale,
        owner,
      }),
    },
  };
}

function useLiveCreationData(
  {
    groupsQuery,
    groupNames,
    locale,
    owner,
  }: Omit<ReviewInputs, "groupsPanel"> & {
    owner: ReturnType<typeof createGroupReleaseOwner>;
  },
  { groupId }: { groupId: string },
): IncomingCreationResult {
  const copy = incomingMessages[locale];
  const queryClient = useQueryClient();
  const group = groupsQuery.data?.groups?.find(({ id }) => id === groupId);
  const recovery = owner.recover(groupId);
  const review = useReviewQuery(groupId, Boolean(group && !recovery));
  const current = useMemo(() => {
    if (!group || review.data?.group_id !== groupId) return;
    try {
      return prepareGroupRelease(
        group,
        groupsQuery.data?.files ?? [],
        review.data.authority_revision,
        (rootId, locationId) =>
          queryClient.getQueryData<SourceLocationDetailResponse | null>(
            getGetSourceLocationQueryKey(rootId, locationId),
          ),
        locale,
      );
    } catch (error) {
      if (!(error instanceof GroupRevisionConflict)) throw error;
      return undefined;
    }
  }, [group, groupId, groupsQuery.data, review.data, queryClient, locale]);

  if (current || recovery) {
    return {
      kind: "mountedEditor",
      useEditorData: bindIncomingHook(useIncomingCreationEditorData, {
        owner,
        current,
        stale: groupsQuery.isError || review.isError,
        recovery,
        label: incomingGroupNameText(groupNames.get(groupId), locale),
      }),
    };
  }
  if (groupsQuery.isLoading || review.isLoading)
    return {
      kind: "loading",
      message: groupsQuery.isLoading
        ? copy.loadingGroups
        : copy.loadingEvaluation,
      backLabel: copy.tabMatching,
    };
  return {
    kind: "error",
    backLabel: copy.tabMatching,
    message: groupsQuery.isError
      ? incomingFeedbackText(
          locale,
          errorText(groupsQuery.error, "groupsLoadError"),
        )
      : !group
        ? copy.groupNotFound
        : review.isError
          ? copy.loadReviewError
          : localReleaseMessages[locale].groupNotReady,
  };
}

type ReviewInputs = {
  groupsQuery: ReturnType<typeof useIncomingGroupsSnapshot>;
  groupNames: ReturnType<typeof incomingGroupNames>;
  locale: Parameters<typeof incomingFeedbackText>[0];
  groupsPanel: IncomingListModel["groups"];
};

function useReviewQuery(groupId: string, enabled: boolean) {
  return useQuery({
    queryKey: getGetIncomingGroupMatchingQueryKey(groupId),
    queryFn: async ({ signal }) => {
      const result = await getIncomingGroupMatching(groupId, {
        signal,
        cache: "no-store",
      });
      if (result.status !== 200) throw responseError(result, "loadReviewError");
      return result.data;
    },
    enabled,
  });
}

function useLiveReviewData(
  inputs: ReviewInputs,
  {
    groupId,
    readEvaluation,
  }: Pick<IncomingReviewRequest, "groupId" | "readEvaluation">,
): IncomingReviewData {
  const group = inputs.groupsQuery.data?.groups?.find(
    (candidate) => candidate.id === groupId,
  );
  // Closed reviews retain their cached layout, but not a live reader.
  const reviewQuery = useReviewQuery(groupId, readEvaluation && Boolean(group));
  const review =
    group && reviewQuery.data?.group_id === groupId
      ? reviewQuery.data
      : undefined;
  return {
    releaseSelection: review
      ? {
          savedReleaseId:
            parsedProposal(review).selected_release?.provider_release_id ?? "",
          availableReleaseIds: (review.releases ?? []).map(
            ({ provider_release_id }) => provider_release_id,
          ),
        }
      : undefined,
    useModel: useLiveMatchingReview.bind(null, {
      ...inputs,
      reviewQuery,
      review,
    }),
  };
}

function useLiveMatchingReview(
  {
    groupsQuery,
    groupNames,
    locale,
    groupsPanel,
    reviewQuery,
    review,
  }: ReviewInputs & {
    reviewQuery: ReturnType<typeof useReviewQuery>;
    review?: MatchingReview;
  },
  {
    groupId,
    routeReleaseId,
    selectedReleaseId,
    localReleaseId: preferredLocalReleaseId,
    prepareReleaseId,
    visible: matchingActive,
    readEvaluation,
    creationHref,
    inspection: { memberId: inspectedMemberId, trackId: inspectedTrackId },
    onInspectSource,
    onSelectGroup,
    onSelectEdition,
  }: IncomingReviewRequest,
): IncomingReviewModel {
  const queryClient = useQueryClient();
  const receipts = useIncomingConfirmReceipts();
  const copy = incomingMessages[locale];
  const linkCopy = matchingLinksCopy[locale];
  const localMatchingCopy = localMatchingMessages[locale];
  const boardCopy = matchingBoardMessages[locale];
  const localMode = Boolean(preferredLocalReleaseId);
  const activeLocalReleaseRef = useRef(preferredLocalReleaseId);
  activeLocalReleaseRef.current = readEvaluation
    ? preferredLocalReleaseId
    : undefined;
  const groups = groupsQuery.data?.groups ?? [];
  const group = groups.find((candidate) => candidate.id === groupId);
  const [preparedReleaseMBID, setPreparedReleaseMBID] = useState("");
  const [requestedRelease, setRequestedRelease] = useState<{
    groupId: string;
    id: string;
    sequence: number;
  }>();
  const [preparingRelease, setPreparingRelease] = useState(false);
  const [deselectedScope, setDeselectedScope] = useState<string>();
  const preparationRoute = useRef("");
  const preparationSequence = useRef(0);
  const onPreparationPendingChange = useCallback((pending: boolean) => {
    if (pending) preparationRoute.current = window.location.hash;
    setPreparingRelease(pending);
  }, []);
  const [drafts, setDrafts] = useState<Record<string, Draft>>({});
  const [tagOverrideDrafts, setTagOverrideDrafts] = useState<
    Record<string, Record<string, TrackTagOverrideDraft>>
  >({});
  const [preview, setPreview] = useState<PreviewState>();
  const [confirmIntent, setConfirmIntent] = useState<ConfirmIntent>();
  const [error, setError] = useState<IncomingFeedback | null>(null);
  const [notice, setNotice] = useState<IncomingFeedback | null>(null);
  const [authorityNotice, setAuthorityNotice] =
    useState<IncomingFeedback | null>(null);
  const [authorityIntent, setAuthorityIntent] = useState<AuthorityIntent>();
  const [pendingRequest, setPendingRequest] = useState<{
    id: number;
    groupId: string;
    scope: string;
  }>();
  const [recordingRecoveryRequest, setRecordingRecoveryRequest] = useState<{
    id: number;
    scope: string;
  }>();
  const generation = useRef(0);
  const scopeRef = useRef({ groupId: "", releaseId: "", generation: 0 });
  const evaluationRevisionRef = useRef("");
  const requestId = useRef(0);
  const observedEvaluation = useRef<MatchingReview | undefined>(undefined);
  const authorityRevisionByGroup = useRef(new Map<string, number>());

  function scopeIdentity() {
    const scope = scopeRef.current;
    return `${scope.groupId}:${scope.releaseId}:${scope.generation}:${evaluationRevisionRef.current}`;
  }

  const recordingRecoveryPending =
    recordingRecoveryRequest?.scope === scopeIdentity();

  function invalidateIntent() {
    generation.current += 1;
    scopeRef.current = {
      groupId,
      releaseId: selectedReleaseId,
      generation: generation.current,
    };
    setPendingRequest(undefined);
  }

  const invalidateReleaseIntent = useCallback(
    (nextReleaseId: string) => {
      generation.current += 1;
      scopeRef.current = {
        groupId,
        releaseId: nextReleaseId,
        generation: generation.current,
      };
      setPreview(undefined);
      setConfirmIntent(undefined);
      setNotice(null);
      setError(null);
    },
    [groupId],
  );

  useLayoutEffect(() => {
    if (scopeRef.current.groupId === groupId) {
      if (scopeRef.current.releaseId !== selectedReleaseId)
        invalidateReleaseIntent(selectedReleaseId);
      return;
    }
    generation.current += 1;
    scopeRef.current = {
      groupId,
      releaseId: selectedReleaseId,
      generation: generation.current,
    };
    setPreparedReleaseMBID("");
    setRequestedRelease(undefined);
    setPreparingRelease(false);
    setPreview(undefined);
    setConfirmIntent(undefined);
    setAuthorityIntent(undefined);
    setAuthorityNotice(null);
  }, [groupId, invalidateReleaseIntent, selectedReleaseId]);
  evaluationRevisionRef.current = review?.evaluation_revision ?? "";
  const proposal = parsedProposal(review);
  const automaticHistory = review?.automatic_history;
  const releases = review?.releases ?? [];
  const savedSelectedId = proposal.selected_release?.provider_release_id ?? "";

  useEffect(() => {
    if (!groupId || review?.group_id !== groupId) return;
    const previousRevision = authorityRevisionByGroup.current.get(groupId);
    authorityRevisionByGroup.current.set(groupId, review.authority_revision);
    if (
      previousRevision === undefined ||
      previousRevision === review.authority_revision
    )
      return;

    generation.current += 1;
    scopeRef.current = {
      groupId,
      releaseId: selectedReleaseId,
      generation: generation.current,
    };
    setPendingRequest(undefined);
    setPreview(undefined);
    setConfirmIntent(undefined);
    setAuthorityIntent(undefined);
  }, [groupId, review, selectedReleaseId]);

  // A same-group evaluation revision replaced by a later live read invalidates
  // a preview and its confirmation retry: both belong to the revision that
  // produced their digest. Drafts stay intact and pending responses are fenced
  // by the revision embedded in the request scope.
  useEffect(() => {
    if (!groupId || review?.group_id !== groupId) return;
    const previous = observedEvaluation.current;
    observedEvaluation.current = review;
    if (
      previous?.group_id !== groupId ||
      previous.evaluation_revision === review.evaluation_revision
    )
      return;
    setPreview(undefined);
    setConfirmIntent(undefined);
    const editedRelease = (item: MatchingReview) =>
      item.releases?.find(
        (candidate) => candidate.provider_release_id === selectedReleaseId,
      );
    const oldPositions = editedRelease(previous)?.positions ?? [];
    const newPositions = editedRelease(review)?.positions ?? [];
    const key = `${groupId}:${selectedReleaseId}`;
    const editedTracks = [
      ...Object.values(drafts[key] ?? {}).filter(Boolean),
      ...Object.keys(tagOverrideDrafts[key] ?? {}),
    ];
    if (
      editedTracks.some((id) => {
        const oldPosition = oldPositions.find((item) => item.track_id === id);
        const newPosition = newPositions.find((item) => item.track_id === id);
        return (
          oldPosition &&
          (!newPosition ||
            oldPosition.medium !== newPosition.medium ||
            oldPosition.position !== newPosition.position)
        );
      })
    )
      setNotice({ key: "draftTargetsChanged" });
  }, [drafts, groupId, review, selectedReleaseId, tagOverrideDrafts]);

  const preparedEdition =
    preparedReleaseMBID && groupId
      ? releases.find((item) => item.release_id === preparedReleaseMBID)
      : undefined;

  const release = releases.find(
    (candidate) => candidate.provider_release_id === selectedReleaseId,
  );
  const receiptReleaseId = routeReleaseId || release?.provider_release_id;
  const receipt =
    !localMode && !prepareReleaseId
      ? findIncomingConfirmReceipt(
          receipts,
          "manual",
          groupId,
          receiptReleaseId,
        )
      : undefined;
  const localReceipt = preferredLocalReleaseId
    ? findIncomingConfirmReceipt(
        receipts,
        "local",
        groupId,
        preferredLocalReleaseId,
      )
    : undefined;
  const draftKey = `${groupId}:${selectedReleaseId}`;
  const savedAssignments = useMemo(
    () => savedAutomaticAssignments(review, selectedReleaseId),
    [review, selectedReleaseId],
  );
  const assignmentsByMember = useMemo(
    () =>
      applyAssignmentDraft(
        savedAssignments,
        drafts[draftKey],
        new Set(release?.positions?.map((item) => item.track_id)),
      ),
    [drafts, draftKey, release, savedAssignments],
  );
  const tagOverridesByTrack = tagOverrideDrafts[draftKey] ?? {};
  const files = groupsQuery.data?.files ?? [];
  function invalidateMatching(originGroupId: string) {
    return Promise.all([
      queryClient.invalidateQueries({
        queryKey: getGetIncomingGroupsQueryKey(),
        exact: true,
      }),
      queryClient.invalidateQueries({ queryKey: incomingGroupCountQueryKey() }),
      queryClient.invalidateQueries({
        queryKey: getGetIncomingGroupMatchingQueryKey(originGroupId),
      }),
    ]);
  }
  const local = useLocalMatching({
    group,
    files,
    authorityRevision: review?.authority_revision,
    // The outlet retains the selector while hidden, but that is not another
    // request to load catalog data for a closed review.
    preferredReleaseId: readEvaluation ? preferredLocalReleaseId : undefined,
    onConfirmed: async (result, order, requestId, assignments) => {
      saveIncomingConfirmReceipt(queryClient, {
        kind: "local",
        order,
        groupId: result.group_id,
        releaseId: result.provider_release_id,
        requestId,
        response: result,
        assignments,
      });
      if (
        scopeRef.current.groupId === result.group_id &&
        activeLocalReleaseRef.current === result.provider_release_id
      ) {
        invalidateIntent();
        setPreview(undefined);
        setConfirmIntent(undefined);
        setAuthorityIntent(undefined);
      }
      await invalidateMatching(result.group_id);
    },
  });
  const groupFiles = useMemo(() => {
    const ids = new Set(group?.members ?? []);
    return files.filter((file) => ids.has(file.variant_id));
  }, [files, group]);
  const groupMembers = group?.members ?? [];
  const memberIds =
    review?.evaluated && review.members?.length
      ? review.members.filter((id) => groupMembers.includes(id))
      : groupMembers;
  const proposalFiles = new Map(
    (proposal.files ?? []).map((file) => [file.file_member_id, file]),
  );
  const { label: fileLabel, sources: boardSources } = apiMatchingSources(
    memberIds,
    groupFiles,
    proposalFiles,
    copy.file,
  );
  const workspaceMembers = localMode ? (group?.members ?? []) : memberIds;
  const workspaceSources = localMode
    ? apiMatchingSources(workspaceMembers, groupFiles, new Map(), copy.file)
        .sources
    : boardSources;
  const localWorkspaceRelease = useMemo(() => {
    if (!local.workspaceRelease) return undefined;
    const tracks = new Map(local.tracks.map((track) => [track.id, track]));
    return {
      ...local.workspaceRelease,
      positions: local.workspaceRelease.positions?.map((position) => {
        const track = tracks.get(position.track_id);
        return {
          ...position,
          durationMs:
            track?.duration_override_ms ??
            track?.recording_duration_ms ??
            undefined,
        };
      }),
    };
  }, [local.tracks, local.workspaceRelease]);
  const workspaceRelease = localMode ? localWorkspaceRelease : release;
  const workspaceAssignments = localMode
    ? local.assignments
    : assignmentsByMember;
  const selectionScope = JSON.stringify([
    groupId,
    localMode,
    preferredLocalReleaseId ?? selectedReleaseId,
  ]);
  useLayoutEffect(() => {
    setDeselectedScope((scope) =>
      scope === selectionScope ? scope : undefined,
    );
  }, [selectionScope]);
  const sourceDeselected = deselectedScope === selectionScope;
  const compilation = isMatchingCompilation(workspaceSources);
  const selectedSource =
    workspaceSources.find((source) => source.id === inspectedMemberId) ??
    (() => {
      const collator = new Intl.Collator(locale, {
        numeric: true,
        sensitivity: "base",
      });
      return workspaceSources.reduce<
        (typeof workspaceSources)[number] | undefined
      >(
        (first, file) =>
          !first ||
          compareSourceFiles(
            sourceOrderKey(file),
            sourceOrderKey(first),
            "track",
            collator,
          ) < 0
            ? file
            : first,
        undefined,
      );
    })();
  const filesById = new Map(groupFiles.map((file) => [file.variant_id, file]));
  const inspectedFile = selectedSource
    ? filesById.get(selectedSource.id)
    : undefined;
  const selectedLocation = matchingSourceLocation(inspectedFile);
  const rootId = selectedLocation?.root_id ?? "";
  const locationId = selectedLocation?.location_id ?? "";
  const analysisQuery = useQuery({
    queryKey: getGetSourceLocationQueryKey(rootId, locationId),
    queryFn: async ({ signal }) => {
      const response = await getSourceLocation(rootId, locationId, { signal });
      return response.status === 200 ? response.data : null;
    },
    enabled: matchingActive && Boolean(rootId && locationId),
  });
  const locationAnalysis = analysisQuery.data;
  const sourceAnalysis =
    !analysisQuery.isPlaceholderData &&
    locationAnalysis &&
    (!locationAnalysis.media_variant_id ||
      locationAnalysis.media_variant_id === selectedSource?.id)
      ? locationAnalysis
      : undefined;
  const inspectedSource = selectedSource
    ? matchingSourceDetails(selectedSource, selectedLocation, sourceAnalysis)
    : undefined;
  // Keep durations of previously inspected files without fetching the entire group.
  const railSources = workspaceSources.map((source) => {
    if (source.id === inspectedSource?.id) return inspectedSource;
    const location = matchingSourceLocation(filesById.get(source.id));
    if (!location?.root_id || !location.location_id) return source;
    const cached =
      queryClient.getQueryData<SourceLocationDetailResponse | null>(
        getGetSourceLocationQueryKey(location.root_id, location.location_id),
      );
    if (
      !cached ||
      (cached.media_variant_id && cached.media_variant_id !== source.id)
    )
      return source;
    return matchingSourceDetails(source, location, cached);
  });
  function inspectSource(id: string) {
    setDeselectedScope(undefined);
    onInspectSource(id);
  }
  function assignWorkspaceFile(memberId: string, trackId: string) {
    if (!localMode) return false;
    if (
      workspaceBusy ||
      local.pending ||
      !workspaceMembers.includes(memberId) ||
      (trackId &&
        !workspaceRelease?.positions?.some(
          (track) => track.track_id === trackId,
        ))
    )
      return false;
    if (trackId && workspaceAssignments[memberId] === trackId) return false;
    local.assign(memberId, trackId);
    return true;
  }
  const savedScores = release
    ? matchingBoardScoresFromCandidates(review?.candidates, release)
    : {};
  const intentPayload = useMemo(() => {
    if (!review?.evaluation_revision || !release) return "";
    const assignments: ManualAssignmentWithOverrides[] = memberIds.flatMap(
      (memberId) => {
        const trackId = assignmentsByMember[memberId];
        const position = release.positions?.find(
          (item) => item.track_id === trackId,
        );
        if (!trackId || !position) return [];
        const override = tagOverridesByTrack[position.track_id];
        return [
          {
            file_member_id: memberId,
            provider_track_id: position.track_id,
            medium: position.medium + 1,
            position: position.position + 1,
            ...(override?.title.enabled
              ? { title_override: override.title.value }
              : {}),
            ...(override?.artists.enabled
              ? {
                  artist_overrides: override.artists.values.map(
                    (artist) => artist.name,
                  ),
                }
              : {}),
          },
        ];
      },
    );
    return JSON.stringify({
      expected_evaluation_revision: review.evaluation_revision,
      provider_release_id: release.provider_release_id,
      assignments,
    });
  }, [
    assignmentsByMember,
    memberIds,
    release,
    review?.evaluation_revision,
    tagOverridesByTrack,
  ]);
  const intent = useMemo(() => {
    if (!intentPayload) return undefined;
    return JSON.parse(intentPayload) as {
      expected_evaluation_revision: string;
      provider_release_id: string;
      assignments: MatchingManualAssignmentBody[];
    };
  }, [intentPayload]);
  const currentPreview =
    preview?.intent === intentPayload ? preview.response : undefined;
  const savedReceipt = localMode
    ? local.previewResult
      ? undefined
      : localReceipt
    : currentPreview
      ? undefined
      : receipt;
  const confirmedMemberIds = new Set(
    savedReceipt?.response.confirmed_sources?.map((row) => row.file_member_id),
  );
  const canContinueMatching =
    !groupsQuery.isFetching &&
    !reviewQuery.isFetching &&
    groupMembers.length > 0 &&
    groupMembers.every((id) => !confirmedMemberIds.has(id));

  const currentRetryIntent =
    confirmIntent?.groupId === groupId &&
    confirmIntent.generation === scopeRef.current.generation &&
    confirmIntent.intent === intentPayload
      ? confirmIntent
      : undefined;
  const busy = pendingRequest?.scope === scopeIdentity();
  const currentAuthorityIntent =
    authorityIntent?.groupId === groupId &&
    authorityIntent.generation === scopeRef.current.generation &&
    authorityIntent.intent ===
      `${group?.revision ?? ""}:${review?.authority_revision ?? -1}:${authorityIntent.action}`
      ? authorityIntent
      : undefined;
  const authorityBusy =
    pendingRequest?.scope ===
    `authority:${groupId}:${scopeRef.current.generation}`;
  // Group-scoped in-flight identity: independent of intent generation, so a
  // same-group request keeps draft controls locked even if the scope drifts.
  const sameGroupInFlight =
    (pendingRequest !== undefined && pendingRequest.groupId === groupId) ||
    Boolean(local.busy);
  const workspaceBusy = sameGroupInFlight || preparingRelease;
  const releaseSelectionLocked =
    workspaceBusy || local.pending || Boolean(currentRetryIntent);

  function authorityScope() {
    const scope = scopeRef.current;
    return `authority:${scope.groupId}:${scope.generation}`;
  }

  async function performAuthorityAction() {
    if (!group || !review || releaseSelectionLocked) return;
    const action = "automatic" as const;
    const actionIntent = `${group.revision}:${review.authority_revision}:${action}`;
    const preserved =
      currentAuthorityIntent?.action === action
        ? currentAuthorityIntent
        : {
            groupId,
            generation: scopeRef.current.generation,
            intent: actionIntent,
            action,
            body: {
              expected_group_revision: group.revision,
              expected_authority_revision: review.authority_revision,
              request_id: createUUID(),
            } satisfies MatchingReturnAutomaticBody,
          };
    const requestScope = authorityScope();
    const activeRequest = ++requestId.current;
    setAuthorityIntent(preserved);
    setPendingRequest({ id: activeRequest, groupId, scope: requestScope });
    setError(null);
    setNotice(null);
    setAuthorityNotice(null);
    try {
      const response = await returnIncomingGroupMatchingToAutomatic(
        groupId,
        preserved.body,
      );
      if (requestScope !== authorityScope()) return;
      if (response.status !== 200) {
        if (response.status === 409) {
          invalidateIntent();
          setAuthorityIntent(undefined);
          setPreview(undefined);
          setConfirmIntent(undefined);
          setError({ key: "authorityConflict", refresh: "authority" });
          void Promise.all([
            groupsQuery.refetch(),
            reviewQuery.refetch(),
          ]).catch(() => undefined);
          return;
        }
        throw responseError(response, "authorityError");
      }
      generation.current += 1;
      scopeRef.current = {
        groupId,
        releaseId: selectedReleaseId,
        generation: generation.current,
      };
      setAuthorityIntent(undefined);
      setPreview(undefined);
      setConfirmIntent(undefined);
      setPendingRequest(undefined);
      setAuthorityNotice({ key: "authoritySavedNotice" });
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: getGetIncomingGroupsQueryKey(),
        }),
        queryClient.invalidateQueries({
          queryKey: getGetIncomingGroupMatchingQueryKey(groupId),
        }),
      ]);
    } catch (reason) {
      if (requestScope === authorityScope())
        setError(errorText(reason, "authorityError"));
    } finally {
      setPendingRequest((current) =>
        current?.id === activeRequest ? undefined : current,
      );
    }
  }

  function changeRelease(nextReleaseId: string) {
    if (
      releaseSelectionLocked ||
      !releases.some((item) => item.provider_release_id === nextReleaseId)
    )
      return;
    invalidateReleaseIntent(nextReleaseId);
    onSelectEdition({ kind: "provider", id: nextReleaseId });
  }

  function assign(memberId: string, trackId: string) {
    if (sameGroupInFlight || !review?.evaluation_revision || !release) return;
    if (!memberIds.includes(memberId)) return;
    if (
      trackId &&
      !(release.positions ?? []).some(
        (position) => position.track_id === trackId,
      )
    )
      return;
    invalidateIntent();
    // Record every explicit decision as a patch over the saved solver work,
    // including a value that currently equals the baseline. A later solver
    // revision must not silently reinterpret an explicit edit as "automatic".
    setDrafts((current) => ({
      ...current,
      [draftKey]: { ...(current[draftKey] ?? {}), [memberId]: trackId },
    }));
    setPreview(undefined);
    setConfirmIntent(undefined);
    setNotice(null);
    setError(null);
  }

  function updateTrackTagOverride(
    trackId: string,
    override: TrackTagOverrideDraft,
  ) {
    if (sameGroupInFlight) return;
    invalidateIntent();
    setTagOverrideDrafts((current) => ({
      ...current,
      [draftKey]: { ...(current[draftKey] ?? {}), [trackId]: override },
    }));
    setPreview(undefined);
    setConfirmIntent(undefined);
    setNotice(null);
    setError(null);
  }

  async function createPreview() {
    if (sameGroupInFlight || !intent || !groupId) return;
    const requestScope = scopeIdentity();
    const activeRequest = ++requestId.current;
    setPendingRequest({ id: activeRequest, groupId, scope: requestScope });
    setError(null);
    setNotice(null);
    try {
      const response = await previewIncomingGroupManualMatching(
        groupId,
        intent,
      );
      if (requestScope !== scopeIdentity()) return;
      if (response.status !== 200) {
        if (isSelectedEditionRecordingDataRequired(response)) {
          setError({ key: "selectedEditionRecordingDataRequired" });
          return;
        }
        throw responseError(response, "previewError");
      }
      setPreview({ intent: intentPayload, response: response.data });
      setConfirmIntent(undefined);
    } catch (reason) {
      if (requestScope === scopeIdentity())
        setError(errorText(reason, "previewError"));
    } finally {
      setPendingRequest((current) =>
        current?.id === activeRequest ? undefined : current,
      );
    }
  }

  async function loadSelectedEditionRecordings() {
    if (recordingRecoveryPending || sameGroupInFlight || !intent || !groupId)
      return;
    const body = {
      expected_evaluation_revision: intent.expected_evaluation_revision,
      provider_release_id: intent.provider_release_id,
    };
    const requestScope = scopeIdentity();
    const activeRequest = ++requestId.current;
    setRecordingRecoveryRequest({ id: activeRequest, scope: requestScope });
    setError(null);
    setNotice(null);
    try {
      const readiness =
        await prepareIncomingGroupMatchingSelectedEditionRecordings(
          groupId,
          body,
        );
      if (requestScope !== scopeIdentity()) return;
      if (readiness.status !== 200) {
        if (isSelectedEditionRecordingDataRequired(readiness)) {
          setError({ key: "selectedEditionRecordingDataRequired" });
          return;
        }
        if (readiness.status === 409) {
          setError({ key: "confirmConflict", refresh: "evaluation" });
          return;
        }
        throw responseError(readiness, "selectedEditionRecordingDataError");
      }
      let state = readiness.data.state;
      for (
        let attempt = 0;
        state === "pending" && attempt < recordingRecoveryPollAttempts;
        attempt += 1
      ) {
        await waitForRecordingRecovery(recordingRecoveryPollIntervalMs);
        if (requestScope !== scopeIdentity()) return;
        const polled = await getIncomingGroupMatchingSelectedEditionRecordings(
          groupId,
          body,
        );
        if (requestScope !== scopeIdentity()) return;
        if (polled.status !== 200) {
          if (isSelectedEditionRecordingDataRequired(polled)) {
            setError({ key: "selectedEditionRecordingDataRequired" });
            return;
          }
          if (polled.status === 409) {
            setError({ key: "confirmConflict", refresh: "evaluation" });
            return;
          }
          throw responseError(polled, "selectedEditionRecordingDataError");
        }
        state = polled.data.state;
      }
      if (state === "ready") {
        await createPreview();
        return;
      }
      // Incomplete (or still pending after the bounded poll) keeps the exact
      // prepare action available for another attempt.
      setError({ key: "selectedEditionRecordingDataIncomplete" });
    } catch (reason) {
      if (requestScope === scopeIdentity())
        setError(errorText(reason, "selectedEditionRecordingDataError"));
    } finally {
      setRecordingRecoveryRequest((current) =>
        current?.id === activeRequest ? undefined : current,
      );
    }
  }

  async function confirm() {
    if (
      sameGroupInFlight ||
      recordingRecoveryPending ||
      !intent ||
      !groupId ||
      !currentPreview
    )
      return;
    const preserved = currentRetryIntent ?? {
      groupId,
      generation: scopeRef.current.generation,
      intent: intentPayload,
      order: nextIncomingConfirmOrder(),
      body: {
        ...intent,
        preview_digest: currentPreview.preview_digest,
        request_id: createUUID(),
      },
    };
    const requestScope = scopeIdentity();
    const activeRequest = ++requestId.current;
    setConfirmIntent(preserved);
    setPendingRequest({ id: activeRequest, groupId, scope: requestScope });
    setError(null);
    setNotice(null);
    try {
      const response = await confirmIncomingGroupManualMatching(
        preserved.groupId,
        preserved.body,
      );
      if (response.status !== 200) {
        if (requestScope !== scopeIdentity()) return;
        if (isSelectedEditionRecordingDataRequired(response)) {
          setPreview(undefined);
          setConfirmIntent(undefined);
          setError({ key: "selectedEditionRecordingDataRequired" });
          return;
        }
        if (response.status === 409) {
          setError({ key: "confirmConflict", refresh: "evaluation" });
          return;
        }
        throw responseError(response, "confirmError");
      }
      if (
        response.data.group_id !== preserved.groupId ||
        response.data.provider_release_id !== preserved.body.provider_release_id
      ) {
        if (requestScope === scopeIdentity()) setError({ key: "confirmError" });
        return;
      }
      saveIncomingConfirmReceipt(queryClient, {
        kind: "manual",
        order: preserved.order,
        groupId: preserved.groupId,
        releaseId: preserved.body.provider_release_id,
        requestId: preserved.body.request_id,
        response: response.data,
        omittedFileLabels: Object.fromEntries(
          (response.data.omitted_member_ids ?? []).map((memberId) => [
            memberId,
            fileLabel(memberId, memberIds.indexOf(memberId)),
          ]),
        ),
      });
      if (requestScope === scopeIdentity()) {
        setPreview(undefined);
        setConfirmIntent(undefined);
        setNotice({ key: "confirmNotice" });
      }
      await invalidateMatching(preserved.groupId);
    } catch (reason) {
      if (requestScope === scopeIdentity())
        setError(errorText(reason, "confirmError"));
    } finally {
      setPendingRequest((current) =>
        current?.id === activeRequest ? undefined : current,
      );
    }
  }

  async function reloadReview() {
    const requestScope = scopeIdentity();
    setError(null);
    await reviewQuery.refetch();
    if (requestScope !== scopeIdentity()) return;
    setPreview(undefined);
    setConfirmIntent(undefined);
    setNotice({ key: "refreshNotice" });
  }

  const inspectedPosition: MatchingWorkspacePosition | undefined =
    workspaceRelease?.positions?.find(
      (position) => position.track_id === inspectedTrackId,
    );
  const inspectedCandidate =
    !localMode && inspectedSource && release
      ? review?.candidates?.find(
          (candidate) =>
            candidate.file_member_id === inspectedSource.id &&
            (candidate.release_id === release.release_id ||
              candidate.release_id === release.provider_release_id),
        )
      : undefined;

  const groupTitle = group
    ? incomingGroupNameText(groupNames.get(group.id), locale)
    : undefined;
  const matchingHeading = {
    backHref: group
      ? incomingGroupsListHref([groupId])
      : incomingGroupsListHref(),
    backLabel: copy.backToGroups,
    title: groupTitle
      ? `${copy.tabMatching} · ${groupTitle}`
      : copy.tabMatching,
    shortTitle: groupTitle,
    id: "incoming-matching-title",
  };
  const navigationRows = groupsPanel?.rows ?? groups;
  const groupIndex = navigationRows.findIndex(({ id }) => id === groupId);
  const groupHrefAt = (offset: number) => {
    const neighbor = navigationRows[groupIndex + offset];
    return neighbor ? incomingGroupMatchingHref(neighbor.id) : undefined;
  };
  const edition = localMode ? local.release?.edition : undefined;
  const selectedEdition = workspaceRelease
    ? {
        title: workspaceRelease.title,
        detail: [
          localMode ? local.release?.artist_credit : "MusicBrainz",
          edition?.release_date,
          edition?.country,
          edition?.format,
          localMode ? matchingMessage(locale, "localOrder") : undefined,
          boardCopy.positionCount(workspaceRelease.positions?.length ?? 0),
          workspaceRelease.tracklist_complete === false
            ? boardCopy.incompleteTrackList
            : undefined,
        ]
          .filter(Boolean)
          .join(" · "),
      }
    : undefined;

  const matchingBoardModel: MatchingScreenViewBoard | null = workspaceRelease
    ? {
        groupId,
        release: workspaceRelease,
        members: workspaceMembers,
        sources: railSources,
        assignments: workspaceAssignments,
        automaticAssignments: localMode ? undefined : savedAssignments,
        savedScores: localMode ? undefined : savedScores,
        disabled: workspaceBusy || (localMode && local.pending),
        selectedSourceId: sourceDeselected
          ? null
          : (selectedSource?.id ?? null),
        onSelectedSourceChange: (id) =>
          setDeselectedScope(id === null ? selectionScope : undefined),
        inspectedTrackId: inspectedPosition?.track_id,
        locale,
        onAssign: assign,
        onUnassign: (memberId: string) => assign(memberId, ""),
        positionTagOverrides: localMode
          ? undefined
          : Object.fromEntries(
              (workspaceRelease.positions ?? []).map((position) => [
                position.track_id,
                {
                  title: positionLabel(position, copy),
                  override:
                    tagOverridesByTrack[position.track_id] ??
                    emptyTrackTagOverride(),
                  disabled: busy || authorityBusy || sameGroupInFlight,
                  onChange: (override: TrackTagOverrideDraft) =>
                    updateTrackTagOverride(position.track_id, override),
                },
              ]),
            ),
      }
    : null;

  const sourceReviewModel = {
    heading: copy.sourceFilesHeading,
    loading:
      local.status === "loading" ? localMatchingCopy.loadingTracks : undefined,
    retry:
      local.status === "error"
        ? { label: copy.retryReading, onPress: () => void local.read() }
        : undefined,
    sources: railSources,
    emptyText: copy.noFilesInGroup,
    onSelect: inspectSource,
  };

  const reviewSelectionModel =
    review?.evaluated && review.proposal_available && releases.length > 0
      ? {
          releaseSelection: {
            heading: copy.savedEvaluation,
            label: copy.releaseSelectionLabel,
            disabled: releaseSelectionLocked,
            value: localMode ? "" : (release?.provider_release_id ?? ""),
            placeholder: copy.chooseRelease,
            options: releases.map((item) => ({
              value: item.provider_release_id,
              label: layoutLabel(item, releases, copy),
            })),
            onChange: (value: string) => changeRelease(value),
            savedText:
              !localMode &&
              savedSelectedId &&
              selectedReleaseId === savedSelectedId
                ? copy.savedRelease
                : undefined,
          },
          candidates: {
            heading: copy.savedCandidatesHeading,
            rows: candidateRows(
              review.candidates ?? [],
              releases,
              memberIds,
              copy,
              fileLabel,
            ),
          },
        }
      : undefined;

  const evaluationModel = {
    loading: reviewQuery.isLoading ? copy.loadingEvaluation : undefined,
    error: reviewQuery.isError
      ? {
          text: incomingFeedbackText(
            locale,
            errorText(reviewQuery.error, "loadReviewError"),
          ),
          retry: {
            label: copy.retryReading,
            disabled: sameGroupInFlight,
            onPress: () => {
              void reviewQuery.refetch();
            },
          },
        }
      : undefined,
    unavailable:
      review?.evaluated && !review.proposal_available
        ? copy.proposalUnavailable
        : undefined,
  };

  const authorityModel =
    review &&
    (review.authority_mode === "manual" ||
      authorityNotice ||
      error?.refresh === "authority")
      ? {
          heading: copy.authorityHeading,
          mode:
            review.authority_mode === "manual"
              ? copy.manualMatching
              : undefined,
          notice: authorityNotice
            ? incomingFeedbackText(locale, authorityNotice)
            : undefined,
          returnToAutomatic:
            review.authority_mode === "manual"
              ? {
                  label:
                    currentAuthorityIntent?.action === "automatic"
                      ? copy.retryReturnAutomatic
                      : copy.returnAutomatic,
                  disabled: workspaceBusy,
                  onPress: () => void performAuthorityAction(),
                }
              : undefined,
          refresh:
            error?.refresh === "authority"
              ? {
                  label: copy.refreshAuthority,
                  disabled: sameGroupInFlight,
                  onPress: () => {
                    setAuthorityIntent(undefined);
                    void Promise.all([
                      groupsQuery.refetch(),
                      reviewQuery.refetch(),
                    ]);
                  },
                }
              : undefined,
        }
      : undefined;

  const inspectorButtons: MatchingScreenViewAction[] = [];
  if (localMode && workspaceRelease) {
    if (local.pending && local.release && !local.previewResult) {
      inspectorButtons.push({
        label: copy.retryConfirmation,
        disabled: workspaceBusy || !local.canConfirm,
        onPress: () => void local.confirm(),
      });
    }
  } else if (!localMode) {
    if (
      recordingRecoveryPending ||
      error?.key === "selectedEditionRecordingDataRequired" ||
      error?.key === "selectedEditionRecordingDataIncomplete" ||
      error?.key === "selectedEditionRecordingDataError"
    ) {
      inspectorButtons.push({
        label: recordingRecoveryPending
          ? copy.loadSelectedEditionRecordingsPending
          : copy.loadSelectedEditionRecordings,
        disabled: sameGroupInFlight || recordingRecoveryPending,
        onPress: () => void loadSelectedEditionRecordings(),
      });
    }
    if (error?.refresh === "evaluation") {
      inspectorButtons.push({
        label: copy.refreshEvaluation,
        disabled: sameGroupInFlight,
        onPress: () => void reloadReview(),
      });
    }
  }

  const inspectorActions = {
    ariaLabel: copy.assignmentActions,
    error: localMode
      ? local.error
      : error
        ? incomingFeedbackText(locale, error)
        : undefined,
    notice: localMode
      ? local.notice
        ? localMatchingCopy.notice(local.notice)
        : undefined
      : notice
        ? incomingFeedbackText(locale, notice)
        : undefined,
    stale: localMode && local.stale ? localMatchingCopy.staleNotice : undefined,
    buttons: inspectorButtons,
  };
  const inspectorModel = {
    ariaLabel: copy.inspectorLabel,
    title: copy.inspectorLabel,
    context: inspectedPosition
      ? positionLabel(inspectedPosition, copy)
      : undefined,
    source: inspectedSource,
    evidence:
      inspectedPosition && inspectedSource
        ? {
            position: inspectedPosition,
            rawTags: localMode
              ? undefined
              : proposalFiles.get(inspectedSource.id)?.raw_tags,
            displayTags: inspectedSource.displayTags,
            candidate: inspectedCandidate,
          }
        : null,
    emptyText: copy.inspectAssignment,
    actions:
      inspectorButtons.length ||
      inspectorActions.error ||
      inspectorActions.notice ||
      inspectorActions.stale
        ? inspectorActions
        : undefined,
  };

  const localPreviewModel: MatchingScreenViewPreview | null =
    group && localMode && local.previewResult
      ? {
          heading: linkCopy.preview,
          releaseTitle: local.previewResult.release_title,
          summary: [
            linkCopy.assignedFiles(
              local.previewResult.sources?.filter(
                ({ file_member_id }) => workspaceAssignments[file_member_id],
              ).length ?? 0,
            ),
            linkCopy.remainingFiles(
              local.previewResult.omitted_file_member_ids?.length ?? 0,
            ),
          ].join(" · "),
          rows: [
            ...(local.previewResult.sources ?? []).map((source, index) => {
              const position = workspaceRelease?.positions?.find(
                (track) =>
                  track.track_id ===
                  workspaceAssignments[source.file_member_id],
              );
              return {
                key: source.file_member_id,
                source:
                  source.locations?.find(Boolean) ??
                  fileLabel(source.file_member_id, index),
                position: position ? positionLabel(position, copy) : undefined,
              };
            }),
            ...(local.previewResult.omitted_file_member_ids ?? []).map(
              (id) => ({
                key: id,
                source: fileLabel(id, workspaceMembers.indexOf(id)),
              }),
            ),
          ],
          primary: {
            label: local.pending ? copy.retryConfirmation : linkCopy.save,
            onPress: () => void local.confirm(),
            disabled: workspaceBusy || !local.canConfirm,
          },
          secondary: {
            label: matchingMessage(locale, "returnToObject"),
            onPress: local.dismissPreview,
            disabled: workspaceBusy || local.pending,
          },
        }
      : null;

  const appliedOverrides = (release?.positions ?? []).flatMap((position) => {
    const override = tagOverridesByTrack[position.track_id];
    if (!override) return [];
    if (!Object.values(assignmentsByMember).includes(position.track_id))
      return [];
    if (!override.title.enabled && !override.artists.enabled) return [];
    return [
      {
        key: position.track_id,
        title: position.title,
        text: [
          override.title.enabled
            ? copy.titleOverride(override.title.value)
            : undefined,
          override.artists.enabled
            ? copy.artistOverrides(
                override.artists.values.length
                  ? override.artists.values
                      .map((artist) => `«${artist.name}»`)
                      .join(", ")
                  : copy.emptyList,
              )
            : undefined,
        ]
          .filter(Boolean)
          .join("; "),
      },
    ];
  });

  const manualPreviewModel: MatchingScreenViewPreview | null =
    !localMode && currentPreview
      ? {
          heading: linkCopy.preview,
          revision: currentPreview.preview_digest,
          releaseTitle: currentPreview.selected_release.title,
          summary: [
            linkCopy.assignedFiles(
              currentPreview.members?.filter((member) => member.assignment)
                .length ?? 0,
            ),
            linkCopy.remainingFiles(
              currentPreview.omitted_member_ids?.length ?? 0,
            ),
          ].join(" · "),
          rows: previewRows(currentPreview, copy, fileLabel),
          primary: {
            label: currentRetryIntent ? copy.retryConfirmation : linkCopy.save,
            onPress: () => void confirm(),
            disabled: sameGroupInFlight || recordingRecoveryPending,
          },
          secondary: {
            label: matchingMessage(locale, "returnToObject"),
            onPress: () => setPreview(undefined),
            disabled: sameGroupInFlight || Boolean(currentRetryIntent),
          },
          details: appliedOverrides.length
            ? {
                heading: copy.manualMetadataApplied,
                items: appliedOverrides,
              }
            : undefined,
        }
      : null;

  const previewModel = manualPreviewModel ?? localPreviewModel;
  const assignedTracks = new Set(
    workspaceMembers.flatMap((id) =>
      workspaceAssignments[id] ? [workspaceAssignments[id]] : [],
    ),
  ).size;
  const assignedCount = workspaceMembers.filter(
    (id) => workspaceAssignments[id],
  ).length;
  const footer =
    workspaceRelease && !previewModel
      ? {
          assignedLabel: linkCopy.assignedFiles(assignedCount),
          summary: matchingMessage(locale, "unassignedSummary", {
            empty: (workspaceRelease.positions?.length ?? 0) - assignedTracks,
            files: workspaceMembers.length - assignedCount,
          }),
          previewLabel: (
            localMode
              ? local.busy === "preview"
              : busy && !currentRetryIntent
          )
            ? copy.processing
            : linkCopy.preview,
          previewDisabled:
            !assignedCount ||
            workspaceBusy ||
            (localMode
              ? !local.canPreview
              : recordingRecoveryPending || !review?.evaluation_revision),
          onPreview: () => void (localMode ? local.preview() : createPreview()),
        }
      : null;

  let matchingModel: IncomingReviewModel["workspace"];
  if (!group) {
    matchingModel = groupsQuery.isLoading
      ? {
          kind: "loading",
          locale,
          hidden: !matchingActive,
          heading: matchingHeading,
          message: copy.loadingGroups,
        }
      : groupsQuery.isError
        ? {
            kind: "error",
            locale,
            hidden: !matchingActive,
            heading: matchingHeading,
            message: incomingFeedbackText(
              locale,
              errorText(groupsQuery.error, "groupsLoadError"),
            ),
          }
        : {
            kind: "missing",
            locale,
            hidden: !matchingActive,
            heading: matchingHeading,
            message: copy.groupNotFound,
          };
  } else {
    matchingModel = {
      kind: "workspace",
      locale,
      hidden: !matchingActive,
      heading: matchingHeading,
      selectedEdition,
      compilation,
      navigation:
        groupIndex >= 0
          ? {
              previous: groupHrefAt(-1),
              next: groupHrefAt(1),
              index: groupIndex + 1,
              total: navigationRows.length,
            }
          : undefined,
      status: {
        loading: groupsQuery.isLoading ? copy.loadingGroups : undefined,
        error: groupsQuery.isError
          ? incomingFeedbackText(
              locale,
              errorText(groupsQuery.error, "groupsLoadError"),
            )
          : undefined,
      },
      groupSelect:
        groups.length > 1
          ? {
              label: copy.incomingGroupsLabel,
              value: groupId,
              options: groups.map((item) => ({
                value: item.id,
                label: copy.groupOption(
                  incomingGroupNameText(groupNames.get(item.id), locale),
                  item.members?.length ?? 0,
                  item.manual,
                ),
              })),
              onChange: onSelectGroup,
            }
          : undefined,
      evaluation: evaluationModel,
      automaticHistory: automaticHistory
        ? { ...automaticHistory, stages: automaticHistory.stages ?? [] }
        : review
          ? {
              revision: "",
              stages: [],
              status: review.evaluated ? "unknown" : "not_started",
            }
          : undefined,
      authority: authorityModel,
      search: {
        useModel: bindIncomingHook(useManualSearchPicker, {
          groupId,
          groupRevision: group.revision,
          suggestedQuery: queryFromTags(
            inspectorModel.source?.tags,
            compilation,
          ),
          disabled: !review || releaseSelectionLocked,
          selectedReleaseId: localMode ? undefined : release?.release_id,
          selectedLocalReleaseId: preferredLocalReleaseId,
          onSelectLocalRelease: (id) => {
            if (releaseSelectionLocked || id === preferredLocalReleaseId)
              return;
            invalidateReleaseIntent("");
            onSelectEdition({ kind: "local", id });
          },
          onSelectRelease: (id) => {
            if (releaseSelectionLocked) return;
            const existing = releases.find((item) => item.release_id === id);
            if (existing) {
              changeRelease(existing.provider_release_id);
              return;
            }
            preparationRoute.current = window.location.hash;
            setRequestedRelease({
              groupId,
              id,
              sequence: ++preparationSequence.current,
            });
          },
        }),
      },
      preparation: {
        useModel: bindIncomingHook(useManualReleasePicker, {
          groupId,
          groupRevision: group.revision,
          evaluationRevision: review?.evaluation_revision || undefined,
          disabled: !review || releaseSelectionLocked,
          searchRelease: prepareReleaseId,
          requestedRelease:
            requestedRelease?.groupId === groupId
              ? requestedRelease
              : undefined,
          onPendingChange: onPreparationPendingChange,
          onPrepared: (id) => {
            if (preparationRoute.current === window.location.hash) {
              setPreparedReleaseMBID(id);
            }
          },
        }),
      },
      createLocalReleaseHref: releaseSelectionLocked ? undefined : creationHref,
      review: reviewSelectionModel,
      board: matchingBoardModel,
      sourceReview: sourceReviewModel,
      inspector: inspectorModel,
      footer,
      preview: previewModel,
      onEscape: () => setDeselectedScope(selectionScope),
    };
  }

  return {
    workspace: matchingModel,
    assignLocal: localMode ? assignWorkspaceFile : undefined,
    preparedEdition: preparedEdition
      ? {
          id: preparedEdition.provider_release_id,
          originHash: preparationRoute.current,
          acknowledge: () => {
            scopeRef.current = {
              groupId,
              releaseId: preparedEdition.provider_release_id,
              generation: ++generation.current,
            };
            setPreview(undefined);
            setConfirmIntent(undefined);
            setPreparedReleaseMBID("");
          },
        }
      : undefined,
    receipt: savedReceipt
      ? {
          id: savedReceipt.requestId,
          body: incomingSavedReceiptModel({ receipt: savedReceipt, locale }),
          canContinue: canContinueMatching,
        }
      : undefined,
  };
}
