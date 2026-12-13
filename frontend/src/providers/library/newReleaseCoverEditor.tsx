import { useEffect, useEffectEvent, useRef, useState } from "react";
import {
  applyLibraryReleaseCover,
  getGetLibraryReleaseCoverImageUrl,
  getLibraryReleaseCover,
  getLibraryReleaseCoverCandidates,
  getLibraryReleaseCoverGallery,
  retryLibraryReleaseCover,
  retryLibraryReleaseCoverGallery,
  saveLibraryReleaseCover,
  selectLibraryReleaseCoverCandidate,
} from "../../api/generated/client";
import type {
  ReleaseCoverGalleryStatus,
  ReleaseCoverPositionOperation,
  ReleaseCoverSummary,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import {
  type LibraryReleaseMessage,
  type LibraryReleaseText,
  LocalizedLibraryReleaseError,
  libraryReleaseError,
  libraryReleaseText,
  renderLibraryReleaseText,
} from "../../ui/features/library/libraryReleaseMessages";
import type { ReleaseCoverEditorModel } from "../../ui/features/library/ReleaseCoverEditorOutlet";
import type { ReleaseCoverCandidateChoice } from "../../ui/features/library/ReleaseCoverEditorView";
import { useDataChangeSubscription } from "../live/dataChanges";

type Props = {
  releaseId: string;
  /** Current exact MusicBrainz binding, or null when the host knows there is none. */
  releaseMBID?: string | null;
  epoch?: string;
  onOperationsAdmitted: (operations: ReleaseCoverPositionOperation[]) => void;
  /**
   * Publication authority may be stale after an apply or retry conflict. The
   * release host refreshes its publication snapshot so the next attempt sends
   * the current epoch.
   */
  onAuthorityConflict?: () => void;
  onCoverSnapshot?: (releaseId: string, selectedGeneration?: string) => void;
};

function errorMessage(data: unknown, status: number): Error {
  const detail =
    typeof data === "object" &&
    data !== null &&
    "detail" in data &&
    typeof data.detail === "string"
      ? data.detail
      : "";
  if (detail) return new Error(detail);
  return new LocalizedLibraryReleaseError(
    libraryReleaseText("requestFailed", { status }),
  );
}

type CandidateLoad =
  | { status: "idle" }
  | { status: "loading" }
  | { status: "pending" }
  | { status: "loaded"; items: ReleaseCoverCandidateChoice[] }
  | { status: "error"; text: LibraryReleaseText };

type PickerSession = {
  editionKey: string;
  read?: AbortController;
  retryPending?: boolean;
};

type PickerSnapshot = {
  session: PickerSession;
  candidates: CandidateLoad;
  gallery?: ReleaseCoverGalleryStatus;
  galleryReadFailed?: boolean;
  retryStatus?: "submitting" | "accepted" | "unchanged" | "error";
  retryBusy?: boolean;
  acceptedCount?: number;
};

/** Local preview only; nothing reaches the server before Apply. */
type CoverDraft =
  | {
      kind: "candidate";
      releaseId: string;
      pickerSession: PickerSession;
      id: string;
      thumbnailSrc: string;
    }
  | { kind: "file"; releaseId: string; file: File };

type RequestScope = { releaseId: string; generation: number };

type StageResult =
  | { status: "staged"; cover: ReleaseCoverSummary }
  | { status: "failed" };

function imageData(bytes: Uint8Array): string {
  let binary = "";
  const chunk = 0x8000;
  for (let offset = 0; offset < bytes.length; offset += chunk) {
    binary += String.fromCharCode(...bytes.subarray(offset, offset + chunk));
  }
  return btoa(binary);
}

function acceptableImage(file: File): boolean {
  return file.type === "image/png" || file.type === "image/jpeg";
}

export function useReleaseCoverEditorModel({
  releaseId,
  releaseMBID,
  epoch,
  onOperationsAdmitted,
  onAuthorityConflict,
  onCoverSnapshot,
}: Props): ReleaseCoverEditorModel {
  const { locale } = useI18n();
  const displayText = (value: LibraryReleaseText) =>
    renderLibraryReleaseText(locale, value);
  const requestScope = useRef({ releaseId, generation: 0 });
  if (requestScope.current.releaseId !== releaseId)
    requestScope.current = {
      releaseId,
      generation: requestScope.current.generation + 1,
    };
  const [cover, setCover] = useState<ReleaseCoverSummary>();
  const [draft, setDraft] = useState<CoverDraft>();
  /** Pending generation this host intends to promote on Apply. */
  const [applyTarget, setApplyTarget] = useState<string>();
  const [busy, setBusy] = useState(false);
  const editionKey = `${releaseId}:${releaseMBID ?? ""}`;
  const editionRef = useRef(editionKey);
  editionRef.current = editionKey;
  const pickerSession = useRef<PickerSession>(undefined);
  const [picker, setPicker] = useState<PickerSnapshot>();
  const openPicker =
    picker?.session.editionKey === editionKey ? picker : undefined;
  const candidateLoad = openPicker?.candidates ?? { status: "idle" };
  const [error, setError] = useState<LibraryReleaseText | "">("");
  const [notice, setNotice] = useState<LibraryReleaseText | "">("");
  const mounted = useRef(true);
  const onCoverSnapshotRef = useRef(onCoverSnapshot);
  const onAuthorityConflictRef = useRef(onAuthorityConflict);
  const isActive = (scope: RequestScope) =>
    mounted.current && requestScope.current === scope;
  useEffect(() => {
    onCoverSnapshotRef.current = onCoverSnapshot;
    onAuthorityConflictRef.current = onAuthorityConflict;
  }, [onCoverSnapshot, onAuthorityConflict]);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      pickerSession.current?.read?.abort();
      pickerSession.current = undefined;
    };
  }, []);

  useEffect(() => {
    const scope = requestScope.current;
    let active = true;
    setCover(undefined);
    setDraft(undefined);
    setApplyTarget(undefined);
    setBusy(false);
    setError("");
    setNotice("");
    void getLibraryReleaseCover(releaseId, { cache: "no-store" })
      .then((response) => {
        if (!active || !mounted.current || requestScope.current !== scope)
          return;
        if (response.status !== 200)
          throw errorMessage(response.data, response.status);
        setCover(response.data);
        onCoverSnapshotRef.current?.(
          releaseId,
          response.data.selected_generation,
        );
      })
      .catch((reason: unknown) => {
        if (active && mounted.current && requestScope.current === scope)
          setError(libraryReleaseError(reason, "loadCoverFailed"));
      });
    return () => {
      active = false;
    };
  }, [releaseId]);

  const imageURL = (generation?: string) =>
    generation
      ? getGetLibraryReleaseCoverImageUrl(releaseId, generation)
      : undefined;

  const isPickerActive = (session: PickerSession) =>
    mounted.current &&
    pickerSession.current === session &&
    editionRef.current === session.editionKey;

  function updatePicker(
    session: PickerSession,
    patch: Partial<Omit<PickerSnapshot, "session">>,
  ) {
    if (isPickerActive(session)) {
      setPicker((current) =>
        current?.session === session ? { ...current, ...patch } : current,
      );
    }
  }

  async function loadCandidates(signal: AbortSignal): Promise<CandidateLoad> {
    try {
      const response = await getLibraryReleaseCoverCandidates(releaseId, {
        cache: "no-store",
        signal,
      });
      if (response.status !== 200) {
        if (response.status === 503) {
          return { status: "pending" };
        }
        throw errorMessage(response.data, response.status);
      }
      const items = Array.isArray(response.data.items)
        ? response.data.items
        : [];
      return {
        status: "loaded",
        items: items.map((item) => ({
          id: item.id,
          front: item.front,
          back: item.back,
          types: item.types ?? [],
          comment: item.comment,
          thumbnailSrc: item.thumbnail_url,
        })),
      };
    } catch (reason) {
      return {
        status: "error",
        text: libraryReleaseError(reason, "loadCoverCandidatesFailed"),
      };
    }
  }

  async function loadGallery(signal: AbortSignal) {
    try {
      const response = await getLibraryReleaseCoverGallery(releaseId, {
        cache: "no-store",
        signal,
      });
      return response.status === 200 ? response.data : undefined;
    } catch {
      return undefined;
    }
  }

  async function refreshPicker(session: PickerSession, explicit = false) {
    if (!isPickerActive(session) || (session.read && !explicit)) return;
    session.read?.abort();
    const read = new AbortController();
    session.read = read;
    if (explicit) {
      setPicker((current) =>
        current?.session === session
          ? {
              ...current,
              candidates:
                current.candidates.status === "loaded"
                  ? current.candidates
                  : { status: "loading" },
            }
          : current,
      );
    }
    // Neither response gates the other: a ready image remains selectable
    // even when the gallery progress request is slow or fails.
    await Promise.all([
      loadCandidates(read.signal).then((candidates) => {
        if (!read.signal.aborted) updatePicker(session, { candidates });
      }),
      loadGallery(read.signal).then((gallery) => {
        if (read.signal.aborted) return;
        // Retain progress across failed reads, but don't use it as retry authority.
        updatePicker(
          session,
          gallery
            ? { gallery, galleryReadFailed: false }
            : { galleryReadFailed: true },
        );
      }),
    ]);
    if (session.read === read) session.read = undefined;
  }

  function revealCandidates() {
    if (pickerSession.current?.editionKey === editionKey) return;
    pickerSession.current?.read?.abort();
    const session = { editionKey };
    pickerSession.current = session;
    setPicker({
      session,
      candidates: { status: "loading" },
    });
    void refreshPicker(session);
  }

  function retryCandidates() {
    const session = pickerSession.current;
    if (session && !session.retryPending) void refreshPicker(session, true);
  }

  useDataChangeSubscription((changes) => {
    const session = pickerSession.current;
    if (
      session &&
      !session.retryPending &&
      changes.some(
        (change) =>
          change.scope === "all" ||
          (change.scope === "library-release" &&
            (!change.id || change.id === releaseId)),
      )
    ) {
      return refreshPicker(session);
    }
  });

  const gallery = openPicker?.gallery;
  const galleryReadFailed = openPicker?.galleryReadFailed;
  const galleryItems = gallery?.items ?? [];
  const downloading =
    gallery !== undefined &&
    (gallery.status === "pending" ||
      galleryItems.some((item) => item.status === "pending") ||
      (gallery.status === "unlisted" && candidateLoad.status === "pending"));
  const refreshDownloading = useEffectEvent(() => {
    const session = pickerSession.current;
    if (session && !session.retryPending) void refreshPicker(session);
  });
  useEffect(() => {
    if (!downloading) return;
    // Download progress need not emit a release data-change signal.
    const timer = window.setInterval(() => {
      if (!document.hidden) refreshDownloading();
    }, 5000);
    return () => window.clearInterval(timer);
  }, [downloading]);

  const galleryMBID = gallery?.release_mbid;
  const retryTargets =
    !galleryReadFailed &&
    galleryMBID &&
    (releaseMBID === undefined || galleryMBID === releaseMBID)
      ? galleryItems.flatMap((item) =>
          item.status === "exhausted" && item.exhausted_epoch
            ? [
                {
                  image_id: item.image_id,
                  exhausted_epoch: item.exhausted_epoch,
                },
              ]
            : [],
        )
      : [];

  async function retryMissing() {
    const session = openPicker?.session;
    if (
      !session ||
      !isPickerActive(session) ||
      session.retryPending ||
      !galleryMBID ||
      retryTargets.length === 0
    )
      return;
    session.retryPending = true;
    updatePicker(session, { retryStatus: "submitting", retryBusy: true });
    try {
      const response = await retryLibraryReleaseCoverGallery(releaseId, {
        expected_release_mbid: galleryMBID,
        targets: retryTargets,
      });
      if (!isPickerActive(session)) return;
      if (response.status !== 202 && response.status !== 204) {
        updatePicker(session, { retryStatus: "error" });
        if (response.status === 409) {
          // A relink may have happened before its detail update reached us.
          // Re-read and let the next explicit action use a fresh witness.
          await refreshAfterRetry(session);
        }
        return;
      }
      updatePicker(session, {
        retryStatus: response.status === 202 ? "accepted" : "unchanged",
        acceptedCount:
          response.status === 202 ? response.data.accepted_count : undefined,
      });
      await refreshAfterRetry(session);
    } catch {
      updatePicker(session, { retryStatus: "error" });
    } finally {
      session.retryPending = false;
      updatePicker(session, { retryBusy: false });
    }
  }

  function refreshAfterRetry(session: PickerSession) {
    session.read?.abort();
    session.read = undefined;
    return refreshPicker(session);
  }

  async function refreshCoverAuthority(
    scope: RequestScope,
  ): Promise<ReleaseCoverSummary | undefined> {
    const refreshed = await getLibraryReleaseCover(releaseId, {
      cache: "no-store",
    });
    if (!isActive(scope)) return undefined;
    if (refreshed.status !== 200)
      throw errorMessage(refreshed.data, refreshed.status);
    setCover(refreshed.data);
    onCoverSnapshotRef.current?.(releaseId, refreshed.data.selected_generation);
    return refreshed.data;
  }

  function chooseCandidate(candidateID: string) {
    if (
      busy ||
      !openPicker ||
      !isPickerActive(openPicker.session) ||
      candidateLoad.status !== "loaded"
    )
      return;
    const candidate = candidateLoad.items.find(
      (item) => item.id === candidateID,
    );
    if (!candidate) return;
    setDraft({
      kind: "candidate",
      releaseId,
      pickerSession: openPicker.session,
      id: candidate.id,
      thumbnailSrc: candidate.thumbnailSrc,
    });
    setError("");
    setNotice("");
  }

  function stageUpload(file: File) {
    if (busy || !acceptableImage(file)) return;
    setDraft({ kind: "file", releaseId, file });
    setError("");
    setNotice("");
  }

  function dismiss() {
    pickerSession.current?.read?.abort();
    pickerSession.current = undefined;
    setPicker(undefined);
    setDraft(undefined);
    setError("");
    setNotice("");
  }

  async function failStageConflict(scope: RequestScope): Promise<StageResult> {
    try {
      if (!(await refreshCoverAuthority(scope))) return { status: "failed" };
    } catch (reason) {
      if (isActive(scope))
        setError(libraryReleaseError(reason, "coverCandidateRefreshFailed"));
      return { status: "failed" };
    }
    if (isActive(scope)) setError(libraryReleaseText("coverCandidateConflict"));
    return { status: "failed" };
  }

  /**
   * Persist one local draft through the existing pending-cover workflow and
   * return the authority it produced. The caller applies exactly this
   * generation, so a previous server-side pending cover can never be promoted
   * by mistake.
   */
  async function stageDraft(
    scope: RequestScope,
    currentRevision: number,
    target: CoverDraft,
  ): Promise<StageResult> {
    if (target.kind === "file") {
      const bytes = new Uint8Array(await target.file.arrayBuffer());
      if (!isActive(scope)) return { status: "failed" };
      const saved = await saveLibraryReleaseCover(releaseId, {
        expected_revision: currentRevision,
        image: imageData(bytes),
        mime: target.file.type,
      });
      if (!isActive(scope)) return { status: "failed" };
      if (saved.status === 409) return failStageConflict(scope);
      if (saved.status !== 200) throw errorMessage(saved.data, saved.status);
      return { status: "staged", cover: saved.data };
    }
    const selected = await selectLibraryReleaseCoverCandidate(
      releaseId,
      target.id,
      { expected_revision: currentRevision },
    );
    if (!isActive(scope)) return { status: "failed" };
    if (selected.status === 409) return failStageConflict(scope);
    if (selected.status !== 200)
      throw errorMessage(selected.data, selected.status);
    return { status: "staged", cover: selected.data };
  }

  async function applyCover() {
    if (!cover || cover.release_id !== releaseId || !epoch || busy) return;
    const chosen = activeDraft;
    if (!chosen && !cover.pending_generation) return;
    if (!chosen && applyTarget && cover.pending_generation !== applyTarget) {
      setError(libraryReleaseText("coverCandidateConflict"));
      return;
    }
    const scope = requestScope.current;
    let failureKey: LibraryReleaseMessage = "applyCoverFailed";
    setBusy(true);
    setError("");
    setNotice("");
    try {
      let staged = cover;
      let intended = chosen
        ? undefined
        : (applyTarget ?? cover.pending_generation);
      if (chosen) {
        failureKey =
          chosen.kind === "candidate"
            ? "selectCoverCandidateFailed"
            : "saveCoverFailed";
        const result = await stageDraft(scope, cover.revision, chosen);
        if (!isActive(scope) || result.status === "failed") return;
        staged = result.cover;
        if (!staged.pending_generation) {
          setCover(staged);
          setError(libraryReleaseText("applyCoverFailed"));
          return;
        }
        // The draft is now the server pending cover; further attempts apply
        // that exact generation instead of staging the file again.
        intended = staged.pending_generation;
        setCover(staged);
        setDraft(undefined);
        failureKey = "applyCoverFailed";
      }
      if (!intended) {
        setError(libraryReleaseText("applyCoverFailed"));
        return;
      }
      setApplyTarget(intended);
      const response = await applyLibraryReleaseCover(releaseId, {
        expected_epoch: epoch,
        expected_revision: staged.revision,
        expected_pending_generation: intended,
      });
      if (!isActive(scope)) return;
      if (response.status !== 202) {
        if (response.status === 409) {
          let refreshed: ReleaseCoverSummary | undefined;
          try {
            refreshed = await refreshCoverAuthority(scope);
          } catch {
            // The surfaced apply conflict already tells the user to retry.
          }
          if (isActive(scope)) {
            onAuthorityConflictRef.current?.();
            if (refreshed && refreshed.pending_generation !== intended) {
              // Another client replaced the staged pending cover. Keep the
              // intended generation fenced and require a new explicit choice.
              throw new LocalizedLibraryReleaseError(
                libraryReleaseText("coverCandidateConflict"),
              );
            }
          }
        }
        throw errorMessage(response.data, response.status);
      }
      setApplyTarget(undefined);
      const operations = response.data.operations ?? [];
      onOperationsAdmitted(operations);
      setNotice(
        libraryReleaseText("coverApplyStarted", { count: operations.length }),
      );
      try {
        await refreshCoverAuthority(scope);
      } catch (reason) {
        if (isActive(scope))
          setError(libraryReleaseError(reason, "loadCoverFailed"));
      }
    } catch (reason) {
      if (isActive(scope)) setError(libraryReleaseError(reason, failureKey));
    } finally {
      if (isActive(scope)) setBusy(false);
    }
  }

  async function retrySelected() {
    if (
      !cover ||
      cover.release_id !== releaseId ||
      !cover.selected_generation ||
      !epoch ||
      busy
    )
      return;
    const scope = requestScope.current;
    setBusy(true);
    setError("");
    setNotice("");
    try {
      const response = await retryLibraryReleaseCover(releaseId, {
        expected_epoch: epoch,
        expected_revision: cover.revision,
        expected_selected_generation: cover.selected_generation,
      });
      if (!isActive(scope)) return;
      if (response.status !== 202) {
        if (response.status === 409) {
          try {
            await refreshCoverAuthority(scope);
          } catch {
            // The surfaced retry conflict already tells the user to retry.
          }
          if (isActive(scope)) onAuthorityConflictRef.current?.();
        }
        throw errorMessage(response.data, response.status);
      }
      const operations = response.data.operations ?? [];
      onOperationsAdmitted(operations);
      setNotice(
        libraryReleaseText("coverApplyStarted", { count: operations.length }),
      );
      try {
        await refreshCoverAuthority(scope);
      } catch (reason) {
        if (isActive(scope))
          setError(libraryReleaseError(reason, "loadCoverFailed"));
      }
    } catch (reason) {
      if (isActive(scope))
        setError(libraryReleaseError(reason, "applyCoverFailed"));
    } finally {
      if (isActive(scope)) setBusy(false);
    }
  }

  const activeDraft =
    draft?.releaseId === releaseId &&
    (draft.kind === "file" || draft.pickerSession === openPicker?.session)
      ? draft
      : undefined;
  const coverCurrent = cover?.release_id === releaseId;
  const targetConflict = Boolean(
    !activeDraft &&
      coverCurrent &&
      applyTarget &&
      cover &&
      cover.pending_generation !== applyTarget,
  );
  const applyPendingAvailable =
    coverCurrent &&
    Boolean(cover?.pending_generation) &&
    (!applyTarget || cover?.pending_generation === applyTarget);
  const pending =
    activeDraft?.kind === "candidate"
      ? { imageSrc: activeDraft.thumbnailSrc, checksum: undefined }
      : activeDraft?.kind === "file"
        ? { file: activeDraft.file, checksum: undefined }
        : cover?.pending_generation
          ? {
              imageSrc: imageURL(cover.pending_generation),
              checksum: cover.pending_sha256,
            }
          : undefined;

  return {
    releaseId,
    selected: cover?.selected_generation
      ? {
          imageSrc: imageURL(cover.selected_generation),
          checksum: cover.selected_sha256,
        }
      : undefined,
    pending,
    busy,
    applyDisabled:
      busy || !cover || !epoch || (!activeDraft && !applyPendingAvailable),
    retryDisabled: busy || !epoch || !cover?.selected_generation,
    stageUpload,
    onApply: () => void applyCover(),
    onRetry: () => void retrySelected(),
    onDismiss: dismiss,
    candidates: {
      editionKey,
      status: candidateLoad.status,
      items: candidateLoad.status === "loaded" ? candidateLoad.items : [],
      error:
        candidateLoad.status === "error"
          ? displayText(candidateLoad.text)
          : undefined,
      stagedId: activeDraft?.kind === "candidate" ? activeDraft.id : undefined,
      disabled: busy || !cover,
      gallery: {
        status: gallery?.status ?? "loading",
        readFailed: galleryReadFailed,
        missing: galleryItems.flatMap((item, index) =>
          item.status === "available"
            ? []
            : [
                {
                  id: item.image_id,
                  number: index + 1,
                  status: item.status,
                  savedBytes: item.saved_bytes,
                  totalBytes: item.total_bytes,
                  reason: item.reason,
                  requestCount: item.request_count,
                  maxRequests: item.max_requests,
                  lastFailure: item.last_failure && {
                    reason: item.last_failure.reason,
                    stage: item.last_failure.stage,
                    httpStatus: item.last_failure.http_status,
                    durationMs: item.last_failure.duration_ms,
                    durationBasis: item.last_failure.duration_basis,
                  },
                },
              ],
        ),
        retryStatus: openPicker?.retryStatus,
        retryBusy: openPicker?.retryBusy,
        acceptedCount: openPicker?.acceptedCount,
        onRetryMissing: retryTargets.length
          ? () => void retryMissing()
          : undefined,
      },
      onReveal: revealCandidates,
      onRetry: retryCandidates,
      onSelect: chooseCandidate,
    },
    warning: cover?.warning
      ? displayText(
          libraryReleaseText("coverWarning", { warning: cover.warning }),
        )
      : undefined,
    notice: notice ? displayText(notice) : undefined,
    error: targetConflict
      ? displayText(libraryReleaseText("coverCandidateConflict"))
      : error
        ? displayText(error)
        : undefined,
  };
}
