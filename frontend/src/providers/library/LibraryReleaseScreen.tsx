import {
  type ReactNode,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";
import {
  type DataChange,
  subscribeToOperation,
} from "../../api/client/operations";
import {
  applyLibraryManualLyrics,
  getGetLibraryReleaseCoverImageUrl,
  getLibraryPositionMetadata,
  getLibraryPublication,
  getLibraryRelease,
  getSourceLocation,
  patchLibraryPositionMetadata,
  refreshLibraryReleaseMusicbrainz,
  retryPublicationSourceCleanup,
  setLibraryPositionPrimaryArtist,
  setLibraryReleasePrimaryArtist,
} from "../../api/generated/client";
import type {
  LibraryMetadataResponse,
  LibraryPublicationResponse,
  LibraryReleaseDetailResponse,
  OperationResponse,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import {
  MeloTroveReleaseBinder,
  MeloTroveReleaseContent,
} from "../../ui/app/MeloTroveProvider";
import type { LibraryArtistReleaseTrackRow } from "../../ui/features/library/LibraryArtistReleaseTracksView";
import type {
  LibraryReleaseOverviewModel,
  LibraryReleasePositionEntry,
  LibraryReleaseWorkspaceSelection,
  LibraryReleaseWorkspaceViewProps,
} from "../../ui/features/library/LibraryReleaseWorkspaceView";
import type { LibraryTagValues } from "../../ui/features/library/LibraryTagComparisonTable";
import type {
  LibraryPositionFrom,
  LibraryPositionTab,
} from "../../ui/features/library/libraryDetailRoute";
import {
  libraryPositionHref,
  libraryReleaseHref,
} from "../../ui/features/library/libraryDetailRoute";
import {
  type LibraryReleaseMessage,
  type LibraryReleaseText,
  LocalizedLibraryReleaseError,
  libraryReleaseError,
  libraryReleaseMessage,
  libraryReleaseText,
  renderLibraryReleaseText,
} from "../../ui/features/library/libraryReleaseMessages";
import type { ReleaseOverviewHeading } from "../../ui/features/library/ReleaseOverviewView";
import { releaseCoverEditorCopy } from "../../ui/features/library/releaseCoverEditorCopy";
import type {
  TrackProviderRefreshModel,
  TrackScreenPublicationView,
  TrackScreenTechnicalView,
} from "../../ui/features/library/TrackScreenView";
import type { ContextPublicationPreviewSource } from "../../ui/features/publication/ContextPublicationPreview";
import { useDataChangeSubscription } from "../live/dataChanges";
import {
  AggregatePublicationPreview,
  useReleasePublicationPreviewState,
} from "./AggregatePublicationPreview";
import {
  FirstPublicationPreview,
  type FirstPublicationPreviewBinderProps,
  type PublicationPreviewController,
  type PublicationPreviewState,
} from "./FirstPublicationPreview";
import { GenreMetadataEditor } from "./GenreMetadataEditor";
import { LibraryDeletionControl } from "./LibraryDeletionControl";
import { LibraryPositionTagEvidence } from "./LibraryPositionTagEvidence";
import {
  positionSourceItems,
  releaseCreditViews,
  releaseOverviewCredits,
  releaseOverviewMedia,
} from "./LibraryReleaseFacts";
import {
  entityRematchOldMBID,
  rematchOldMBID,
} from "./libraryReleaseRematchIdentity";
import { libraryArtistRouteHref } from "./libraryRoute";
import {
  musicBrainzIssueText,
  withMusicBrainzConflict,
} from "./musicBrainzIssue";
import {
  musicBrainzProviderHref,
  useMusicBrainzBaseURL,
} from "./musicBrainzLinks";
import { ReleaseCoverEditor } from "./newReleaseCoverEditor";
import { exactMusicBrainzReleaseArtworkURL } from "./providerArtwork";
import {
  ReleaseMetadataEditor,
  ScopedLibraryMetadataEditor,
} from "./ReleaseMetadataEditor";
import { useEntityRematch } from "./useEntityRematch";
import { useLibraryReleaseRematch } from "./useLibraryReleaseRematch";

type PositionData = {
  metadata?: LibraryMetadataResponse;
  publication?: LibraryPublicationResponse;
  lyrics: string;
  draftDirty?: boolean;
  /** Revision the dirty draft was based on; kept across background reads. */
  draftRevision?: number;
  error?: LibraryReleaseText;
  readError?: LibraryReleaseText;
  saving?: boolean;
  applying?: boolean;
  applyOperationID?: string;
  firstPublicationOperationID?: string;
  cleanupRetryOperationIDs?: Record<string, string>;
  cleanupRetryPendingIDs?: string[];
  notice?: LibraryReleaseText;
  primaryArtistSaving?: boolean;
  writePending?: boolean;
};

function errorMessage(data: { detail?: string }, status: number): Error {
  if (data.detail) return new Error(data.detail);
  return new LocalizedLibraryReleaseError(
    libraryReleaseText("requestFailed", { status }),
  );
}

function isTerminalOperation(state: string) {
  return ["succeeded", "failed", "cancelled"].includes(state);
}

/** The production Incoming list hosts the publication queue. */
const publicationQueueHref = "#/incoming-groups?tab=publication";

/** Effective genre names from a position metadata read, when explicitly set. */
function metadataGenreNames(metadata?: LibraryMetadataResponse) {
  const field = metadata?.envelope.desired.genre;
  if (field?.state !== "value" || !Array.isArray(field.value)) return "";
  return field.value
    .flatMap((value) => {
      if (!value || typeof value !== "object") return [];
      const name = (value as { name?: unknown }).name;
      return typeof name === "string" && name ? [name] : [];
    })
    .join(", ");
}

function LibraryReleaseBinder<Props extends object>({
  children,
  ...model
}: LibraryReleaseWorkspaceViewProps<Props> & { children?: ReactNode }) {
  return (
    <MeloTroveReleaseBinder model={model}>
      {children ?? <MeloTroveReleaseContent />}
    </MeloTroveReleaseBinder>
  );
}

export function LibraryReleaseScreen({
  releaseId,
  positionId,
  tab,
  from,
  resolvePrimaryArtist = false,
  resolvePrimaryArtistPositionId,
  children,
}: {
  releaseId: string;
  positionId?: string;
  tab?: LibraryPositionTab;
  from?: LibraryPositionFrom;
  resolvePrimaryArtist?: boolean;
  resolvePrimaryArtistPositionId?: string;
  children?: ReactNode;
}) {
  const { locale } = useI18n();
  const text = (
    key: LibraryReleaseMessage,
    values?: Record<string, string | number>,
  ) => libraryReleaseMessage(locale, key, values);
  const displayText = (value: LibraryReleaseText) =>
    renderLibraryReleaseText(locale, value);
  const musicBrainzBaseURL = useMusicBrainzBaseURL();
  const scope = useRef({ releaseId, generation: 0 });
  if (scope.current.releaseId !== releaseId) {
    scope.current = { releaseId, generation: scope.current.generation + 1 };
  }
  const [selectedPositions, setSelectedPositions] = useState<
    ReadonlySet<string>
  >(() => new Set());
  const [selectionReleaseID, setSelectionReleaseID] = useState(releaseId);
  if (selectionReleaseID !== releaseId) {
    setSelectionReleaseID(releaseId);
    setSelectedPositions(new Set());
  }
  const publicationPreview = useReleasePublicationPreviewState(releaseId);
  const [release, setRelease] = useState<LibraryReleaseDetailResponse>();
  const [loadedReleaseID, setLoadedReleaseID] = useState("");
  const [positions, setPositions] = useState<Record<string, PositionData>>({});
  const [tagInspection, setTagInspection] = useState<{
    releaseId: string;
    positionId: string;
    variantId?: string;
    open: boolean;
  }>();
  useEffect(() => {
    setTagInspection((current) =>
      current?.releaseId === releaseId && current.positionId === positionId
        ? current
        : undefined,
    );
  }, [releaseId, positionId]);
  const [inspectedSourceTags, setInspectedSourceTags] = useState<{
    key: string;
    positionId: string;
    variantId: string;
    state: "loading" | "saved" | "failed" | "missing";
    tags?: LibraryTagValues;
  }>();
  const inspectedTagPositionId = tagInspection?.open
    ? tagInspection.positionId
    : undefined;
  const inspectedTagSource = inspectedTagPositionId
    ? release?.tracks
        ?.find((candidate) => candidate.id === inspectedTagPositionId)
        ?.sources?.find(
          (candidate) =>
            candidate.media_variant_id === tagInspection?.variantId,
        )
    : undefined;
  const inspectedTagLocation = inspectedTagSource?.locations?.[0];
  const inspectedTagsKey =
    inspectedTagPositionId && inspectedTagSource && inspectedTagLocation
      ? [
          releaseId,
          inspectedTagPositionId,
          inspectedTagSource.media_variant_id,
          inspectedTagLocation.root_id,
          inspectedTagLocation.location_id,
        ].join(":")
      : undefined;
  const inspectedTagsRead = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (!tagInspection?.open) inspectedTagsRead.current = undefined;
  }, [tagInspection?.open]);
  useEffect(() => {
    if (
      !inspectedTagsKey ||
      !inspectedTagPositionId ||
      !inspectedTagSource ||
      !inspectedTagLocation
    )
      return;
    if (inspectedTagsRead.current === inspectedTagsKey) return;
    inspectedTagsRead.current = inspectedTagsKey;
    const variantId = inspectedTagSource.media_variant_id;
    const rootId = inspectedTagLocation.root_id;
    const locationId = inspectedTagLocation.location_id;
    const controller = new AbortController();
    const settle = (state: "failed" | "missing") =>
      setInspectedSourceTags({
        key: inspectedTagsKey,
        positionId: inspectedTagPositionId,
        variantId,
        state,
      });
    setInspectedSourceTags({
      key: inspectedTagsKey,
      positionId: inspectedTagPositionId,
      variantId,
      state: "loading",
    });
    void getSourceLocation(rootId, locationId, {
      signal: controller.signal,
      cache: "no-store",
    })
      .then((response) => {
        if (controller.signal.aborted) return;
        const metadata =
          response.status === 200
            ? response.data.steps?.find((step) => step.name === "metadata")
                ?.metadata
            : undefined;
        if (
          response.status !== 200 ||
          response.data.root_id !== rootId ||
          response.data.location_id !== locationId ||
          (response.data.media_variant_id &&
            response.data.media_variant_id !== variantId)
        ) {
          settle(response.status === 200 ? "missing" : "failed");
          return;
        }
        if (!metadata) {
          settle("missing");
          return;
        }
        setInspectedSourceTags({
          key: inspectedTagsKey,
          positionId: inspectedTagPositionId,
          variantId,
          state: "saved",
          tags: metadata.tags,
        });
      })
      .catch(() => {
        if (!controller.signal.aborted) settle("failed");
      });
    return () => controller.abort();
  }, [
    inspectedTagLocation,
    inspectedTagPositionId,
    inspectedTagSource,
    inspectedTagsKey,
  ]);
  const [selectedCover, setSelectedCover] = useState<{
    scope: typeof scope.current;
    releaseID: string;
    generation?: string;
  }>();
  const deletionIdentityByPosition = useRef(new Map<string, string>());
  const aggregateControllers = useRef(
    new Map<string, PublicationPreviewController>(),
  );
  const [aggregateStates, setAggregateStates] = useState<
    Record<string, PublicationPreviewState>
  >({});
  const [, setAggregateControllerVersion] = useState(0);
  const aggregateCallbacks = useRef(
    new Map<
      string,
      {
        onController: (controller: PublicationPreviewController | null) => void;
        onStateChange: (state: PublicationPreviewState) => void;
      }
    >(),
  );
  const [error, setError] = useState<LibraryReleaseText | "">("");
  const [genreContextGeneration, setGenreContextGeneration] = useState(0);
  const [genreRefreshError, setGenreRefreshError] = useState<
    LibraryReleaseText | ""
  >("");
  const [musicBrainzRefresh, setMusicBrainzRefresh] = useState<{
    scope: typeof scope.current;
    operationID?: string;
    pending: boolean;
    active: boolean;
    notice?: LibraryReleaseText;
    error?: LibraryReleaseText;
  }>({ scope: scope.current, pending: false, active: false });
  const musicBrainzRefreshPending = useRef<
    { scope: typeof scope.current; token: number } | undefined
  >(undefined);
  const musicBrainzRefreshToken = useRef(0);
  const [releasePrimaryArtist, setReleasePrimaryArtist] = useState<{
    scope: typeof scope.current;
    token: number;
    saving: boolean;
    error: LibraryReleaseText | "";
  }>({
    scope: scope.current,
    token: 0,
    saving: false,
    error: "" as LibraryReleaseText | "",
  });
  const releasePrimaryArtistSaving =
    releasePrimaryArtist.scope === scope.current && releasePrimaryArtist.saving;
  const releasePrimaryArtistError =
    releasePrimaryArtist.scope === scope.current
      ? releasePrimaryArtist.error
      : "";
  const releasePrimaryArtistPending = useRef<
    { scope: typeof scope.current; token: number } | undefined
  >(undefined);
  const mounted = useRef(false);
  const currentReleaseID = useRef(releaseId);
  currentReleaseID.current = releaseId;
  const monitors = useRef(
    new Map<
      string,
      {
        stop: () => void;
        positions: Set<string>;
        cleanupWarnings: Map<string, Set<string>>;
        publicationPositions: Set<string>;
      }
    >(),
  );
  const finishedOperations = useRef(new Set<string>());
  const positionReadGenerations = useRef(new Map<string, number>());
  const lyricsEditGenerations = useRef(new Map<string, number>());
  const releaseReadGeneration = useRef(0);
  const positionWriteLocks = useRef(
    new Map<string, { scope: typeof scope.current; token: number }>(),
  );
  const writeToken = useRef(0);
  const cleanupRetryLocks = useRef(
    new Map<string, { scope: typeof scope.current; token: number }>(),
  );

  function aggregateCallbacksFor(positionID: string) {
    let callbacks = aggregateCallbacks.current.get(positionID);
    if (!callbacks) {
      callbacks = {
        onController: (controller) => {
          if (controller)
            aggregateControllers.current.set(positionID, controller);
          else aggregateControllers.current.delete(positionID);
          setAggregateControllerVersion((version) => version + 1);
        },
        onStateChange: (state) => {
          setAggregateStates((current) => ({
            ...current,
            [positionID]: state,
          }));
        },
      };
      aggregateCallbacks.current.set(positionID, callbacks);
    }
    return callbacks;
  }

  function changePositionSelection(
    positionIDs: readonly string[],
    selected: boolean,
  ) {
    setSelectedPositions((current) => {
      const next = new Set(current);
      for (const positionID of positionIDs) {
        if (selected) next.add(positionID);
        else next.delete(positionID);
      }
      return next;
    });
  }

  function acquirePositionWrite(positionId: string) {
    if (positionWriteLocks.current.get(positionId)?.scope === scope.current)
      return undefined;
    const lock = { scope: scope.current, token: ++writeToken.current };
    positionWriteLocks.current.set(positionId, lock);
    return lock;
  }

  function releasePositionWrite(
    positionId: string,
    lock: { scope: typeof scope.current; token: number },
  ) {
    if (positionWriteLocks.current.get(positionId) !== lock) return;
    positionWriteLocks.current.delete(positionId);
    if (!mounted.current || scope.current !== lock.scope) return;
    setPositions((current) => ({
      ...current,
      [positionId]: {
        ...current[positionId],
        writePending: false,
        saving: false,
        primaryArtistSaving: false,
      },
    }));
  }

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const refreshPosition = useCallback(
    async (positionId: string, invalidateCurrentTags = false) => {
      const requestScope = scope.current;
      const readGeneration =
        (positionReadGenerations.current.get(positionId) ?? 0) + 1;
      positionReadGenerations.current.set(positionId, readGeneration);
      if (invalidateCurrentTags) {
        setPositions((current) => {
          const position = current[positionId];
          if (!position?.publication?.current_metadata) return current;
          return {
            ...current,
            [positionId]: {
              ...position,
              publication: {
                ...position.publication,
                current_metadata: undefined,
              },
            },
          };
        });
      }
      const [metadata, publication] = await Promise.all([
        getLibraryPositionMetadata(releaseId, positionId, {
          cache: "no-store",
        }),
        getLibraryPublication(releaseId, positionId, { cache: "no-store" }),
      ]);
      if (
        !mounted.current ||
        scope.current !== requestScope ||
        positionReadGenerations.current.get(positionId) !== readGeneration
      )
        return undefined;
      if (metadata.status !== 200)
        throw errorMessage(metadata.data, metadata.status);
      if (publication.status !== 200)
        throw errorMessage(publication.data, publication.status);
      const field = metadata.data.envelope.desired.synced_lyrics;
      const warningIDs = new Set(
        (publication.data.source_cleanup_warnings ?? []).map(
          (warning) => warning.original_operation_id,
        ),
      );
      setPositions((current) => ({
        ...current,
        [positionId]: {
          ...current[positionId],
          metadata: metadata.data,
          publication: publication.data,
          cleanupRetryOperationIDs: Object.fromEntries(
            Object.entries(
              current[positionId]?.cleanupRetryOperationIDs ?? {},
            ).filter(([warningID]) => warningIDs.has(warningID)),
          ),
          cleanupRetryPendingIDs: (
            current[positionId]?.cleanupRetryPendingIDs ?? []
          ).filter((warningID) => warningIDs.has(warningID)),
          lyrics: current[positionId]?.draftDirty
            ? (current[positionId]?.lyrics ?? "")
            : field?.state === "value" && typeof field.value === "string"
              ? field.value
              : "",
          draftRevision: current[positionId]?.draftDirty
            ? (current[positionId]?.draftRevision ??
              current[positionId]?.metadata?.revision)
            : undefined,
          error: undefined,
          readError: undefined,
        },
      }));
      return publication.data;
    },
    [releaseId],
  );

  const refreshReleaseDetail = useCallback(
    async (
      requestScope: typeof scope.current,
    ): Promise<LibraryReleaseDetailResponse | undefined> => {
      if (!mounted.current || scope.current !== requestScope) return undefined;
      const generation = ++releaseReadGeneration.current;
      const response = await getLibraryRelease(requestScope.releaseId, {
        cache: "no-store",
      });
      if (
        !mounted.current ||
        scope.current !== requestScope ||
        releaseReadGeneration.current !== generation
      )
        return undefined;
      if (response.status !== 200)
        throw errorMessage(response.data, response.status);
      setRelease(response.data);
      return response.data;
    },
    [],
  );

  const rematch = useLibraryReleaseRematch({
    releaseId,
    oldMBID:
      loadedReleaseID === releaseId
        ? rematchOldMBID(release?.provider_links, release?.musicbrainz_issue)
        : undefined,
    website: musicBrainzBaseURL,
    locale,
    positions: release?.tracks ?? [],
    onConfirmed: async () => {
      const requestScope = scope.current;
      setGenreContextGeneration((generation) => generation + 1);
      const detail = await refreshReleaseDetail(requestScope);
      if (!detail || !mounted.current || scope.current !== requestScope) return;
      await Promise.all(
        (detail.tracks ?? []).map((track) => refreshPosition(track.id)),
      );
    },
  });
  const recordingTrack =
    loadedReleaseID === releaseId
      ? release?.tracks?.find((track) => track.id === positionId)
      : undefined;
  const recordingRematch = useEntityRematch(
    "recording",
    recordingTrack?.recording_id ?? undefined,
    entityRematchOldMBID(
      recordingTrack?.recording_provider_links,
      recordingTrack?.recording_musicbrainz_issue,
    ),
    locale,
    async () => {
      const requestScope = scope.current;
      await refreshReleaseDetail(requestScope);
      if (recordingTrack && mounted.current && scope.current === requestScope)
        await refreshPosition(recordingTrack.id);
    },
    `${releaseId}:${positionId ?? ""}`,
  );

  useDataChangeSubscription(async (changes: readonly DataChange[]) => {
    if (!mounted.current) return;
    const requestScope = scope.current;
    const releaseID = requestScope.releaseId;
    const artistIDs = new Set(
      (release?.artists ?? []).flatMap((artist) =>
        artist.artist_id ? [artist.artist_id] : [],
      ),
    );
    const relevant = changes.some((change) => {
      if (change.scope === "all") return true;
      if (change.scope === "library-release")
        return !change.id || change.id === releaseID;
      if (change.scope === "library-artist")
        return Boolean(change.id && artistIDs.has(change.id));
      return false;
    });
    if (!relevant) return;
    try {
      const detail = await refreshReleaseDetail(requestScope);
      if (!detail || !mounted.current || scope.current !== requestScope) return;
      await Promise.all(
        (detail.tracks ?? []).map((track) => refreshPosition(track.id)),
      );
    } catch {
      // Keep the current view; the next signal or explicit action retries.
    }
  });

  const metadataRequestScope = scope.current;
  async function refreshAfterMetadataSave() {
    const requestScope = metadataRequestScope;
    if (!mounted.current || scope.current !== requestScope) return;
    // The PATCH is already committed. Invalidate every preview immediately,
    // even if the follow-up release detail read fails or is superseded.
    setGenreContextGeneration((generation) => generation + 1);
    setGenreRefreshError("");
    try {
      const detail = await refreshReleaseDetail(requestScope);
      if (!detail || !mounted.current || scope.current !== requestScope) return;
    } catch (reason) {
      if (!mounted.current || scope.current !== requestScope) return;
      setGenreRefreshError(libraryReleaseError(reason, "refreshPreviewFailed"));
    }
  }

  const completeMusicBrainzRefresh = useCallback(
    (
      snapshot: OperationResponse,
      requestScope: typeof scope.current,
      operationID: string,
    ) => {
      if (!mounted.current || scope.current !== requestScope) return;
      if (!isTerminalOperation(snapshot.state)) return;
      if (finishedOperations.current.has(operationID)) return;
      finishedOperations.current.add(operationID);
      const lookupIssue =
        snapshot.stage === "provider_entity_not_found" ||
        snapshot.stage === "provider_entity_replacement_pending";
      setMusicBrainzRefresh((current) =>
        current.scope === requestScope && current.operationID === operationID
          ? {
              ...current,
              pending: false,
              active: false,
              notice:
                snapshot.state === "succeeded" && !lookupIssue
                  ? libraryReleaseText("musicBrainzUpdated")
                  : undefined,
              error:
                snapshot.state === "succeeded" || lookupIssue
                  ? undefined
                  : snapshot.safe_error ||
                    libraryReleaseText("musicBrainzFailed", {
                      state: snapshot.state,
                    }),
            }
          : current,
      );
      if (snapshot.state !== "succeeded" && !lookupIssue) return;
      // A provider refresh can change the read-only genre baseline without
      // changing local metadata revision. Ask the editor to reload its GET data.
      if (!lookupIssue)
        setGenreContextGeneration((generation) => generation + 1);
      void (async () => {
        try {
          const detail = await refreshReleaseDetail(requestScope);
          if (!detail || !mounted.current || scope.current !== requestScope)
            return;
          await Promise.all(
            (detail.tracks ?? []).map((track) => refreshPosition(track.id)),
          );
        } catch (reason) {
          if (!mounted.current || scope.current !== requestScope) return;
          setMusicBrainzRefresh((current) =>
            current.scope === requestScope &&
            current.operationID === operationID
              ? {
                  ...current,
                  error: libraryReleaseError(reason, "refreshReleaseFailed"),
                }
              : current,
          );
        }
      })();
    },
    [refreshPosition, refreshReleaseDetail],
  );

  const rereadMusicBrainzRelease = useCallback(
    async (requestScope: typeof scope.current, operationID: string) => {
      if (!mounted.current || scope.current !== requestScope) return;
      setMusicBrainzRefresh((current) =>
        current.scope === requestScope && current.operationID === operationID
          ? { ...current, active: false, pending: true }
          : current,
      );
      try {
        const detail = await refreshReleaseDetail(requestScope);
        if (!mounted.current || scope.current !== requestScope) return;
        if (!detail) {
          setMusicBrainzRefresh((current) =>
            current.scope === requestScope &&
            current.operationID === operationID
              ? { ...current, pending: false, operationID: undefined }
              : current,
          );
          return;
        }
        await Promise.all(
          (detail.tracks ?? []).map((track) => refreshPosition(track.id)),
        );
        if (!mounted.current || scope.current !== requestScope) return;
        setMusicBrainzRefresh((current) =>
          current.scope === requestScope && current.operationID === operationID
            ? { ...current, pending: false, operationID: undefined }
            : current,
        );
      } catch (reason) {
        if (!mounted.current || scope.current !== requestScope) return;
        setMusicBrainzRefresh((current) =>
          current.scope === requestScope
            ? {
                ...current,
                pending: false,
                operationID: undefined,
                error: libraryReleaseError(reason, "refreshReleaseFailed"),
              }
            : current,
        );
      }
    },
    [refreshPosition, refreshReleaseDetail],
  );

  useEffect(() => {
    let active = true;
    setRelease(undefined);
    setLoadedReleaseID("");
    setPositions({});
    setError("");
    void getLibraryRelease(releaseId, { cache: "no-store" })
      .then(async (response) => {
        if (response.status !== 200)
          throw errorMessage(response.data, response.status);
        if (!active) return;
        setRelease(response.data);
        setLoadedReleaseID(releaseId);
        await Promise.all(
          (response.data.tracks ?? []).map((track) =>
            refreshPosition(track.id).catch((reason: unknown) => {
              if (active && scope.current.releaseId === releaseId)
                setPositions((current) => ({
                  ...current,
                  [track.id]: {
                    ...current[track.id],
                    lyrics: current[track.id]?.lyrics ?? "",
                    readError: libraryReleaseError(
                      reason,
                      "publicationLoadFailed",
                    ),
                  },
                }));
            }),
          ),
        );
      })
      .catch((reason: unknown) => {
        if (active && scope.current.releaseId === releaseId)
          setError(libraryReleaseError(reason, "releaseLoadFailed"));
      });
    return () => {
      active = false;
      for (const monitor of monitors.current.values()) monitor.stop();
      monitors.current.clear();
      finishedOperations.current.clear();
      positionReadGenerations.current.clear();
    };
  }, [releaseId, refreshPosition]);

  const musicBrainzRefreshScope = musicBrainzRefresh.scope;
  const musicBrainzRefreshOperationID =
    musicBrainzRefresh.scope === scope.current && musicBrainzRefresh.active
      ? musicBrainzRefresh.operationID
      : undefined;

  useEffect(() => {
    const requestScope = musicBrainzRefreshScope;
    const operationID = musicBrainzRefreshOperationID;
    if (!operationID) return;
    return subscribeToOperation(
      operationID,
      (snapshot) => {
        if (!mounted.current || scope.current !== requestScope) return;
        if (["queued", "running"].includes(snapshot.state)) {
          setMusicBrainzRefresh((current) =>
            current.scope === requestScope &&
            current.operationID === operationID
              ? { ...current, pending: false, active: true, error: undefined }
              : current,
          );
          return;
        }
        completeMusicBrainzRefresh(snapshot, requestScope, operationID);
      },
      (reason) => {
        if (!mounted.current || scope.current !== requestScope) return;
        setMusicBrainzRefresh((current) =>
          current.scope === requestScope && current.operationID === operationID
            ? {
                ...current,
                error: libraryReleaseError(reason, "checkMusicBrainzFailed"),
              }
            : current,
        );
      },
      () => {
        void rereadMusicBrainzRelease(requestScope, operationID);
      },
    );
  }, [
    musicBrainzRefreshScope,
    musicBrainzRefreshOperationID,
    completeMusicBrainzRefresh,
    rereadMusicBrainzRelease,
  ]);

  // Keep one wake-only SSE subscription per operation, including attempts that
  // were already active when the release screen was opened.
  useEffect(() => {
    const requestScope = scope.current;
    const byOperation = new Map<string, Set<string>>();
    const cleanupByOperation = new Map<string, Map<string, Set<string>>>();
    const publicationByOperation = new Map<string, Set<string>>();
    const associate = (operationID: string | undefined, positionID: string) => {
      if (!operationID || finishedOperations.current.has(operationID)) return;
      const associated = byOperation.get(operationID) ?? new Set<string>();
      associated.add(positionID);
      byOperation.set(operationID, associated);
    };
    const associateCleanup = (
      operationID: string | undefined,
      positionID: string,
      originalID: string,
    ) => {
      associate(operationID, positionID);
      if (!operationID || finishedOperations.current.has(operationID)) return;
      const byPosition = cleanupByOperation.get(operationID) ?? new Map();
      const warningIDs = byPosition.get(positionID) ?? new Set<string>();
      warningIDs.add(originalID);
      byPosition.set(positionID, warningIDs);
      cleanupByOperation.set(operationID, byPosition);
    };
    const associatePublication = (
      operationID: string | undefined,
      positionID: string,
    ) => {
      associate(operationID, positionID);
      if (!operationID || finishedOperations.current.has(operationID)) return;
      const associated =
        publicationByOperation.get(operationID) ?? new Set<string>();
      associated.add(positionID);
      publicationByOperation.set(operationID, associated);
    };
    for (const [positionId, position] of Object.entries(
      loadedReleaseID === releaseId ? positions : {},
    )) {
      associatePublication(position.applyOperationID, positionId);
      associatePublication(position.firstPublicationOperationID, positionId);
      associatePublication(
        position.publication?.active_attempt?.id,
        positionId,
      );
      for (const warning of position.publication?.source_cleanup_warnings ??
        []) {
        associateCleanup(
          warning.active_retry_operation_id,
          positionId,
          warning.original_operation_id,
        );
        associateCleanup(
          position.cleanupRetryOperationIDs?.[warning.original_operation_id],
          positionId,
          warning.original_operation_id,
        );
      }
    }
    for (const [operationID, monitor] of monitors.current) {
      const nextPositions = byOperation.get(operationID);
      if (!nextPositions) {
        monitor.stop();
        monitors.current.delete(operationID);
      } else {
        monitor.positions = nextPositions;
        monitor.cleanupWarnings =
          cleanupByOperation.get(operationID) ?? new Map();
        monitor.publicationPositions =
          publicationByOperation.get(operationID) ?? new Set();
      }
    }
    for (const [operationID, positionIDs] of byOperation) {
      if (monitors.current.has(operationID)) continue;
      const entry = {
        stop: () => {},
        positions: positionIDs,
        cleanupWarnings: cleanupByOperation.get(operationID) ?? new Map(),
        publicationPositions:
          publicationByOperation.get(operationID) ?? new Set(),
      };
      const reconcileCleanup = async (
        positionID: string,
        operationID: string,
        originalIDs: Set<string>,
        diagnostic?: LibraryReleaseText,
      ) => {
        const readGeneration =
          (positionReadGenerations.current.get(positionID) ?? 0) + 1;
        positionReadGenerations.current.set(positionID, readGeneration);
        try {
          const response = await getLibraryPublication(releaseId, positionID, {
            cache: "no-store",
          });
          if (
            !mounted.current ||
            currentReleaseID.current !== releaseId ||
            scope.current !== requestScope ||
            positionReadGenerations.current.get(positionID) !== readGeneration
          )
            return;
          if (response.status !== 200)
            throw errorMessage(response.data, response.status);
          const publication = response.data;
          finishedOperations.current.add(operationID);
          const remaining = new Set(
            (publication.source_cleanup_warnings ?? []).map(
              (warning) => warning.original_operation_id,
            ),
          );
          setPositions((current) => {
            if (
              !mounted.current ||
              scope.current !== requestScope ||
              positionReadGenerations.current.get(positionID) !== readGeneration
            )
              return current;
            const previous = current[positionID];
            const retryIDs = { ...previous?.cleanupRetryOperationIDs };
            for (const [originalID, retryID] of Object.entries(retryIDs))
              if (retryID === operationID) delete retryIDs[originalID];
            const pending = (previous?.cleanupRetryPendingIDs ?? []).filter(
              (originalID) => !originalIDs.has(originalID),
            );
            const stillWarned = [...originalIDs].some((id) =>
              remaining.has(id),
            );
            return {
              ...current,
              [positionID]: {
                ...previous,
                publication,
                cleanupRetryOperationIDs: retryIDs,
                cleanupRetryPendingIDs: pending,
                error: stillWarned
                  ? (diagnostic ?? previous?.error)
                  : undefined,
              },
            };
          });
        } catch {
          if (
            !mounted.current ||
            scope.current !== requestScope ||
            positionReadGenerations.current.get(positionID) !== readGeneration
          )
            return;
          setPositions((current) => {
            if (
              !mounted.current ||
              scope.current !== requestScope ||
              positionReadGenerations.current.get(positionID) !== readGeneration
            )
              return current;
            return {
              ...current,
              [positionID]: {
                ...current[positionID],
                cleanupRetryPendingIDs: (
                  current[positionID]?.cleanupRetryPendingIDs ?? []
                ).filter((originalID) => !originalIDs.has(originalID)),
                error: diagnostic ?? libraryReleaseText("cleanupCheckFailed"),
                readError:
                  diagnostic ?? libraryReleaseText("cleanupCheckFailed"),
              },
            };
          });
        }
      };
      const stop = subscribeToOperation(
        operationID,
        (snapshot) => {
          if (
            !mounted.current ||
            currentReleaseID.current !== releaseId ||
            scope.current !== requestScope
          )
            return;
          for (const positionID of entry.positions) {
            const cleanupIDs = entry.cleanupWarnings.get(positionID);
            const isTerminal = ["succeeded", "failed", "cancelled"].includes(
              snapshot.state,
            );
            if (cleanupIDs?.size && isTerminal) {
              finishedOperations.current.add(operationID);
              if (!entry.publicationPositions.has(positionID))
                void reconcileCleanup(
                  positionID,
                  operationID,
                  cleanupIDs,
                  libraryReleaseText("cleanupStillWarning"),
                );
            }
            if (!entry.publicationPositions.has(positionID)) {
              if (cleanupIDs?.size && !isTerminal)
                void refreshPosition(positionID).catch((reason: unknown) => {
                  if (!mounted.current || scope.current !== requestScope)
                    return;
                  setPositions((current) => ({
                    ...current,
                    ...(mounted.current && scope.current === requestScope
                      ? {
                          [positionID]: {
                            ...current[positionID],
                            readError: libraryReleaseError(
                              reason,
                              "publicationRefreshFailed",
                            ),
                          },
                        }
                      : {}),
                  }));
                });
              continue;
            }
            void refreshPosition(positionID)
              .then((refreshed) => {
                if (
                  !mounted.current ||
                  currentReleaseID.current !== releaseId ||
                  scope.current !== requestScope
                )
                  return;
                // A superseded read proves nothing about the terminal
                // operation. Keep the operation unretired so the retained
                // position can still reconcile on the next authoritative read.
                if (!refreshed) return;
                if (
                  ["succeeded", "failed", "cancelled"].includes(snapshot.state)
                ) {
                  finishedOperations.current.add(operationID);
                  setPositions((current) => {
                    if (
                      !mounted.current ||
                      currentReleaseID.current !== releaseId ||
                      scope.current !== requestScope
                    )
                      return current;
                    return {
                      ...current,
                      [positionID]: {
                        ...current[positionID],
                        applying:
                          current[positionID]?.applyOperationID === operationID
                            ? false
                            : current[positionID]?.applying,
                        applyOperationID:
                          current[positionID]?.applyOperationID === operationID
                            ? undefined
                            : current[positionID]?.applyOperationID,
                        firstPublicationOperationID:
                          current[positionID]?.firstPublicationOperationID ===
                          operationID
                            ? undefined
                            : current[positionID]?.firstPublicationOperationID,
                        notice:
                          snapshot.state === "succeeded"
                            ? libraryReleaseText("operationCompleted")
                            : libraryReleaseText("operationEnded", {
                                state: snapshot.state,
                              }),
                      },
                    };
                  });
                  const cleanupIDs = entry.cleanupWarnings.get(positionID);
                  if (cleanupIDs?.size)
                    void reconcileCleanup(
                      positionID,
                      operationID,
                      cleanupIDs,
                      libraryReleaseText("cleanupStillWarning"),
                    );
                }
              })
              .catch((reason: unknown) => {
                if (
                  !mounted.current ||
                  currentReleaseID.current !== releaseId ||
                  scope.current !== requestScope
                )
                  return;
                const cleanupIDs = entry.cleanupWarnings.get(positionID);
                if (cleanupIDs?.size && isTerminal) {
                  void reconcileCleanup(
                    positionID,
                    operationID,
                    cleanupIDs,
                    libraryReleaseText("cleanupStillWarning"),
                  );
                  return;
                }
                setPositions((current) => {
                  if (
                    !mounted.current ||
                    currentReleaseID.current !== releaseId ||
                    scope.current !== requestScope
                  )
                    return current;
                  return {
                    ...current,
                    [positionID]: {
                      ...current[positionID],
                      readError: libraryReleaseError(
                        reason,
                        "publicationRefreshFailed",
                      ),
                    },
                  };
                });
              });
          }
        },
        (operationError) => {
          // The event stream is only a wake-up/error channel. Re-read both views;
          // on reconnect, its subsequent snapshot callback does the same.
          const missingOperation = /snapshot request failed \(404\)/i.test(
            operationError.message,
          );
          if (missingOperation) finishedOperations.current.add(operationID);
          for (const positionID of entry.positions) {
            const cleanupIDs = entry.cleanupWarnings.get(positionID);
            if (missingOperation && cleanupIDs?.size) {
              void reconcileCleanup(
                positionID,
                operationID,
                cleanupIDs,
                libraryReleaseText("cleanupRetryUnavailable"),
              );
              continue;
            }
            void refreshPosition(positionID).catch((reason: unknown) => {
              if (
                mounted.current &&
                currentReleaseID.current === releaseId &&
                scope.current === requestScope
              ) {
                setPositions((current) => {
                  if (
                    !mounted.current ||
                    currentReleaseID.current !== releaseId ||
                    scope.current !== requestScope
                  )
                    return current;
                  return {
                    ...current,
                    [positionID]: {
                      ...current[positionID],
                      readError: libraryReleaseError(
                        reason,
                        "publicationRefreshFailed",
                      ),
                    },
                  };
                });
              }
            });
          }
        },
      );
      entry.stop = stop;
      monitors.current.set(operationID, entry);
    }
  }, [positions, refreshPosition, releaseId, loadedReleaseID]);

  async function saveLyrics(positionId: string, explicitEmpty = false) {
    const position = positions[positionId];
    if (!position?.metadata) return;
    const requestScope = scope.current;
    const writeLock = acquirePositionWrite(positionId);
    if (!writeLock) return;
    const submittedEditGeneration =
      lyricsEditGenerations.current.get(positionId) ?? 0;
    setPositions((current) => ({
      ...current,
      [positionId]: {
        ...current[positionId],
        saving: true,
        writePending: true,
        error: undefined,
        notice: undefined,
      },
    }));
    try {
      const field = explicitEmpty
        ? { state: "explicit_empty" }
        : {
            state: "value",
            value: position.lyrics,
          };
      const response = await patchLibraryPositionMetadata(
        releaseId,
        positionId,
        {
          // A dirty draft must be checked against the revision it was written
          // against, not a revision a background read has advanced to.
          expected_revision:
            position.draftDirty && position.draftRevision !== undefined
              ? position.draftRevision
              : position.metadata.revision,
          changes: { synced_lyrics: field },
        },
      );
      if (response.status !== 200)
        throw errorMessage(response.data, response.status);
      if (!mounted.current || scope.current !== requestScope) return;
      // Any GET begun before this successful write is now stale, even if it
      // finishes after the PATCH response and would otherwise roll back state.
      positionReadGenerations.current.set(
        positionId,
        (positionReadGenerations.current.get(positionId) ?? 0) + 1,
      );
      const savedField = response.data.envelope.desired.synced_lyrics;
      setPositions((current) => ({
        ...current,
        [positionId]: {
          ...current[positionId],
          metadata: response.data,
          ...((lyricsEditGenerations.current.get(positionId) ?? 0) ===
          submittedEditGeneration
            ? {
                lyrics:
                  savedField?.state === "value" &&
                  typeof savedField.value === "string"
                    ? savedField.value
                    : "",
                draftDirty: false,
                draftRevision: undefined,
              }
            : {
                draftDirty: true,
                // Edits made while the save was in flight extend the revision
                // this response just produced.
                draftRevision: response.data.revision,
              }),
        },
      }));
      await refreshPosition(positionId);
      if (!mounted.current || scope.current !== requestScope) return;
      setPositions((current) => ({
        ...current,
        [positionId]: {
          ...current[positionId],
          notice: libraryReleaseText("lyricsSaved"),
        },
      }));
    } catch (reason) {
      if (!mounted.current || scope.current !== requestScope) return;
      setPositions((current) => ({
        ...current,
        [positionId]: {
          ...current[positionId],
          error: libraryReleaseError(reason, "saveLyricsFailed"),
        },
      }));
    } finally {
      releasePositionWrite(positionId, writeLock);
    }
  }

  async function applyLyrics(positionId: string) {
    const position = positions[positionId];
    let publication = position?.publication;
    if (
      !publication?.can_apply_manual_lyrics ||
      !publication.current_epoch ||
      !publication.current_generation ||
      position.applying ||
      position.applyOperationID
    )
      return;
    const requestScope = scope.current;
    setPositions((current) => ({
      ...current,
      [positionId]: {
        ...current[positionId],
        applying: true,
        error: undefined,
        notice: undefined,
      },
    }));
    try {
      // Read fresh revisions immediately before admission; a background update
      // may have advanced metadata since the screen was first loaded.
      await refreshPosition(positionId);
      if (!mounted.current || scope.current !== requestScope) return;
      const fresh = await Promise.all([
        getLibraryPositionMetadata(releaseId, positionId, {
          cache: "no-store",
        }),
        getLibraryPublication(releaseId, positionId, { cache: "no-store" }),
      ]);
      if (fresh[0].status !== 200)
        throw errorMessage(fresh[0].data, fresh[0].status);
      if (fresh[1].status !== 200)
        throw errorMessage(fresh[1].data, fresh[1].status);
      publication = fresh[1].data;
      const freshField = fresh[0].data.envelope.desired.synced_lyrics;
      if (
        freshField?.authority !== "manual" ||
        !["value", "explicit_empty"].includes(freshField.state) ||
        !publication.can_apply_manual_lyrics ||
        !publication.current_epoch ||
        !publication.current_generation ||
        publication.active_attempt
      ) {
        throw new LocalizedLibraryReleaseError(
          libraryReleaseText("changedOrLyricsNotReady"),
        );
      }
      if (!mounted.current || scope.current !== requestScope) return;
      const response = await applyLibraryManualLyrics(releaseId, positionId, {
        expected_epoch: publication.current_epoch,
        expected_generation: publication.current_generation,
        expected_metadata_revision: fresh[0].data.revision,
      });
      if (response.status !== 202)
        throw errorMessage(response.data, response.status);
      if (!mounted.current || scope.current !== requestScope) return;
      setPositions((current) => ({
        ...current,
        [positionId]: {
          ...current[positionId],
          notice: libraryReleaseText("applyStarted"),
          applyOperationID: response.data.id,
        },
      }));
    } catch (reason) {
      if (!mounted.current || scope.current !== requestScope) return;
      setPositions((current) => ({
        ...current,
        [positionId]: {
          ...current[positionId],
          applying: false,
          error: libraryReleaseError(reason, "applyLyricsFailed"),
          readError: libraryReleaseError(reason, "verifyPublicationFailed"),
        },
      }));
    }
  }

  async function retryCleanup(positionId: string, originalOperationID: string) {
    const position = positions[positionId];
    if (
      !position?.publication?.source_cleanup_warnings?.some(
        (warning) =>
          warning.original_operation_id === originalOperationID &&
          warning.can_retry,
      ) ||
      position.cleanupRetryPendingIDs?.includes(originalOperationID) ||
      cleanupRetryLocks.current.has(originalOperationID)
    )
      return;
    const requestScope = scope.current;
    const retryToken = { scope: requestScope, token: ++writeToken.current };
    cleanupRetryLocks.current.set(originalOperationID, retryToken);
    setPositions((current) => ({
      ...current,
      [positionId]: {
        ...current[positionId],
        cleanupRetryPendingIDs: Array.from(
          new Set([
            ...(current[positionId]?.cleanupRetryPendingIDs ?? []),
            originalOperationID,
          ]),
        ),
        error: undefined,
      },
    }));
    try {
      const response = await retryPublicationSourceCleanup(originalOperationID);
      if (response.status !== 202)
        throw errorMessage(response.data, response.status);
      if (!mounted.current || scope.current !== requestScope) return;
      setPositions((current) => ({
        ...current,
        [positionId]: {
          ...current[positionId],
          cleanupRetryOperationIDs: {
            ...current[positionId]?.cleanupRetryOperationIDs,
            [originalOperationID]: response.data.id,
          },
        },
      }));
      await refreshPosition(positionId);
    } catch (reason) {
      if (!mounted.current || scope.current !== requestScope) return;
      let warningGone = false;
      let projectionReadFailed = false;
      const readGeneration =
        (positionReadGenerations.current.get(positionId) ?? 0) + 1;
      positionReadGenerations.current.set(positionId, readGeneration);
      try {
        const refreshed = await getLibraryPublication(releaseId, positionId, {
          cache: "no-store",
        });
        if (
          !mounted.current ||
          scope.current !== requestScope ||
          cleanupRetryLocks.current.get(originalOperationID) !== retryToken ||
          positionReadGenerations.current.get(positionId) !== readGeneration
        )
          return;
        if (refreshed.status === 200) {
          warningGone = !refreshed.data.source_cleanup_warnings?.some(
            (warning) => warning.original_operation_id === originalOperationID,
          );
          setPositions((current) => {
            if (
              !mounted.current ||
              scope.current !== requestScope ||
              positionReadGenerations.current.get(positionId) !== readGeneration
            )
              return current;
            return {
              ...current,
              [positionId]: {
                ...current[positionId],
                publication: refreshed.data,
                ...(warningGone
                  ? {
                      cleanupRetryOperationIDs: Object.fromEntries(
                        Object.entries(
                          current[positionId]?.cleanupRetryOperationIDs ?? {},
                        ).filter(
                          ([warningID]) => warningID !== originalOperationID,
                        ),
                      ),
                    }
                  : {}),
                cleanupRetryPendingIDs: (
                  current[positionId]?.cleanupRetryPendingIDs ?? []
                ).filter((id) => id !== originalOperationID),
                ...(warningGone ? { error: undefined } : {}),
              },
            };
          });
        } else {
          projectionReadFailed = true;
        }
      } catch {
        // A failed read cannot prove that the warning has disappeared.
        if (
          !mounted.current ||
          scope.current !== requestScope ||
          cleanupRetryLocks.current.get(originalOperationID) !== retryToken ||
          positionReadGenerations.current.get(positionId) !== readGeneration
        )
          return;
        projectionReadFailed = true;
      }
      if (
        !mounted.current ||
        scope.current !== requestScope ||
        cleanupRetryLocks.current.get(originalOperationID) !== retryToken ||
        positionReadGenerations.current.get(positionId) !== readGeneration
      )
        return;
      if (warningGone) return;
      setPositions((current) => {
        if (
          !mounted.current ||
          scope.current !== requestScope ||
          positionReadGenerations.current.get(positionId) !== readGeneration
        )
          return current;
        return {
          ...current,
          [positionId]: {
            ...current[positionId],
            cleanupRetryPendingIDs: (
              current[positionId]?.cleanupRetryPendingIDs ?? []
            ).filter((id) => id !== originalOperationID),
            error: libraryReleaseError(reason, "retryCleanupFailed"),
            ...(projectionReadFailed
              ? {
                  readError: libraryReleaseText("verifyBeforeRetry"),
                }
              : {}),
          },
        };
      });
    } finally {
      if (cleanupRetryLocks.current.get(originalOperationID) === retryToken)
        cleanupRetryLocks.current.delete(originalOperationID);
    }
  }

  async function selectPrimaryArtist(
    positionId: string,
    artistID: string | null,
  ) {
    const track = release?.tracks?.find((item) => item.id === positionId);
    const position = positions[positionId];
    if (!track || !position?.metadata) return;
    const requestScope = scope.current;
    const writeLock = acquirePositionWrite(positionId);
    if (!writeLock) return;
    setPositions((current) => ({
      ...current,
      [positionId]: {
        ...current[positionId],
        primaryArtistSaving: true,
        writePending: true,
        error: undefined,
      },
    }));
    try {
      const result = await setLibraryPositionPrimaryArtist(
        releaseId,
        positionId,
        {
          artist_id: artistID,
          expected_revision: position.metadata.revision,
          expected_track_revision: track.track_metadata_revision,
        },
      );
      if (!mounted.current || scope.current !== requestScope) return;
      if (result.status !== 200) throw errorMessage(result.data, result.status);
      await refreshReleaseDetail(requestScope);
      if (!mounted.current || scope.current !== requestScope) return;
      await refreshPosition(positionId);
      if (!mounted.current || scope.current !== requestScope) return;
    } catch (reason) {
      if (!mounted.current || scope.current !== requestScope) return;
      setPositions((current) => ({
        ...current,
        [positionId]: {
          ...current[positionId],
          error: libraryReleaseError(reason, "chooseArtistFailed"),
        },
      }));
    } finally {
      releasePositionWrite(positionId, writeLock);
    }
  }

  async function selectReleasePrimaryArtist(artistID: string | null) {
    if (!release || releasePrimaryArtistSaving) return;
    const requestScope = scope.current;
    if (releasePrimaryArtistPending.current?.scope === requestScope) return;
    const pending = { scope: requestScope, token: ++writeToken.current };
    releasePrimaryArtistPending.current = pending;
    setReleasePrimaryArtist({ ...pending, saving: true, error: "" });
    try {
      const result = await setLibraryReleasePrimaryArtist(releaseId, {
        artist_id: artistID,
        expected_revision: release.metadata_revision,
      });
      if (!mounted.current || scope.current !== requestScope) return;
      if (result.status !== 200) throw errorMessage(result.data, result.status);
      if (!(await refreshReleaseDetail(requestScope))) return;
    } catch (reason) {
      if (
        !mounted.current ||
        scope.current !== requestScope ||
        releasePrimaryArtistPending.current !== pending
      )
        return;
      setReleasePrimaryArtist({
        ...pending,
        saving: false,
        error: libraryReleaseError(reason, "chooseReleaseArtistFailed"),
      });
    } finally {
      if (releasePrimaryArtistPending.current === pending)
        releasePrimaryArtistPending.current = undefined;
      if (mounted.current && scope.current === requestScope)
        setReleasePrimaryArtist((current) =>
          current.scope === requestScope && current.token === pending.token
            ? { ...current, saving: false }
            : current,
        );
    }
  }

  async function refreshMusicBrainz() {
    if (
      !release?.can_refresh_musicbrainz ||
      musicBrainzRefreshPending.current?.scope === scope.current ||
      (musicBrainzRefresh.scope === scope.current && musicBrainzRefresh.active)
    )
      return;
    const requestScope = scope.current;
    const pending = {
      scope: requestScope,
      token: ++musicBrainzRefreshToken.current,
    };
    musicBrainzRefreshPending.current = pending;
    setMusicBrainzRefresh({
      scope: requestScope,
      pending: true,
      active: false,
    });
    try {
      const response = await refreshLibraryReleaseMusicbrainz(releaseId);
      if (!mounted.current || scope.current !== requestScope) return;
      if (response.status === 204) {
        setMusicBrainzRefresh({
          scope: requestScope,
          pending: false,
          active: false,
          notice: libraryReleaseText("musicBrainzFresh"),
        });
        return;
      }
      if (response.status !== 202)
        throw errorMessage(response.data, response.status);
      setMusicBrainzRefresh({
        scope: requestScope,
        operationID: response.data.id,
        pending: false,
        active: !isTerminalOperation(response.data.state),
      });
      if (isTerminalOperation(response.data.state))
        completeMusicBrainzRefresh(
          response.data,
          requestScope,
          response.data.id,
        );
    } catch (reason) {
      if (!mounted.current || scope.current !== requestScope) return;
      setMusicBrainzRefresh({
        scope: requestScope,
        pending: false,
        active: false,
        error: libraryReleaseError(reason, "startMusicBrainzFailed"),
      });
    } finally {
      if (musicBrainzRefreshPending.current === pending)
        musicBrainzRefreshPending.current = undefined;
    }
  }

  function uniqueArtists(artists: LibraryReleaseDetailResponse["artists"]) {
    return Array.from(
      new Map(
        (artists ?? []).map((artist) => [artist.artist_id, artist]),
      ).values(),
    );
  }

  function handleDeletionSnapshot(
    target: "release" | "publication",
    snapshot: OperationResponse,
    requestScope: typeof scope.current,
    targetPositionId?: string,
  ) {
    if (
      !mounted.current ||
      scope.current !== requestScope ||
      currentReleaseID.current !== releaseId
    )
      return;
    // A terminal deletion can remove the file even if the readback fails
    // (including a partially successful release deletion).
    const invalidateCurrentTags = isTerminalOperation(snapshot.state);
    if (target === "release") {
      void refreshReleaseDetail(requestScope).catch(() => undefined);
      void Promise.all(
        (release?.tracks ?? []).map((track) =>
          refreshPosition(track.id, invalidateCurrentTags).catch(
            () => undefined,
          ),
        ),
      );
      if (snapshot.state === "succeeded") window.location.hash = "/library";
      return;
    }
    if (targetPositionId) {
      void refreshPosition(targetPositionId, invalidateCurrentTags).catch(
        () => undefined,
      );
      void refreshReleaseDetail(requestScope).catch(() => undefined);
    }
  }

  if (error)
    return (
      <LibraryReleaseBinder
        locale={locale}
        selection={{ kind: "unavailable" }}
        overview={{
          libraryHref: "#/library",
          heading: null,
          unavailable: {
            status: "error",
            title: text("library"),
            message: displayText(error),
            action: {
              label: text("incoming"),
              onPress: () => {
                window.location.hash = "/incoming-groups";
              },
            },
          },
        }}
        positions={[]}
      >
        {children}
      </LibraryReleaseBinder>
    );
  if (!release || loadedReleaseID !== releaseId)
    return (
      <LibraryReleaseBinder
        locale={locale}
        selection={{ kind: "unavailable" }}
        overview={{
          libraryHref: "#/library",
          heading: null,
          unavailable: { status: "loading", message: text("loadingRelease") },
        }}
        positions={[]}
      >
        {children}
      </LibraryReleaseBinder>
    );
  const releaseRenderScope = scope.current;
  const selectedCoverGeneration =
    selectedCover?.scope === releaseRenderScope &&
    selectedCover.releaseID === releaseId
      ? selectedCover.generation
      : undefined;
  const selectedTrack = positionId
    ? (release.tracks ?? []).find((track) => track.id === positionId)
    : undefined;
  const visibleTracks = positionId
    ? selectedTrack
      ? [selectedTrack]
      : []
    : (release.tracks ?? []);
  const positionLabels = new Map(
    (release.tracks ?? []).map((track) => [
      track.id,
      `${track.displayed_number.trim() || track.position}. ${track.title}`,
    ]),
  );
  const showPosition = Boolean(selectedTrack);
  const currentRefresh = musicBrainzRefresh.scope === scope.current;
  const refreshBusy =
    currentRefresh && (musicBrainzRefresh.pending || musicBrainzRefresh.active);
  const issue = release.musicbrainz_issue;
  const providerRefresh: TrackProviderRefreshModel = {
    rematch,
    issue:
      issue?.status === "not_found"
        ? text("musicBrainzNotFound")
        : issue?.status === "replacement_pending"
          ? withMusicBrainzConflict(
              locale,
              issue.replacement_mbid
                ? text("musicBrainzReplacementPending", {
                    mbid: issue.replacement_mbid,
                  })
                : text("musicBrainzReplacementPendingUnknown"),
              issue.conflict_reason,
            )
          : undefined,
    action: release.can_refresh_musicbrainz
      ? {
          label: text(
            refreshBusy ? "refreshMusicBrainzRunning" : "refreshMusicBrainz",
          ),
          disabled: Boolean(
            refreshBusy ||
              musicBrainzRefreshPending.current?.scope === scope.current,
          ),
          onPress: () => void refreshMusicBrainz(),
          pending:
            currentRefresh && musicBrainzRefresh.active
              ? text("waitingMusicBrainz")
              : undefined,
          notice:
            currentRefresh && musicBrainzRefresh.notice
              ? displayText(musicBrainzRefresh.notice)
              : undefined,
          error:
            currentRefresh && musicBrainzRefresh.error
              ? displayText(musicBrainzRefresh.error)
              : undefined,
        }
      : undefined,
    genreError: genreRefreshError ? displayText(genreRefreshError) : undefined,
  };
  const overviewMedia = releaseOverviewMedia(release, musicBrainzBaseURL);
  const overviewTracks = release.tracks ?? [];
  const everyPositionSelected =
    overviewTracks.length > 0 &&
    overviewTracks.every((track) => selectedPositions.has(track.id));
  const somePositionSelected = overviewTracks.some((track) =>
    selectedPositions.has(track.id),
  );
  const positionSelection = (positionID: string) => ({
    isSelected: selectedPositions.has(positionID),
    onChange: (selected: boolean) =>
      changePositionSelection([positionID], selected),
  });
  // The release table is the one selection surface; every row carries the same
  // release-scoped state so edition and position routes share it.
  const linkedTracks = (
    rows: readonly LibraryArtistReleaseTrackRow[] | undefined,
  ) => rows?.map((row) => ({ ...row, selection: positionSelection(row.id) }));
  const overviewDurationSeconds =
    overviewTracks.length > 0 &&
    overviewTracks.every((track) => track.duration_ms != null)
      ? overviewTracks.reduce(
          (total, track) => total + (track.duration_ms ?? 0),
          0,
        ) / 1000
      : null;
  const overviewArtistHref = release.primary_artist.effective_artist_id
    ? libraryArtistRouteHref(release.primary_artist.effective_artist_id)
    : undefined;
  const releasePrimaryArtistResolved = Boolean(
    release.primary_artist.effective_artist_id,
  );
  const primaryArtistResolutionTrack =
    overviewTracks.find(
      (track) => track.id === resolvePrimaryArtistPositionId,
    ) ??
    overviewTracks.find(
      (track) => !track.publication && track.sources?.length,
    ) ??
    overviewTracks[0];
  const overviewPrimaryArtistResolution =
    !positionId && resolvePrimaryArtist && primaryArtistResolutionTrack
      ? {
          ready: releasePrimaryArtistResolved,
          trackHref: libraryPositionHref(
            releaseId,
            primaryArtistResolutionTrack.id,
            { tab: "publication", from: "publication-queue" },
          ),
          backHref: publicationQueueHref,
        }
      : undefined;
  const overviewHeading: ReleaseOverviewHeading = {
    title: release.title,
    providerHref: musicBrainzProviderHref(
      musicBrainzBaseURL,
      "release",
      release.provider_links,
    ),
    artwork: {
      // The chosen original cover stays authoritative. Without one, the exact
      // same-origin cached provider front can stand in; it never selects or
      // applies an artwork for publication and the editor trigger stays usable.
      imageSrc: selectedCoverGeneration
        ? getGetLibraryReleaseCoverImageUrl(releaseId, selectedCoverGeneration)
        : (exactMusicBrainzReleaseArtworkURL(release.provider_links) ??
          undefined),
      imageAlt: selectedCoverGeneration
        ? releaseCoverEditorCopy[locale].selectedCoverAlt
        : release.title,
    },
    counts: {
      positions: overviewTracks.length,
      published: overviewTracks.filter((track) => Boolean(track.publication))
        .length,
    },
    durationSeconds: overviewDurationSeconds,
    selection: {
      isSelected: everyPositionSelected,
      isIndeterminate: somePositionSelected && !everyPositionSelected,
      isDisabled: !overviewTracks.length,
      onChange: (selected) =>
        changePositionSelection(
          overviewTracks.map((track) => track.id),
          selected,
        ),
    },
  };
  const overviewPrimaryArtist =
    (release.artists?.length ?? 0) > 1
      ? {
          selectedId: release.primary_artist.selected_artist_id,
          options: uniqueArtists(release.artists).map((artist) => ({
            id: artist.artist_id,
            name: artist.credit_name || artist.artist_name || "",
          })),
          disabled: releasePrimaryArtistSaving,
          onChange: (id: string | null) => void selectReleasePrimaryArtist(id),
          error: releasePrimaryArtistError
            ? displayText(releasePrimaryArtistError)
            : undefined,
        }
      : undefined;
  const publicationAuthority = [
    release.metadata_revision,
    genreContextGeneration,
    ...overviewTracks.map(
      (track) => positions[track.id]?.publication?.current_generation ?? "",
    ),
  ].join(":");
  const overviewPublication = !positionId ? (
    <AggregatePublicationPreview
      key={releaseId}
      positions={visibleTracks.map((track) => ({
        id: track.id,
        label: `${track.displayed_number.trim() || track.position}. ${track.title}`,
        current: Boolean(
          positions[track.id]?.publication?.current_path ||
            positions[track.id]?.publication?.current_generation,
        ),
      }))}
      selectedIds={selectedPositions}
      preview={publicationPreview}
      authority={publicationAuthority}
      controllers={aggregateControllers.current}
      states={aggregateStates}
    />
  ) : undefined;
  const overviewDeletion = !positionId ? (
    <LibraryDeletionControl
      target={{ type: "release", releaseId }}
      releaseTitle={release.title}
      positionLabels={positionLabels}
      onSnapshot={(snapshot) =>
        handleDeletionSnapshot("release", snapshot, releaseRenderScope)
      }
    />
  ) : undefined;
  const workspaceSelection: LibraryReleaseWorkspaceSelection = selectedTrack
    ? { kind: "position", positionId: selectedTrack.id }
    : positionId
      ? {
          kind: "missing",
          notFound: {
            message: text("positionNotFound"),
            releaseHref: libraryReleaseHref(releaseId),
            releaseLabel: text("fullRelease"),
          },
        }
      : { kind: "edition" };
  const overview: LibraryReleaseOverviewModel = {
    libraryHref: "#/library",
    heading: overviewHeading,
    artistHref: overviewArtistHref,
    credentials: releaseOverviewCredits(release.artists),
    media: overviewMedia.media.map((medium) => ({
      ...medium,
      tracks: linkedTracks(medium.tracks) ?? medium.tracks,
    })),
    fallbackTracks: linkedTracks(overviewMedia.fallbackTracks),
    unassignedTracks: linkedTracks(overviewMedia.unassignedTracks),
    primaryArtist: overviewPrimaryArtist,
    primaryArtistResolution: overviewPrimaryArtistResolution,
    metadataEditor: {
      bind: (children: ReactNode, visible: boolean) => (
        <ReleaseMetadataEditor
          releaseId={releaseId}
          refreshToken={`${scope.current.generation}:${release.metadata_revision}:${genreContextGeneration}`}
          onSaved={refreshAfterMetadataSave}
          visible={visible}
        >
          {children}
        </ReleaseMetadataEditor>
      ),
    },
    publication: overviewPublication,
    deletion: overviewDeletion,
    cover: {
      bind: (children: ReactNode) => (
        <ReleaseCoverEditor
          releaseId={releaseId}
          epoch={
            Object.values(positions).find(
              (position) => position.publication?.active_epoch,
            )?.publication?.active_epoch
          }
          onOperationsAdmitted={(operations) => {
            // The callback belongs to the release scope that rendered this
            // editor. A late 202 from a previous release must not mark
            // positions in the new release; same-release modal-close
            // admissions keep the same scope and still apply.
            if (
              !mounted.current ||
              scope.current !== releaseRenderScope ||
              currentReleaseID.current !== releaseId
            )
              return;
            setPositions((current) => {
              if (
                !mounted.current ||
                scope.current !== releaseRenderScope ||
                currentReleaseID.current !== releaseId
              )
                return current;
              const next = { ...current };
              for (const operation of operations) {
                next[operation.position_id] = {
                  ...next[operation.position_id],
                  applyOperationID: operation.operation_id,
                  applying: true,
                  notice: libraryReleaseText("coverApplyAdmitted"),
                };
              }
              return next;
            });
          }}
          onAuthorityConflict={() => {
            // An apply/retry conflict means the frozen publication epoch is
            // stale. Re-read the release and its publications for this exact
            // scope; the editor already surfaces the conflict, so a failed
            // refresh must not become an unhandled rejection.
            void (async () => {
              try {
                const detail = await refreshReleaseDetail(releaseRenderScope);
                if (
                  !detail ||
                  !mounted.current ||
                  scope.current !== releaseRenderScope
                )
                  return;
                await Promise.all(
                  (detail.tracks ?? []).map((track) =>
                    refreshPosition(track.id).catch(() => undefined),
                  ),
                );
              } catch {
                // Keep the existing conflict notice; a later retry re-reads.
              }
            })();
          }}
          onCoverSnapshot={(snapshotReleaseID, generation) => {
            if (
              scope.current !== releaseRenderScope ||
              snapshotReleaseID !== releaseId
            )
              return;
            setSelectedCover({
              scope: releaseRenderScope,
              releaseID: snapshotReleaseID,
              generation,
            });
          }}
        >
          {children}
        </ReleaseCoverEditor>
      ),
    },
  };
  return (
    <LibraryReleaseBinder<FirstPublicationPreviewBinderProps>
      locale={locale}
      selection={workspaceSelection}
      overview={overview}
      overviewProviderRefresh={showPosition ? undefined : providerRefresh}
      positions={(release.tracks ?? []).map(
        (
          track,
        ): LibraryReleasePositionEntry<FirstPublicationPreviewBinderProps> => {
          const showWorkspace = positionId === track.id;
          const renderScope = scope.current;
          const position = positions[track.id];
          const publication = position?.publication;
          const currentTags =
            publication?.current_generation && !position?.readError
              ? publication.current_metadata?.tags
              : undefined;
          const hasCurrentPublication = publication
            ? Boolean(
                publication.current_generation || publication.current_path,
              )
            : Boolean(track.publication?.generation);
          const inspection =
            showWorkspace &&
            tagInspection?.releaseId === releaseId &&
            tagInspection.positionId === track.id
              ? tagInspection
              : undefined;
          const inspectedSource = (track.sources ?? []).find(
            (source) => source.media_variant_id === inspection?.variantId,
          );
          const currentDeletionIdentity =
            publication?.current_generation ??
            publication?.current_path ??
            track.publication?.generation ??
            track.publication?.relative_path;
          if (currentDeletionIdentity)
            deletionIdentityByPosition.current.set(
              track.id,
              currentDeletionIdentity,
            );
          // Once the position is read, its snapshot supersedes release detail,
          // including when it reports that publication was removed.
          const publicationSummary = publication
            ? {
                relative_path: publication.current_path,
                validated_at: publication.current_validated_at,
                codec: publication.current_audio?.codec,
                container: publication.current_audio?.container,
                generation: publication.current_generation,
              }
            : track.publication;
          const lyricsField =
            position?.metadata?.envelope.desired.synced_lyrics;
          const hasManualLyrics =
            lyricsField?.authority === "manual" &&
            ["value", "explicit_empty"].includes(lyricsField.state);
          const credits = track.artists ?? [];
          const recordingId = track.recording_id;
          const editorRefreshToken = `${scope.current.generation}:${release.metadata_revision}:${genreContextGeneration}`;

          function isPositionScopeCurrent() {
            return (
              mounted.current &&
              currentReleaseID.current === releaseId &&
              scope.current === renderScope
            );
          }

          function refreshReadState() {
            if (!isPositionScopeCurrent()) return;
            void refreshPosition(track.id).catch((reason: unknown) => {
              if (!isPositionScopeCurrent()) return;
              setPositions((current) => {
                if (!isPositionScopeCurrent()) return current;
                return {
                  ...current,
                  [track.id]: {
                    ...current[track.id],
                    readError: libraryReleaseError(
                      reason,
                      "publicationRefreshFailed",
                    ),
                  },
                };
              });
            });
          }
          const displayNumber =
            track.displayed_number.trim() || String(track.position);
          const artist = credits
            .map(
              (credit, index) =>
                `${credit.credit_name || credit.artist_name}${index < credits.length - 1 ? (credit.join_phrase ?? " ") : ""}`,
            )
            .join("");
          const sourceTags =
            inspectedSourceTags?.state === "saved" &&
            inspectedSourceTags.positionId === track.id &&
            inspectedSourceTags.tags
              ? {
                  [inspectedSourceTags.variantId]: inspectedSourceTags.tags,
                }
              : undefined;
          const metadataFacts = [
            {
              id: "artists",
              label: locale === "ru" ? "Исполнители" : "Artists",
              value: artist || "—",
            },
            {
              id: "genres",
              label: locale === "ru" ? "Жанры" : "Genres",
              value: metadataGenreNames(position?.metadata) || "—",
            },
          ];
          const queueBackHref =
            showWorkspace && from === "publication-queue"
              ? publicationQueueHref
              : undefined;
          const publicationView: TrackScreenPublicationView = {
            published: hasCurrentPublication,
            output: publicationSummary?.relative_path
              ? {
                  label:
                    publicationSummary.relative_path.split(/[/\\]/).at(-1) ||
                    publicationSummary.relative_path,
                  summary: [
                    publicationSummary.codec,
                    publicationSummary.container,
                  ]
                    .filter(Boolean)
                    .join(" · "),
                }
              : undefined,
            current: hasCurrentPublication
              ? {
                  details: {
                    path: publicationSummary?.relative_path,
                    container: publicationSummary?.container,
                    codec: publicationSummary?.codec,
                    observed: publicationSummary?.validated_at
                      ? {
                          kind: "verified",
                          value: publicationSummary.validated_at,
                        }
                      : undefined,
                  },
                  generation: publicationSummary?.generation,
                  cover: publication?.current_generation
                    ? {
                        state: publication.current_assets?.cover.state,
                        sha256: publication.current_assets?.cover.sha256,
                      }
                    : undefined,
                  lyrics: publication
                    ? (publication.current_assets?.lyrics.state ??
                      text("lyricsUnknown"))
                    : undefined,
                  tags: currentTags,
                }
              : undefined,
            coverEmbedding:
              publication?.current_generation && publication.cover_embedding
                ? {
                    outcome: publication.cover_embedding.outcome,
                    warningCode: publication.cover_embedding.warning_code,
                  }
                : undefined,
            lyricsResult: publication?.initial_lyrics
              ? {
                  outcome: publication.initial_lyrics.outcome,
                  source: publication.initial_lyrics.source,
                  resolutionWarningCode:
                    publication.initial_lyrics.resolution_warning_code,
                  outcomeWarningCode:
                    publication.initial_lyrics.outcome_warning_code,
                }
              : undefined,
            cleanupWarnings: publication?.source_cleanup_warnings?.map(
              (warning) => ({
                key: warning.original_operation_id,
                message: warning.safe_error,
                canRetry: warning.can_retry,
                retryPending: Boolean(
                  position?.cleanupRetryPendingIDs?.includes(
                    warning.original_operation_id,
                  ),
                ),
                disabled:
                  Boolean(position?.readError) ||
                  cleanupRetryLocks.current.has(warning.original_operation_id),
                running: Boolean(
                  warning.active_retry_operation_id &&
                    !finishedOperations.current.has(
                      warning.active_retry_operation_id,
                    ),
                ),
                onRetry: () =>
                  void retryCleanup(track.id, warning.original_operation_id),
              }),
            ),
            activity: publication?.active_attempt
              ? {
                  kind: "operation",
                  stage: publication.active_attempt.stage,
                  state: publication.active_attempt.state,
                }
              : publication?.manual_lyrics?.pending
                ? { kind: "savedLyricsPending" }
                : { kind: "none" },
            receipt: publication?.manual_lyrics_receipt
              ? {
                  desiredState: publication.manual_lyrics_receipt.desired_state,
                  confirmedGeneration:
                    publication.manual_lyrics_receipt.confirmed_generation,
                  publishedGeneration:
                    publication.manual_lyrics_receipt.published_generation,
                  warningCode: publication.manual_lyrics_receipt.warning_code,
                }
              : undefined,
            notice: position?.notice ? displayText(position.notice) : undefined,
            error: position?.error ? displayText(position.error) : undefined,
            readError: position?.readError
              ? {
                  text: displayText(position.readError),
                  onRefresh: refreshReadState,
                }
              : undefined,
          };
          const technicalView: TrackScreenTechnicalView = {
            position: displayNumber,
            title: track.title,
            durationMs: track.duration_ms ?? null,
            recordingTitle: track.recording_title,
            current: publicationView.current,
          };
          const contextualPublication:
            | ContextPublicationPreviewSource<FirstPublicationPreviewBinderProps>
            | undefined =
            !publication?.active_attempt &&
            !position?.firstPublicationOperationID
              ? {
                  key: track.id,
                  Component: FirstPublicationPreview,
                  props: {
                    releaseId,
                    positionId: track.id,
                    aggregateManaged: !showWorkspace,
                    comparisonOnly: Boolean(
                      publication?.current_path ||
                        publication?.current_generation,
                    ),
                    refreshToken: `${scope.current.generation}:${release.metadata_revision}:${genreContextGeneration}:${publication?.current_generation ?? ""}`,
                    onAdmitted: (operationID) => {
                      if (!isPositionScopeCurrent()) return;
                      setPositions((current) => {
                        if (!isPositionScopeCurrent()) return current;
                        return {
                          ...current,
                          [track.id]: {
                            ...current[track.id],
                            firstPublicationOperationID: operationID,
                          },
                        };
                      });
                      refreshReadState();
                    },
                    onRefresh: refreshReadState,
                    ...aggregateCallbacksFor(track.id),
                  },
                }
              : undefined;
          return {
            id: track.id,
            screen: {
              providerRefresh,
              recordingIssue: musicBrainzIssueText(
                locale,
                "recording",
                track.recording_musicbrainz_issue,
              ),
              recordingRematch:
                track.id === recordingTrack?.id ? recordingRematch : undefined,
              queueBackHref,
              tab: showWorkspace ? tab : undefined,
              onTabChange: showWorkspace
                ? (nextTab) => {
                    const href = libraryPositionHref(releaseId, track.id, {
                      tab: nextTab === "overview" ? undefined : nextTab,
                      from,
                    });
                    if (window.location.hash !== href)
                      window.location.hash = href.slice(1);
                  }
                : undefined,
              metadataFacts: showWorkspace ? metadataFacts : undefined,
              heading: showWorkspace
                ? {
                    displayNumber,
                    title: track.title,
                    artist,
                    releaseTitle: release.title,
                    releaseHref: libraryReleaseHref(release.id),
                    libraryHref: "#/library",
                    providerHref: musicBrainzProviderHref(
                      musicBrainzBaseURL,
                      "recording",
                      track.recording_provider_links,
                    ),
                  }
                : undefined,
              sources: showWorkspace
                ? {
                    position: displayNumber,
                    items: positionSourceItems(track, locale, {
                      tags: sourceTags,
                    }),
                    inspection: {
                      value: inspection?.open
                        ? inspectedSource?.media_variant_id
                        : undefined,
                      onChange: (variantId) =>
                        setTagInspection({
                          releaseId,
                          positionId: track.id,
                          variantId,
                          open: true,
                        }),
                    },
                  }
                : undefined,
              editors: {
                positionNumber: track.displayed_number,
                credits: releaseCreditViews(credits),
                genre: recordingId
                  ? {
                      bind: (children: ReactNode) => (
                        <GenreMetadataEditor
                          owner="recording"
                          ownerId={recordingId}
                          refreshToken={editorRefreshToken}
                          onSaved={refreshAfterMetadataSave}
                        >
                          {children}
                        </GenreMetadataEditor>
                      ),
                    }
                  : undefined,
                metadata: {
                  recording: recordingId
                    ? {
                        bind: (children: ReactNode) => (
                          <ScopedLibraryMetadataEditor
                            scope="recording"
                            ownerId={recordingId}
                            refreshToken={editorRefreshToken}
                            onSaved={refreshAfterMetadataSave}
                          >
                            {children}
                          </ScopedLibraryMetadataEditor>
                        ),
                      }
                    : undefined,
                  position: {
                    bind: (children: ReactNode) => (
                      <ScopedLibraryMetadataEditor
                        scope="position"
                        ownerId={track.id}
                        releaseId={releaseId}
                        refreshToken={editorRefreshToken}
                        onSaved={refreshAfterMetadataSave}
                      >
                        {children}
                      </ScopedLibraryMetadataEditor>
                    ),
                  },
                },
                primaryArtist:
                  credits.length > 1
                    ? {
                        selectedId: track.primary_artist.selected_artist_id,
                        options: uniqueArtists(credits).map((artist) => ({
                          id: artist.artist_id,
                          name: artist.credit_name || artist.artist_name || "",
                        })),
                        disabled: !position?.metadata || position.writePending,
                        onChange: (id) =>
                          void selectPrimaryArtist(track.id, id),
                      }
                    : undefined,
                lyrics: {
                  value: position?.lyrics ?? "",
                  onChange: (value) => {
                    lyricsEditGenerations.current.set(
                      track.id,
                      (lyricsEditGenerations.current.get(track.id) ?? 0) + 1,
                    );
                    setPositions((current) => {
                      const position = current[track.id];
                      return {
                        ...current,
                        [track.id]: {
                          ...position,
                          lyrics: value,
                          draftDirty: true,
                          draftRevision:
                            position?.draftDirty &&
                            position.draftRevision !== undefined
                              ? position.draftRevision
                              : position?.metadata?.revision,
                        },
                      };
                    });
                  },
                  saveDisabled:
                    !position?.metadata ||
                    Boolean(
                      position.writePending ||
                        position.saving ||
                        position.readError,
                    ),
                  applyDisabled:
                    !publication?.can_apply_manual_lyrics ||
                    !hasManualLyrics ||
                    Boolean(
                      position?.readError ||
                        position?.applyOperationID ||
                        publication.active_attempt ||
                        position?.applying,
                    ),
                  onSave: () => void saveLyrics(track.id),
                  onClear: () => void saveLyrics(track.id, true),
                  onApply: () => void applyLyrics(track.id),
                },
              },
              publication: publicationView,
              contextualPublication,
              deletion: showWorkspace ? (
                <LibraryDeletionControl
                  target={{
                    type: "publication",
                    releaseId,
                    positionId: track.id,
                  }}
                  releaseTitle={release.title}
                  targetIdentity={deletionIdentityByPosition.current.get(
                    track.id,
                  )}
                  positionLabel={`${track.displayed_number.trim() || track.position}. ${track.title}`}
                  positionLabels={positionLabels}
                  showButton={hasCurrentPublication}
                  onSnapshot={(snapshot) =>
                    handleDeletionSnapshot(
                      "publication",
                      snapshot,
                      renderScope,
                      track.id,
                    )
                  }
                />
              ) : undefined,
              technical: showWorkspace ? technicalView : undefined,
              tags: showWorkspace
                ? {
                    open: inspection?.open ?? false,
                    onOpenChange: (open) => {
                      if (open === (inspection?.open ?? false)) return;
                      setTagInspection({
                        releaseId,
                        positionId: track.id,
                        variantId: inspection?.variantId,
                        open,
                      });
                    },
                    sourceId: inspection?.open
                      ? inspection.variantId
                      : undefined,
                    comparison: (
                      <LibraryPositionTagEvidence
                        key={track.id}
                        locale={locale}
                        open={inspection?.open ?? false}
                        releaseId={releaseId}
                        positionId={track.id}
                        refreshToken={`${scope.current.generation}:${release.metadata_revision}:${genreContextGeneration}`}
                        source={inspectedSource}
                        current={
                          currentTags
                            ? { state: "saved", tags: currentTags }
                            : position?.readError
                              ? { state: "unavailable" }
                              : !publication
                                ? { state: "loading" }
                                : {
                                    state: hasCurrentPublication
                                      ? "unavailable"
                                      : "absent",
                                  }
                        }
                      />
                    ),
                  }
                : undefined,
            },
            notice:
              !positionId && position?.readError
                ? {
                    message: displayText(position.readError),
                    onRefresh: refreshReadState,
                  }
                : undefined,
          };
        },
      )}
    >
      {children}
    </LibraryReleaseBinder>
  );
}
